package handler_test

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestBatchOverwritePreservesExactPrefixAndRelativePath(t *testing.T) {
	router := newTestRouter(t, 8*1024)
	createBucket(t, router, "batch-keys")
	const objects = "/api/v1/buckets/batch-keys/objects/"
	const prefix = " docs/"
	const relative = " item.txt \u00a0"
	const target = prefix + relative
	before := map[string]string{
		target:              "before",
		"docs/" + relative:  "unspaced prefix",
		prefix + "item.txt": "unspaced filename",
		"docs/item.txt":     "unspaced prefix and filename",
	}
	objectURL := func(key string) string { return objects + (&url.URL{Path: key}).EscapedPath() }
	for key, value := range before {
		uploadObject(t, router, objectURL(key), value, "private")
	}

	req := newMultipartBatchUploadRequest(t, objects+"batch", map[string]string{
		"prefix": prefix,
		"manifest": mustMarshalJSON(t, []map[string]string{
			{"file_field": "part", "relative_path": relative},
		}),
	}, map[string]multipartUploadFile{"part": {Filename: "item.txt", Content: "after"}})
	req.Header.Set("X-Allow-Overwrite", "true")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("upload: %d %s", rec.Code, rec.Body.String())
	}
	var body apiEnvelope[uploadBatchResponse]
	decodeJSON(t, rec.Body.Bytes(), &body)
	if len(body.Data.Items) != 1 || body.Data.Items[0].ObjectKey != target {
		t.Fatalf("wrong object in response: %+v", body.Data.Items)
	}
	before[target] = "after"
	for key, want := range before {
		req := httptest.NewRequest(http.MethodGet, objectURL(key), nil)
		req.Header.Set("Authorization", "Bearer dev-token")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || rec.Body.String() != want {
			t.Errorf("GET %q = %d %q, want 200 %q", key, rec.Code, rec.Body.String(), want)
		}
	}
}

func TestUploadObjectBatchRejectsInvalidFinalObjectKeyFromPrefix(t *testing.T) {
	router, storageRoot := newTestRouterWithStorageRoot(t, 8*1024)

	createBucket(t, router, "batch-prefix-bucket")

	req := newMultipartBatchUploadRequest(
		t,
		"/api/v1/buckets/batch-prefix-bucket/objects/batch",
		map[string]string{
			"prefix": "/",
			"manifest": mustMarshalJSON(t, []map[string]string{
				{"file_field": "file_0", "relative_path": "assets/readme.txt"},
			}),
		},
		map[string]multipartUploadFile{
			"file_0": {Filename: "readme.txt", Content: "hello world"},
		},
	)

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d, body=%s", rec.Code, rec.Body.String())
	}

	var body apiEnvelope[uploadBatchResponse]
	decodeJSON(t, rec.Body.Bytes(), &body)
	if body.Error == nil || body.Error.Code != "invalid_batch_manifest" {
		t.Fatalf("expected invalid_batch_manifest, got %+v", body.Error)
	}

	listReq := httptest.NewRequest(http.MethodGet, "/api/v1/buckets/batch-prefix-bucket/objects", nil)
	listReq.Header.Set("Authorization", "Bearer dev-token")
	listRec := httptest.NewRecorder()
	router.ServeHTTP(listRec, listReq)
	if listRec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d, body=%s", listRec.Code, listRec.Body.String())
	}

	var listBody apiEnvelope[objectListResponse]
	decodeJSON(t, listRec.Body.Bytes(), &listBody)
	if len(listBody.Data.Items) != 0 {
		t.Fatalf("expected no persisted objects after invalid final key, got %+v", listBody.Data.Items)
	}

	if files := countFilesUnderRoot(t, storageRoot); files != 0 {
		t.Fatalf("expected no stored files after invalid final key, got %d", files)
	}
}

func TestUploadObjectBatchRejectsOverlongFinalObjectKey(t *testing.T) {
	router, storageRoot := newTestRouterWithStorageRoot(t, 8*1024)

	createBucket(t, router, "batch-long-key-bucket")

	prefix := strings.Repeat("a", 508) + "/"
	req := newMultipartBatchUploadRequest(
		t,
		"/api/v1/buckets/batch-long-key-bucket/objects/batch",
		map[string]string{
			"prefix": prefix,
			"manifest": mustMarshalJSON(t, []map[string]string{
				{"file_field": "file_0", "relative_path": "b.txt"},
			}),
		},
		map[string]multipartUploadFile{
			"file_0": {Filename: "b.txt", Content: "hello world"},
		},
	)

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d, body=%s", rec.Code, rec.Body.String())
	}

	var body apiEnvelope[uploadBatchResponse]
	decodeJSON(t, rec.Body.Bytes(), &body)
	if body.Error == nil || body.Error.Code != "invalid_batch_manifest" {
		t.Fatalf("expected invalid_batch_manifest, got %+v", body.Error)
	}

	listReq := httptest.NewRequest(http.MethodGet, "/api/v1/buckets/batch-long-key-bucket/objects", nil)
	listReq.Header.Set("Authorization", "Bearer dev-token")
	listRec := httptest.NewRecorder()
	router.ServeHTTP(listRec, listReq)
	if listRec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d, body=%s", listRec.Code, listRec.Body.String())
	}

	var listBody apiEnvelope[objectListResponse]
	decodeJSON(t, listRec.Body.Bytes(), &listBody)
	if len(listBody.Data.Items) != 0 {
		t.Fatalf("expected no persisted objects after overlong final key, got %+v", listBody.Data.Items)
	}

	if files := countFilesUnderRoot(t, storageRoot); files != 0 {
		t.Fatalf("expected no stored files after overlong final key, got %d", files)
	}
}

func TestUploadObjectBatchRollsBackAndCleansStorage(t *testing.T) {
	router, storageRoot := newTestRouterWithStorageRoot(t, 8*1024)

	createBucket(t, router, "batch-rollback-bucket")

	req := newMultipartBatchUploadRequest(
		t,
		"/api/v1/buckets/batch-rollback-bucket/objects/batch",
		map[string]string{
			"manifest": mustMarshalJSON(t, []map[string]string{
				{"file_field": "file_0", "relative_path": "assets/readme.txt"},
				{"file_field": "file_1", "relative_path": "/invalid.txt"},
			}),
		},
		map[string]multipartUploadFile{
			"file_0": {Filename: "readme.txt", Content: "hello world"},
			"file_1": {Filename: "invalid.txt", Content: "bad"},
		},
	)

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d, body=%s", rec.Code, rec.Body.String())
	}

	var body apiEnvelope[uploadBatchResponse]
	decodeJSON(t, rec.Body.Bytes(), &body)
	if body.Error == nil || body.Error.Code != "invalid_batch_manifest" {
		t.Fatalf("expected invalid_batch_manifest, got %+v", body.Error)
	}

	listReq := httptest.NewRequest(http.MethodGet, "/api/v1/buckets/batch-rollback-bucket/objects", nil)
	listReq.Header.Set("Authorization", "Bearer dev-token")
	listRec := httptest.NewRecorder()
	router.ServeHTTP(listRec, listReq)
	if listRec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d, body=%s", listRec.Code, listRec.Body.String())
	}

	var listBody apiEnvelope[objectListResponse]
	decodeJSON(t, listRec.Body.Bytes(), &listBody)
	if len(listBody.Data.Items) != 0 {
		t.Fatalf("expected no persisted objects after rollback, got %+v", listBody.Data.Items)
	}

	if files := countFilesUnderRoot(t, storageRoot); files != 0 {
		t.Fatalf("expected no stored files after rollback, got %d", files)
	}
}

func TestUploadObjectBatchBucketNotFound(t *testing.T) {
	router := newTestRouter(t, 8*1024)

	req := newMultipartBatchUploadRequest(
		t,
		"/api/v1/buckets/missing-bucket/objects/batch",
		map[string]string{
			"manifest": mustMarshalJSON(t, []map[string]string{
				{"file_field": "file_0", "relative_path": "assets/readme.txt"},
			}),
		},
		map[string]multipartUploadFile{
			"file_0": {Filename: "readme.txt", Content: "hello"},
		},
	)

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d, body=%s", rec.Code, rec.Body.String())
	}
}

func TestUploadObjectBatchSizeLimit(t *testing.T) {
	router := newTestRouter(t, 64)

	createBucket(t, router, "batch-limit-bucket")

	req := newMultipartBatchUploadRequest(
		t,
		"/api/v1/buckets/batch-limit-bucket/objects/batch",
		map[string]string{
			"manifest": mustMarshalJSON(t, []map[string]string{
				{"file_field": "file_0", "relative_path": "assets/big.txt"},
			}),
		},
		map[string]multipartUploadFile{
			"file_0": {Filename: "big.txt", Content: strings.Repeat("a", 256)},
		},
	)

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413, got %d, body=%s", rec.Code, rec.Body.String())
	}
}
