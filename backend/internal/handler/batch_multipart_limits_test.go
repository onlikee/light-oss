package handler

import (
	"bytes"
	"mime/multipart"
	"net/http"
	"os"
	"strings"
	"testing"

	apperrors "light-oss/backend/internal/pkg/errors"
	"light-oss/backend/internal/service"
)

func TestMultipartFilesBoundedBeforeSpooling(t *testing.T) {
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	for i := 0; i < service.MaxBatchUploadItems; i++ {
		if _, err := writer.CreateFormFile("repeated", "file"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := writer.CreateFormFile("one-too-many", "last"); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}

	tempDir := t.TempDir()
	_, err := readBatchMultipartRequest(multipart.NewReader(&body, writer.Boundary()), tempDir, 1024)
	if err == nil || apperrors.From(err).Code != "invalid_batch_manifest" {
		t.Fatalf("expected file count rejection, got %v", err)
	}
	files, err := os.ReadDir(tempDir)
	if err != nil || len(files) != 1 {
		t.Fatalf("unexpected spooled files: %d, error %v", len(files), err)
	}
}

func TestMultipartFieldBudgetCountsOnlyRetainedMetadata(t *testing.T) {
	const manifest = `[{"file_field":"part","relative_path":"docs/file.txt"}]`
	for _, tc := range []struct {
		name         string
		budget       int64
		wantAccepted bool
	}{{"exact budget", int64(len(manifest) + 5), true}, {"over budget", int64(len(manifest) + 4), false}} {
		t.Run(tc.name, func(t *testing.T) {
			var body bytes.Buffer
			writer := multipart.NewWriter(&body)
			for _, field := range [][2]string{
				{"unused", strings.Repeat("u", 1024)}, {"prefix", "docs/"},
				{"manifest", manifest}, {"prefix", strings.Repeat("p", 1024)}, {"manifest", "ignored duplicate"},
			} {
				if err := writer.WriteField(field[0], field[1]); err != nil {
					t.Fatal(err)
				}
			}
			if err := writer.Close(); err != nil {
				t.Fatal(err)
			}
			form, err := readBatchMultipartRequest(multipart.NewReader(&body, writer.Boundary()), t.TempDir(), tc.budget, "prefix")
			if !tc.wantAccepted {
				if err == nil || apperrors.From(err).Status != http.StatusRequestEntityTooLarge {
					t.Fatalf("expected 413, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(form.values) != 1 || form.values["prefix"] != "docs/" || len(form.manifest) != 1 {
				t.Fatalf("unexpected parsed metadata: %+v", form)
			}
		})
	}
}

func TestMultipartManifestCountCheckedWhenFieldArrives(t *testing.T) {
	const item = `{"file_field":"file","relative_path":"file.txt"}`
	atLimit := "[" + strings.Repeat(item+",", service.MaxBatchUploadItems-1) + item + "]"
	if items, err := parseUploadBatchManifestValue([]byte(atLimit)); err != nil || len(items) != service.MaxBatchUploadItems {
		t.Fatalf("maximum manifest: got %d entries, %v", len(items), err)
	}
	for _, raw := range []string{atLimit[:len(atLimit)-1] + "," + item + "]", atLimit + " {}"} {
		var body bytes.Buffer
		writer := multipart.NewWriter(&body)
		if err := writer.WriteField("manifest", raw); err != nil {
			t.Fatal(err)
		}
		if _, err := writer.CreateFormFile("file", "file.txt"); err != nil {
			t.Fatal(err)
		}
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		_, err := readBatchMultipartRequest(multipart.NewReader(&body, writer.Boundary()), dir, 1<<20)
		if err == nil || apperrors.From(err).Code != "invalid_batch_manifest" {
			t.Fatalf("expected manifest rejection, got %v", err)
		}
		if files, err := os.ReadDir(dir); err != nil || len(files) != 0 {
			t.Fatalf("spooled files after invalid manifest: %d, %v", len(files), err)
		}
	}
}
