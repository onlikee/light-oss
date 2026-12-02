package service

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"

	"light-oss/backend/internal/model"
	apperrors "light-oss/backend/internal/pkg/errors"
	"light-oss/backend/internal/repository"
	"light-oss/backend/internal/storage"
)

type objectOpenFunc func(string) (io.ReadCloser, error)

func (open objectOpenFunc) Open(path string) (io.ReadCloser, error) { return open(path) }

func TestObjectOpenDistinguishesMissingBlobFromConcurrentDelete(t *testing.T) {
	for _, tc := range []struct {
		name         string
		deleteObject bool
		wantCode     string
		wantStatus   int
		wantOpens    int
	}{{"missing physical file", false, "object_open_failed", 500, 2}, {"concurrent delete", true, "object_not_found", 404, 1}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			buckets, objects, _ := newTestSiteServices(t)
			if err := buckets.Create(ctx, &model.Bucket{Name: "open-test"}); err != nil {
				t.Fatal(err)
			}
			original, err := objects.Upload(ctx, UploadObjectInput{BucketName: "open-test", ObjectKey: "file", Body: strings.NewReader("body")})
			if err != nil {
				t.Fatal(err)
			}
			disk := objects.storage.(*storage.LocalStorage)
			opens := 0
			objects.storage = objectOpenFunc(func(path string) (io.ReadCloser, error) {
				opens++
				if opens == 1 {
					if tc.deleteObject {
						if err := objects.Delete(ctx, "open-test", "file"); err != nil {
							t.Fatal(err)
						}
					}
					if err := disk.Delete(original.StoragePath); err != nil {
						t.Fatal(err)
					}
				}
				return disk.Open(path)
			})
			object, reader, err := objects.Open(ctx, "open-test", "file")
			appErr := apperrors.From(err)
			if appErr == nil || appErr.Status != tc.wantStatus || appErr.Code != tc.wantCode || reader != nil || object != nil || opens != tc.wantOpens {
				t.Fatalf("open: object=%v reader=%v calls=%d error=%v", object, reader, opens, err)
			}
			if !tc.deleteObject && !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("lost storage error: %v", err)
			}
		})
	}
}

func TestFolderArchiveKeepsSelectedVersions(t *testing.T) {
	ctx := context.Background()
	buckets, objects, _ := newTestSiteServices(t)
	if err := buckets.Create(ctx, &model.Bucket{Name: "archive-test"}); err != nil {
		t.Fatal(err)
	}
	in := UploadObjectInput{BucketName: "archive-test", ObjectKey: "docs/file.txt", Body: strings.NewReader("old")}
	original, err := objects.Upload(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	archive, err := objects.OpenFolderArchive(ctx, in.BucketName, "docs/")
	if err != nil {
		t.Fatal(err)
	}
	in.Body = strings.NewReader("new")
	in.AllowOverwrite = true
	if _, err = objects.Upload(ctx, in); err != nil {
		t.Fatal(err)
	}

	var completed bytes.Buffer
	if err := archive.StreamTo(&completed); err != nil {
		t.Fatal(err)
	}
	z, err := zip.NewReader(bytes.NewReader(completed.Bytes()), int64(completed.Len()))
	if err != nil {
		t.Fatal(err)
	}
	file, err := z.Open("docs/file.txt")
	if err != nil {
		t.Fatal(err)
	}
	content, err := io.ReadAll(file)
	file.Close()
	if err != nil || string(content) != "old" {
		t.Fatalf("selected object = %q err=%v", content, err)
	}

	if err := objects.storage.(*storage.LocalStorage).Delete(original.StoragePath); err != nil {
		t.Fatal(err)
	}
	var interrupted bytes.Buffer
	appErr := apperrors.From(archive.StreamTo(&interrupted))
	if appErr == nil || appErr.Status != http.StatusConflict || appErr.Code != "folder_archive_changed" {
		t.Fatalf("expected stale archive, got %v", appErr)
	}
	if _, err := zip.NewReader(bytes.NewReader(interrupted.Bytes()), int64(interrupted.Len())); err == nil {
		t.Fatal("stale snapshot was finalized")
	}
}

func TestObjectOpenPinsSQLiteWALVersionUntilHandleAcquired(t *testing.T) {
	dsn := filepath.Join(t.TempDir(), "objects.db") + "?_pragma=busy_timeout(0)"
	openDB := func() *gorm.DB {
		db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
		if err != nil {
			t.Fatal(err)
		}
		pool, err := db.DB()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = pool.Close() })
		return db
	}
	readerDB := openDB()
	var mode string
	if err := readerDB.Raw("PRAGMA journal_mode=WAL").Scan(&mode).Error; err != nil || mode != "wal" {
		t.Fatalf("journal mode %q, err %v", mode, err)
	}
	if err := readerDB.AutoMigrate(&model.Bucket{}, &model.Object{}); err != nil {
		t.Fatal(err)
	}
	original := model.Object{BucketName: "demo", ObjectKey: "file", StoragePath: "old", Visibility: model.VisibilityPublic}
	if err := readerDB.Create(&original).Error; err != nil {
		t.Fatal(err)
	}
	writerDB := openDB()
	ctx := context.Background()
	updateVisibility := func() error {
		return writerDB.Exec("UPDATE objects SET visibility='public' WHERE id=?", original.ID).Error
	}
	reader := objectOpenFunc(func(path string) (io.ReadCloser, error) {
		switch path {
		case "old":
			if err := writerDB.Exec("UPDATE objects SET storage_path='new', visibility='private' WHERE id=?", original.ID).Error; err != nil {
				t.Fatal(err)
			}
			return nil, fs.ErrNotExist
		case "new":
			var sqliteErr interface{ Code() int }
			if err := updateVisibility(); !errors.As(err, &sqliteErr) || sqliteErr.Code() != 5 { // SQLITE_BUSY
				t.Fatalf("competing writer while acquiring handle: %v", err)
			}
			return io.NopCloser(strings.NewReader("new")), nil
		default:
			t.Fatalf("unexpected path %q", path)
			return nil, nil
		}
	})
	objects := NewObjectService(readerDB, repository.NewBucketRepository(readerDB), repository.NewObjectRepository(readerDB), repository.NewRecycleBinRepository(readerDB), reader, nil)
	object, handle, err := objects.Open(ctx, "demo", "file")
	if err != nil {
		t.Fatal(err)
	}
	defer handle.Close()
	if object.Visibility != model.VisibilityPrivate || object.StoragePath != "new" {
		t.Fatalf("incorrect metadata: %+v", object)
	}
	if err := updateVisibility(); err != nil {
		t.Fatalf("writer blocked while streaming: %v", err)
	}
}
