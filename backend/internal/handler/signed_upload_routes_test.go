package handler_test

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"light-oss/backend/internal/config"
	"light-oss/backend/internal/model"
)

type signedUploadResponse struct {
	Method    string            `json:"method"`
	Path      string            `json:"path"`
	Headers   map[string]string `json:"headers"`
	ExpiresAt int64             `json:"expires_at"`
}

func TestSignedUploadUsesExistingObjectPipeline(t *testing.T) {
	router := newTestRouter(t, 1024)
	createBucket(t, router, "signed-upload")
	signed := signUpload(t, router, `{"bucket":"signed-upload","object_key":"docs/a.txt","max_size_bytes":5,"visibility":"public","allow_overwrite":false,"original_filename":"a.txt","content_type":"text/plain"}`)

	uploadReq := httptest.NewRequest(signed.Method, signed.Path, strings.NewReader("hello"))
	uploadReq.ContentLength = -1
	for name, value := range signed.Headers {
		uploadReq.Header.Set(name, value)
	}
	uploadRec := httptest.NewRecorder()
	router.ServeHTTP(uploadRec, uploadReq)
	if uploadRec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d, body=%s", uploadRec.Code, uploadRec.Body.String())
	}

	getRec := httptest.NewRecorder()
	router.ServeHTTP(getRec, httptest.NewRequest(http.MethodGet, "/api/v1/buckets/signed-upload/objects/docs/a.txt", nil))
	if getRec.Code != http.StatusOK || getRec.Body.String() != "hello" {
		t.Fatalf("unexpected downloaded object: status=%d body=%q", getRec.Code, getRec.Body.String())
	}

	retryReq := httptest.NewRequest(signed.Method, signed.Path, strings.NewReader("hello"))
	for name, value := range signed.Headers {
		retryReq.Header.Set(name, value)
	}
	retryRec := httptest.NewRecorder()
	router.ServeHTTP(retryRec, retryReq)
	if retryRec.Code != http.StatusConflict {
		t.Fatalf("expected retry conflict, got %d", retryRec.Code)
	}
}

func TestSignedUploadRejectsTamperingBeforePublishing(t *testing.T) {
	router := newTestRouter(t, 1024)
	createBucket(t, router, "signed-tamper")
	signed := signUpload(t, router, `{"bucket":"signed-tamper","object_key":"a.txt","max_size_bytes":4,"original_filename":"a.txt","content_type":"text/plain"}`)

	tests := []struct {
		name, path string
		mutate     func(*http.Request)
	}{
		{name: "token", path: signed.Path + "x", mutate: func(*http.Request) {}},
		{name: "path", path: strings.Replace(signed.Path, "/a.txt", "/b.txt", 1), mutate: func(*http.Request) {}},
		{name: "header with bearer", path: signed.Path, mutate: func(req *http.Request) {
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer dev-token")
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPut, tt.path, strings.NewReader("data"))
			for name, value := range signed.Headers {
				req.Header.Set(name, value)
			}
			tt.mutate(req)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("expected 401, got %d, body=%s", rec.Code, rec.Body.String())
			}
		})
	}

	tooLargeReq := httptest.NewRequest(http.MethodPut, signed.Path, strings.NewReader("12345"))
	for name, value := range signed.Headers {
		tooLargeReq.Header.Set(name, value)
	}
	tooLargeRec := httptest.NewRecorder()
	router.ServeHTTP(tooLargeRec, tooLargeReq)
	if tooLargeRec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413, got %d, body=%s", tooLargeRec.Code, tooLargeRec.Body.String())
	}

	lookupReq := httptest.NewRequest(http.MethodGet, "/api/v1/buckets/signed-tamper/objects/a.txt", nil)
	lookupReq.Header.Set("Authorization", "Bearer dev-token")
	lookupRec := httptest.NewRecorder()
	router.ServeHTTP(lookupRec, lookupReq)
	if lookupRec.Code != http.StatusNotFound {
		t.Fatalf("failed upload published an object: %d", lookupRec.Code)
	}
}

func TestSignedUploadSupportsZeroLengthAndOverwrite(t *testing.T) {
	router := newTestRouter(t, 1024)
	createBucket(t, router, "signed-overwrite")
	signed := signUpload(t, router, `{"bucket":"signed-overwrite","object_key":"empty.bin","max_size_bytes":1,"allow_overwrite":true}`)
	for _, content := range []string{"", "x"} {
		req := httptest.NewRequest(http.MethodPut, signed.Path, bytes.NewBufferString(content))
		for name, value := range signed.Headers {
			req.Header.Set(name, value)
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusCreated {
			t.Fatalf("content %q: expected 201, got %d, body=%s", content, rec.Code, rec.Body.String())
		}
	}
}

func TestDownloadRejectsLegacySignatureQuery(t *testing.T) {
	router := newTestRouter(t, 1024)
	createBucket(t, router, "legacy-signature")
	uploadObject(t, router, "/api/v1/buckets/legacy-signature/objects/a.txt", "secret", "private")
	req := httptest.NewRequest(http.MethodGet, "/api/v1/buckets/legacy-signature/objects/a.txt?expires=9999999999&signature=legacy", nil)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", rec.Code)
	}
}

func TestSignedUploadSharesBearerUploadRateLimitIdentity(t *testing.T) {
	router := newTestRouterWithConfig(t, 1024, func(cfg *config.Config) {
		cfg.RateLimitUploadRPS = 0.001
		cfg.RateLimitUploadBurst = 1
	})
	createBucket(t, router, "signed-limit")
	signed := signUpload(t, router, `{"bucket":"signed-limit","object_key":"signed.txt","max_size_bytes":10}`)
	uploadObject(t, router, "/api/v1/buckets/signed-limit/objects/bearer.txt", "bearer", "private")

	req := httptest.NewRequest(http.MethodPut, signed.Path, strings.NewReader("signed"))
	for name, value := range signed.Headers {
		req.Header.Set(name, value)
	}
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("expected shared identity limit 429, got %d", rec.Code)
	}
}

func signUpload(t *testing.T, router http.Handler, body string) signedUploadResponse {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/sign/upload", bytes.NewBufferString(body))
	req.Header.Set("Authorization", "Bearer dev-token")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("sign upload: status=%d body=%s", rec.Code, rec.Body.String())
	}
	var envelope apiEnvelope[signedUploadResponse]
	if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode signed upload: %v", err)
	}
	if envelope.Data.Method != http.MethodPut || envelope.Data.ExpiresAt <= 0 {
		t.Fatalf("unexpected signed upload: %+v", envelope.Data)
	}
	parsed, err := url.Parse(envelope.Data.Path)
	if err != nil || parsed.Query().Get("token") == "" {
		t.Fatalf("invalid signed path %q: %v", envelope.Data.Path, err)
	}
	return envelope.Data
}

func TestSignedAndBearerUploadsPreserveLiteralFilename(t *testing.T) {
	router := newTestRouter(t, 1024)
	createBucket(t, router, "filename-test")
	for _, filename := range []string{"report%20final.txt", "%252F.txt", "%FF.txt", "中文%2F报告.txt"} {
		body := mustMarshalJSON(t, map[string]any{"bucket": "filename-test", "object_key": "signed.txt", "max_size_bytes": 4, "original_filename": filename, "allow_overwrite": true})
		signed := signUpload(t, router, body)
		for _, signedRequest := range []bool{false, true} {
			req := httptest.NewRequest(http.MethodPut, "/api/v1/buckets/filename-test/objects/bearer.txt", strings.NewReader("data"))
			if signedRequest {
				req = httptest.NewRequest(http.MethodPut, signed.Path, strings.NewReader("data"))
				for name, value := range signed.Headers {
					req.Header.Set(name, value)
				}
			} else {
				req.Header.Set("Authorization", "Bearer dev-token")
				req.Header.Set("X-Allow-Overwrite", "true")
				req.Header.Set("X-Original-Filename", url.PathEscape(filename))
			}
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			if rec.Code != http.StatusCreated {
				t.Fatalf("upload: %d %s", rec.Code, rec.Body.String())
			}
			var result apiEnvelope[struct {
				OriginalFilename string `json:"original_filename"`
			}]
			if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
				t.Fatal(err)
			}
			if result.Data.OriginalFilename != filename {
				t.Fatalf("signed=%v filename=%q want=%q", signedRequest, result.Data.OriginalFilename, filename)
			}
		}
	}
}

// The reader fails the test if authorization touches the request body.
type unreadUploadBody struct{ t *testing.T }

func (b unreadUploadBody) Read([]byte) (int, error) {
	b.t.Error("unauthorized request body was read")
	return 0, io.EOF
}
func (b unreadUploadBody) Close() error { return nil }

func TestSignedUploadRequiresExactHeadersBeforeReadingBody(t *testing.T) {
	router := newTestRouter(t, 1024)
	createBucket(t, router, "signed-headers")
	signed := signUpload(t, router, `{"bucket":"signed-headers","object_key":"a.txt","max_size_bytes":4}`)
	mutations := map[string]func(*http.Request){
		"empty token with bearer": func(r *http.Request) { r.URL.RawQuery = "token=" },
		"bad token with bearer":   func(r *http.Request) { r.URL.RawQuery = "token=invalid" },
	}
	for header := range signed.Headers {
		mutations["missing "+header] = func(r *http.Request) { r.Header.Del(header) }
		mutations["duplicate "+header] = func(r *http.Request) { r.Header.Add(header, signed.Headers[header]) }
		mutations["changed "+header] = func(r *http.Request) { r.Header.Set(header, signed.Headers[header]+"changed") }
	}
	for name, mutate := range mutations {
		t.Run(name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPut, signed.Path, unreadUploadBody{t})
			for header, value := range signed.Headers {
				req.Header.Set(header, value)
			}
			req.Header.Set("Authorization", "Bearer dev-token")
			mutate(req)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
			}
		})
	}
}

func TestSignedUploadRejectsPayloadTampering(t *testing.T) {
	router := newTestRouter(t, 1024)
	signed := signUpload(t, router, `{"bucket":"signed-tamper","object_key":"a.txt","max_size_bytes":4}`)
	parsed, _ := url.Parse(signed.Path)
	parts := strings.Split(parsed.Query().Get("token"), ".")
	payload, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		t.Fatal(err)
	}
	for name, replacement := range map[string][2]string{
		"size":   {`"max_size_bytes":4`, `"max_size_bytes":400`},
		"method": {`"method":"PUT"`, `"method":"GET"`},
		"expiry": {`"expires_at":`, `"expires_at":9`},
	} {
		t.Run(name, func(t *testing.T) {
			changed := strings.Replace(string(payload), replacement[0], replacement[1], 1)
			if changed == string(payload) {
				t.Fatal("test did not mutate payload")
			}
			query := parsed.Query()
			query.Set("token", base64.RawURLEncoding.EncodeToString([]byte(changed))+"."+parts[1])
			req := httptest.NewRequest(http.MethodPut, parsed.Path+"?"+query.Encode(), unreadUploadBody{t})
			for header, value := range signed.Headers {
				req.Header.Set(header, value)
			}
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("status=%d", rec.Code)
			}
		})
	}
}

func TestSignedUploadUnknownLengthOverflowReleasesStorage(t *testing.T) {
	router, root, db := newTestRouterWithStorageRootAndDB(t, 1024)
	createBucket(t, router, "signed-stream")
	signed := signUpload(t, router, `{"bucket":"signed-stream","object_key":"a.txt","max_size_bytes":4}`)
	for _, content := range []string{"12345", "1234"} {
		req := httptest.NewRequest(http.MethodPut, signed.Path, strings.NewReader(content))
		req.ContentLength = -1
		for header, value := range signed.Headers {
			req.Header.Set(header, value)
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		var expectedFiles int
		var expectedUsed uint64
		expectedStatus := http.StatusRequestEntityTooLarge
		if len(content) == 4 {
			expectedStatus = http.StatusCreated
			expectedFiles = 1
			expectedUsed = 4
		}
		if rec.Code != expectedStatus {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		if files := countFilesUnderRoot(t, root); files != expectedFiles {
			t.Fatalf("files=%d want=%d", files, expectedFiles)
		}
		var quota model.SystemStorageQuota
		if err := db.First(&quota).Error; err != nil {
			t.Fatal(err)
		}
		if quota.UsedBytes != expectedUsed || quota.ReservedBytes != 0 {
			t.Fatalf("quota=%+v", quota)
		}
		var objects, staging int64
		if err := db.Model(&model.Object{}).Count(&objects).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Model(&model.StorageBlob{}).Where("status = ?", model.StorageBlobStatusStaging).Count(&staging).Error; err != nil {
			t.Fatal(err)
		}
		if objects != int64(expectedFiles) || staging != 0 {
			t.Fatalf("objects=%d staging=%d", objects, staging)
		}
	}
}

// Both requests pass the initial object lookup before either publishes.
func TestSignedUploadConcurrentCreateConflictCleansLosingBlob(t *testing.T) {
	router, root, db := newTestRouterWithStorageRootAndDB(t, 1024)
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	sqlDB.SetMaxOpenConns(1) // Serialize SQLite transactions, not the two request streams.
	createBucket(t, router, "signed-race")
	signed := signUpload(t, router, `{"bucket":"signed-race","object_key":"a.txt","max_size_bytes":4}`)
	arrived := make(chan struct{}, 2)
	release := make(chan struct{})
	results := make(chan *httptest.ResponseRecorder, 2)
	for i := 0; i < 2; i++ {
		go func() {
			body := &gatedUploadReader{Reader: strings.NewReader("data"), arrived: arrived, release: release}
			req := httptest.NewRequest(http.MethodPut, signed.Path, body)
			for header, value := range signed.Headers {
				req.Header.Set(header, value)
			}
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			results <- rec
		}()
	}
	for i := 0; i < 2; i++ {
		select {
		case <-arrived:
		case <-time.After(5 * time.Second):
			close(release)
			t.Fatal("requests did not both reach staging")
		}
	}
	close(release)
	statuses := map[int]int{}
	for i := 0; i < 2; i++ {
		select {
		case rec := <-results:
			statuses[rec.Code]++
		case <-time.After(5 * time.Second):
			t.Fatal("upload timed out")
		}
	}
	if statuses[http.StatusCreated] != 1 || statuses[http.StatusConflict] != 1 {
		t.Fatalf("statuses=%v", statuses)
	}
	if files := countFilesUnderRoot(t, root); files != 1 {
		t.Fatalf("files=%d", files)
	}
	var quota model.SystemStorageQuota
	if err := db.First(&quota).Error; err != nil {
		t.Fatal(err)
	}
	if quota.UsedBytes != 4 || quota.ReservedBytes != 0 {
		t.Fatalf("quota=%+v", quota)
	}
}

type gatedUploadReader struct {
	io.Reader
	once    sync.Once
	arrived chan<- struct{}
	release <-chan struct{}
}

func (r *gatedUploadReader) Read(p []byte) (int, error) {
	r.once.Do(func() { r.arrived <- struct{}{}; <-r.release })
	return r.Reader.Read(p)
}

func TestSignedUploadAlsoEnforcesCurrentSystemLimit(t *testing.T) {
	issuer := newTestRouter(t, 1024)
	signed := signUpload(t, issuer, `{"bucket":"system-limit","object_key":"a.txt","max_size_bytes":8}`)
	router, root, db := newTestRouterWithStorageRootAndDB(t, 4)
	createBucket(t, router, "system-limit")
	req := httptest.NewRequest(http.MethodPut, signed.Path, strings.NewReader("12345"))
	req.ContentLength = -1
	for header, value := range signed.Headers {
		req.Header.Set(header, value)
	}
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if files := countFilesUnderRoot(t, root); files != 0 {
		t.Fatalf("files=%d", files)
	}
	var quota model.SystemStorageQuota
	if err := db.First(&quota).Error; err != nil {
		t.Fatal(err)
	}
	if quota.UsedBytes != 0 || quota.ReservedBytes != 0 {
		t.Fatalf("quota=%+v", quota)
	}
}

func TestSeparateSignedUploadsShareIssuerRateLimit(t *testing.T) {
	router := newTestRouterWithConfig(t, 1024, func(cfg *config.Config) {
		cfg.RateLimitUploadRPS = 0.001
		cfg.RateLimitUploadBurst = 1
	})
	createBucket(t, router, "signed-shared")
	first := signUpload(t, router, `{"bucket":"signed-shared","object_key":"first.txt","max_size_bytes":4}`)
	second := signUpload(t, router, `{"bucket":"signed-shared","object_key":"second.txt","max_size_bytes":4}`)
	for i, signed := range []signedUploadResponse{first, second} {
		req := httptest.NewRequest(http.MethodPut, signed.Path, strings.NewReader("data"))
		for name, value := range signed.Headers {
			req.Header.Set(name, value)
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		expected := http.StatusCreated
		if i == 1 {
			expected = http.StatusTooManyRequests
		}
		if rec.Code != expected {
			t.Fatalf("status=%d want=%d", rec.Code, expected)
		}
	}
}

func TestMultipartUploadsPreserveLiteralFilename(t *testing.T) {
	for _, kind := range []string{"batch", "site-file"} {
		t.Run(kind, func(t *testing.T) {
			router, _, db := newTestRouterWithStorageRootAndDB(t, 8192)
			createBucket(t, router, "raw-filename")
			filename := "report%20final.txt"
			path := "/api/v1/buckets/raw-filename/objects/batch"
			fields := map[string]string{"manifest": mustMarshalJSON(t, []map[string]string{{"file_field": "file", "relative_path": filename}})}
			if kind == "site-file" {
				path = "/api/v1/sites/publish/file"
				fields = map[string]string{"bucket": "raw-filename", "domains": `["filename.localhost"]`}
			}
			req := newMultipartBatchUploadRequest(t, path, fields, map[string]multipartUploadFile{"file": {Filename: filename, Content: "data", ContentType: "text/plain"}})
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			if rec.Code != http.StatusCreated {
				t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
			}
			var object model.Object
			if err := db.First(&object).Error; err != nil {
				t.Fatal(err)
			}
			if object.OriginalFilename != filename {
				t.Fatalf("filename=%q", object.OriginalFilename)
			}
		})
	}
}
