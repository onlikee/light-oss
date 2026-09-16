package handler_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"light-oss/backend/internal/config"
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
