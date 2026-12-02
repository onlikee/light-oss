package integration_test

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"

	"light-oss/backend/internal/config"
	"light-oss/backend/internal/handler"
	"light-oss/backend/internal/middleware"
	"light-oss/backend/internal/model"
	"light-oss/backend/internal/repository"
	"light-oss/backend/internal/service"
)

// Pause just before opening a known member after the namespace has been selected.
type archiveOpenGate struct {
	service.BlobReader
	path  string
	pause func()
}

func (g archiveOpenGate) Open(path string) (io.ReadCloser, error) {
	if path == g.path {
		g.pause()
	}
	return g.BlobReader.Open(path)
}

// Flush the first write to the HTTP client, then stall the rest of the transfer.
type archiveTransferGate struct {
	http.ResponseWriter
	pause func()
}

func (g archiveTransferGate) Write(p []byte) (int, error) {
	n, err := g.ResponseWriter.Write(p)
	if n > 0 && err == nil {
		g.ResponseWriter.(http.Flusher).Flush()
		g.pause()
	}
	return n, err
}

func TestMySQLFolderArchiveConcurrentMutations(t *testing.T) {
	dsn := newIsolatedMySQLDatabase(t)
	if err := newMigrator(t, dsn).Up(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name      string
		afterBody bool
	}{{"before-headers", false}, {"after-body", true}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			root := t.TempDir()
			spool := t.TempDir()
			t.Setenv("TMPDIR", spool)
			archiveNode := newSharedFilesystemServiceGraph(t, openGorm(t, dsn), root)
			writerNode := newSharedFilesystemServiceGraph(t, openGorm(t, dsn), root)
			bucket := tc.name
			if err := writerNode.db.Create(&model.Bucket{Name: bucket}).Error; err != nil {
				t.Fatal(err)
			}
			upload := func(key string, data []byte) *model.Object {
				t.Helper()
				obj, err := writerNode.objects.Upload(ctx, service.UploadObjectInput{
					BucketName: bucket, ObjectKey: "dir/" + key, Body: bytes.NewReader(data), AllowOverwrite: true,
				})
				if err != nil {
					t.Fatalf("upload %q: %v", key, err)
				}
				return obj
			}
			// Incompressible first member forces a body write before a lazy reader
			// would have opened either of the two later members.
			first := make([]byte, 256*1024)
			if _, err := rand.Read(first); err != nil {
				t.Fatal(err)
			}
			upload("a.bin", first)
			original := upload("b.txt", []byte("previous"))
			removed := upload("c.txt", []byte("deleted"))

			blocked, resume, handlerDone := make(chan struct{}), make(chan struct{}), make(chan struct{})
			pause := sync.OnceFunc(func() { close(blocked); <-resume })
			readService := archiveNode.objects
			if !tc.afterBody {
				db := archiveNode.db
				readService = service.NewObjectService(db, repository.NewBucketRepository(db), repository.NewObjectRepository(db),
					repository.NewRecycleBinRepository(db), archiveOpenGate{archiveNode.store, original.StoragePath, pause}, archiveNode.lifecycle)
			}
			router := handler.NewRouter(handler.Dependencies{
				Config: config.Config{
					RateLimitIPRPS: 100, RateLimitIPBurst: 100,
					RateLimitManagementRPS: 100, RateLimitManagementBurst: 100,
					RateLimitCacheMaxEntries: 10, RateLimitCacheTTLSeconds: 60,
				},
				Logger: zap.NewNop(), AuthValidator: middleware.NewTokenValidator([]string{"archive-token"}), ObjectService: readService,
			})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(handlerDone)
				if tc.afterBody {
					w = archiveTransferGate{w, pause}
				}
				router.ServeHTTP(w, r)
			}))
			defer server.Close()
			release := sync.OnceFunc(func() { close(resume) })
			defer release()

			req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/api/v1/buckets/"+bucket+"/folders/archive?path=dir/", nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer archive-token")
			type response struct {
				res *http.Response
				err error
			}
			responses := make(chan response, 1)
			go func() {
				res, err := server.Client().Do(req)
				responses <- response{res, err}
			}()
			select {
			case <-blocked:
			case <-ctx.Done():
				t.Fatalf("transfer did not reach %s: %v", tc.name, ctx.Err())
			}
			getResponse := func() *http.Response {
				t.Helper()
				r := <-responses
				if r.err != nil {
					t.Fatal(r.err)
				}
				return r.res
			}
			var res *http.Response
			var data bytes.Buffer
			pool, err := archiveNode.db.DB()
			if err != nil {
				t.Fatal(err)
			}
			if tc.afterBody {
				res = getResponse()
				defer res.Body.Close()
				if _, err := io.CopyN(&data, res.Body, 1); err != nil {
					t.Fatalf("read first HTTP body byte: %v", err)
				}
				if inUse := pool.Stats().InUse; inUse != 0 {
					t.Fatalf("archive holds %d DB connections while the client is blocked", inUse)
				}
			}

			upload("b.txt", []byte("replacement"))
			upload("d.txt", []byte("new"))
			if err := writerNode.objects.Delete(ctx, bucket, removed.ObjectKey); err != nil {
				t.Fatal(err)
			}
			var recycled model.RecycleBinObject
			if err := writerNode.db.WithContext(ctx).First(&recycled, "bucket_name = ? AND object_key = ?", bucket, removed.ObjectKey).Error; err != nil {
				t.Fatal(err)
			}
			purge, err := writerNode.recycle.DeleteObjects(ctx, []uint64{recycled.ID})
			if err != nil || purge.DeletedCount != 1 {
				t.Fatalf("purge member: %+v, %v", purge, err)
			}
			if err := writerNode.cleanup.RunOnceAtDatabaseTime(ctx); err != nil {
				t.Fatal(err)
			}
			for _, old := range []*model.Object{original, removed} {
				if _, err := writerNode.store.Stat(old.StoragePath); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("member %q still linked at its old storage path: %v", old.ObjectKey, err)
				}
			}
			release()
			if res == nil {
				res = getResponse()
				defer res.Body.Close()
			}
			if _, err := io.Copy(&data, res.Body); err != nil {
				t.Fatalf("read ZIP response after mutations: %v", err)
			}
			if !tc.afterBody && res.StatusCode == http.StatusConflict {
				var failure struct{ Error struct{ Code string } }
				if !strings.HasPrefix(res.Header.Get("Content-Type"), "application/json") || res.Header.Get("Content-Disposition") != "" {
					t.Fatalf("archive conflict carried unexpected headers: %v", res.Header)
				}
				if err := json.Unmarshal(data.Bytes(), &failure); err != nil || failure.Error.Code != "folder_archive_changed" {
					t.Fatalf("expected a clean archive conflict before ZIP headers, got %v, %v", failure, err)
				}
			} else {
				if res.StatusCode != http.StatusOK || res.Header.Get("Content-Type") != "application/zip" {
					t.Fatalf("archive response = %s, %s", res.Status, res.Header.Get("Content-Type"))
				}
				checkSelectedArchive(t, data.Bytes(), first)
			}
			<-handlerDone
			if pool.Stats().InUse != 0 {
				t.Fatalf("archive retained a database connection")
			}
			assertArchiveFilesReleased(t, root, spool)
		})
	}
}

func checkSelectedArchive(t *testing.T, data, first []byte) {
	t.Helper()
	z, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]byte{"dir/": {}, "dir/a.bin": first, "dir/b.txt": []byte("previous"), "dir/c.txt": []byte("deleted")}
	for _, f := range z.File {
		expected, found := want[f.Name]
		if !found {
			t.Fatalf("unexpected ZIP entry %q", f.Name)
		}
		r, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		payload, readErr := io.ReadAll(r)
		closeErr := r.Close()
		if readErr != nil || closeErr != nil || !bytes.Equal(payload, expected) {
			t.Fatalf("ZIP member %q differs from selected version, read=%v close=%v", f.Name, readErr, closeErr)
		}
		delete(want, f.Name)
	}
	if len(want) != 0 {
		t.Fatalf("ZIP omitted %d entries", len(want))
	}
}

func assertArchiveFilesReleased(t *testing.T, root, spool string) {
	t.Helper()
	entries, err := os.ReadDir(spool)
	if err != nil || len(entries) != 0 {
		t.Fatalf("remaining temporary archive files: %v, %v", entries, err)
	}
	openFiles, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range openFiles {
		target, err := os.Readlink(filepath.Join("/proc/self/fd", f.Name()))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if strings.HasPrefix(target, root+"/") || strings.HasPrefix(target, spool+"/") {
			t.Fatalf("archive retained fd %s pointing to %q", f.Name(), target)
		}
	}
}
