package handler_test

import (
	"archive/zip"
	"bytes"
	"crypto/rand"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"light-oss/backend/internal/model"
)

func TestFolderArchiveStorageFailure(t *testing.T) {
	for _, tc := range []struct {
		name           string
		afterFirstFile bool
	}{{"before headers", false}, {"after headers", true}} {
		t.Run(tc.name, func(t *testing.T) {
			router, root, db := newTestRouterWithStorageRootAndDB(t, 256*1024)
			createBucket(t, router, "archive-bucket")
			const objectsURL = "/api/v1/buckets/archive-bucket/objects/"
			if tc.afterFirstFile {
				// Incompressible content forces a real HTTP write before the
				// second pinned object is read.
				data := make([]byte, 128*1024)
				if _, err := rand.Read(data); err != nil {
					t.Fatal(err)
				}
				uploadObject(t, router, objectsURL+"docs/a.bin", string(data), "private")
			}
			uploadObject(t, router, objectsURL+"docs/b.txt", "second", "private")
			var obj model.Object
			if err := db.First(&obj, "object_key = ?", "docs/b.txt").Error; err != nil {
				t.Fatal(err)
			}
			physicalPath := filepath.Join(root, filepath.FromSlash(obj.StoragePath))
			if !tc.afterFirstFile {
				if err := os.Remove(physicalPath); err != nil {
					t.Fatal(err)
				}
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.afterFirstFile {
					// Simulate damage to the underlying storage after admission.
					// A normal overwrite uses a distinct immutable inode.
					w = &archiveFirstWrite{ResponseWriter: w, before: func() {
						if err := os.Truncate(physicalPath, 1); err != nil {
							t.Error(err)
						}
					}}
				}
				router.ServeHTTP(w, r)
			}))
			defer server.Close()
			req, err := http.NewRequest(http.MethodGet, server.URL+"/api/v1/buckets/archive-bucket/folders/archive?path=docs/", nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer dev-token")
			res, err := server.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer res.Body.Close()
			data, readErr := io.ReadAll(res.Body)
			if tc.afterFirstFile {
				if res.StatusCode != http.StatusOK || len(data) == 0 || readErr == nil {
					t.Fatalf("expected interrupted ZIP transfer, got status %d, bytes %d, error %v", res.StatusCode, len(data), readErr)
				}
				if _, err := zip.NewReader(bytes.NewReader(data), int64(len(data))); err == nil {
					t.Fatal("failed archive has a valid central directory")
				}
				return
			}
			if res.StatusCode != http.StatusInternalServerError || readErr != nil {
				t.Fatalf("expected structured error, got status %d, read error %v", res.StatusCode, readErr)
			}
			if res.Header.Get("Content-Disposition") != "" || res.Header.Get("Content-Type") == "application/zip" {
				t.Fatalf("unexpected archive response headers %v", res.Header)
			}
			assertAPIErrorCode(t, data, "folder_archive_failed")
		})
	}
}

type archiveFirstWrite struct {
	http.ResponseWriter
	before func()
}

func (w *archiveFirstWrite) Write(data []byte) (int, error) {
	if w.before != nil {
		w.before()
		w.before = nil
	}
	return w.ResponseWriter.Write(data)
}
