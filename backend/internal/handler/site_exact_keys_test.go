package handler_test

import (
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
)

func assertSiteVersion(t *testing.T, router http.Handler, host, target, contents string, status int) {
	t.Helper()
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		req := httptest.NewRequest(method, target, nil)
		req.Host = host
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		wantBody := contents
		if method == http.MethodHead {
			wantBody = ""
		}
		wantETag := fmt.Sprintf(`"%x"`, sha256.Sum256([]byte(contents)))
		if rec.Code != status || rec.Body.String() != wantBody || rec.Header().Get("ETag") != wantETag || rec.Header().Get("Content-Length") != strconv.Itoa(len(contents)) {
			t.Fatalf("%s %s%s: got status=%d body=%q ETag=%q length=%q", method, host, target, rec.Code, rec.Body.String(), rec.Header().Get("ETag"), rec.Header().Get("Content-Length"))
		}
	}
}

func TestHostedSiteUsesExactObjectKeysAndDocumentPaths(t *testing.T) {
	router := newTestRouter(t, 8*1024)
	createBucket(t, router, "websites")
	const root = "/api/v1/buckets/websites/objects/%20pages%20/"
	uploadObject(t, router, root+"file", "plain", "public")
	uploadObject(t, router, root+"file%20", "trailing", "public")
	uploadObject(t, router, root+"file%C2%A0", "nonbreaking", "public")
	uploadObject(t, router, root+"file%20%20", "hidden", "private")
	uploadObject(t, router, root+"%20index%20", "home", "public")
	uploadObject(t, router, root+"%20error%20", "missing", "public")
	site := createSite(t, router, `{"bucket":"websites","root_prefix":"/ pages ","index_document":"/ index ","error_document":"/ error ","enabled":true,"domains":["pages.localhost"]}`)
	if site.RootPrefix != " pages /" || site.IndexDocument != " index " || site.ErrorDocument != " error " {
		t.Fatalf("site configuration changed object paths: %+v", site)
	}
	for _, path := range []string{"/file%20", fmt.Sprintf("/sites/%d/file%%20", site.ID)} {
		assertSiteVersion(t, router, "pages.localhost", path, "trailing", http.StatusOK)
	}
	assertSiteVersion(t, router, "pages.localhost", "/file", "plain", http.StatusOK)
	assertSiteVersion(t, router, "pages.localhost", "/file%C2%A0", "nonbreaking", http.StatusOK)
	assertSiteVersion(t, router, "pages.localhost", "/file%20%20", "missing", http.StatusNotFound)
	assertSiteVersion(t, router, "pages.localhost", "/", "home", http.StatusOK)
	assertSiteVersion(t, router, "pages.localhost", "/missing", "missing", http.StatusNotFound)
}

func TestPublishExistingObjectPreservesWhitespaceOnlyComponent(t *testing.T) {
	router := newTestRouter(t, 8*1024)
	createBucket(t, router, "websites")
	// The complete key is valid. Its final path component is exactly one space.
	uploadObject(t, router, "/api/v1/buckets/websites/objects/%20pages%20/%20", "chosen", "private")
	req := httptest.NewRequest(http.MethodPost, "/api/v1/sites/publish/object", strings.NewReader(`{"bucket":"websites","object_key":" pages / ","domains":["published.localhost"]}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer dev-token")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("publish object: %d %s", rec.Code, rec.Body.String())
	}
	var body apiEnvelope[siteResponse]
	decodeJSON(t, rec.Body.Bytes(), &body)
	if body.Data.RootPrefix != " pages /" || body.Data.IndexDocument != " " {
		t.Fatalf("site changed selected key: %+v", body.Data)
	}
	assertSiteVersion(t, router, "published.localhost", "/", "chosen", http.StatusOK)
}

func TestMultipartSitePublishingPreservesExactKeys(t *testing.T) {
	for _, directory := range []bool{false, true} {
		name := "file"
		if directory {
			name = "directory"
		}
		t.Run(name, func(t *testing.T) {
			router := newTestRouter(t, 8*1024)
			createBucket(t, router, "websites")
			fields := map[string]string{"bucket": "websites", "parent_prefix": " parent ", "error_document": " error ", "domains": `["deploy.localhost"]`}
			files := map[string]multipartUploadFile{"file": {Filename: " page ", Content: "published"}}
			target := "/api/v1/sites/publish/file"
			wantRoot := " parent /"
			if directory {
				target = "/api/v1/sites/publish"
				fields["manifest"] = `[
					{"file_field":"file","relative_path":" child / page "},
					{"file_field":"plain","relative_path":" child /logo.svg"},
					{"file_field":"spaced","relative_path":" child /logo.svg "}
				]`
				files["plain"] = multipartUploadFile{Filename: "logo.svg", Content: "plain"}
				files["spaced"] = multipartUploadFile{Filename: "logo.svg ", Content: "trailing"}
				fields["index_document"] = " page "
				wantRoot += " child /"
			}
			req := newMultipartBatchUploadRequest(t, target, fields, files)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			if rec.Code != http.StatusCreated {
				t.Fatalf("publish: %d %s", rec.Code, rec.Body.String())
			}
			var site siteResponse
			if directory {
				var result apiEnvelope[publishSiteResponse]
				decodeJSON(t, rec.Body.Bytes(), &result)
				site = result.Data.Site
			} else {
				var result apiEnvelope[siteResponse]
				decodeJSON(t, rec.Body.Bytes(), &result)
				site = result.Data
			}
			if site.RootPrefix != wantRoot || site.IndexDocument != " page " || site.ErrorDocument != " error " {
				t.Fatalf("wrong site configuration: %+v", site)
			}
			assertSiteVersion(t, router, "deploy.localhost", "/", "published", http.StatusOK)
			if directory {
				assertSiteVersion(t, router, "deploy.localhost", "/logo.svg", "plain", http.StatusOK)
				assertSiteVersion(t, router, "deploy.localhost", "/logo.svg%20", "trailing", http.StatusOK)
			}
		})
	}
}

func TestWhitespaceOnlyObjectKeyUploadSignAndDelete(t *testing.T) {
	router := newTestRouter(t, 8*1024)
	createBucket(t, router, "exact-keys")
	const endpoint = "/api/v1/buckets/exact-keys/objects/"
	uploadObject(t, router, endpoint+"file", "plain", "public")
	uploadObject(t, router, endpoint+"file%20", "trailing", "public")

	batch := newMultipartBatchUploadRequest(t, endpoint+"batch", map[string]string{
		"manifest": `[{"file_field":"one","relative_path":" "}]`,
	}, map[string]multipartUploadFile{
		"one": {Filename: "data.txt", Content: "space"},
	})
	batchRec := httptest.NewRecorder()
	router.ServeHTTP(batchRec, batch)
	if batchRec.Code != http.StatusCreated {
		t.Fatalf("batch upload: %d %s", batchRec.Code, batchRec.Body.String())
	}

	sign := httptest.NewRequest(http.MethodPost, "/api/v1/sign/download", strings.NewReader(
		`{"bucket":"exact-keys","object_key":" ","expires_in_seconds":300}`))
	sign.Header.Set("Authorization", "Bearer dev-token")
	sign.Header.Set("Content-Type", "application/json")
	signRec := httptest.NewRecorder()
	router.ServeHTTP(signRec, sign)
	if signRec.Code != http.StatusOK {
		t.Fatalf("sign: %d %s", signRec.Code, signRec.Body.String())
	}
	var result apiEnvelope[signResponse]
	decodeJSON(t, signRec.Body.Bytes(), &result)
	signed, err := url.Parse(result.Data.Path)
	if err != nil || signed.EscapedPath() != endpoint+"%20" {
		t.Fatalf("expected escaped space in signed path, got %q (%v)", result.Data.Path, err)
	}
	read := httptest.NewRequest(http.MethodGet, signed.RequestURI(), nil)
	readRec := httptest.NewRecorder()
	router.ServeHTTP(readRec, read)
	if readRec.Code != http.StatusOK || readRec.Body.String() != "space" {
		t.Fatalf("signed download: %d %s", readRec.Code, readRec.Body.String())
	}

	remove := httptest.NewRequest(http.MethodDelete, endpoint+"%20", nil)
	remove.Header.Set("Authorization", "Bearer dev-token")
	removeRec := httptest.NewRecorder()
	router.ServeHTTP(removeRec, remove)
	if removeRec.Code != http.StatusNoContent {
		t.Fatalf("delete: %d %s", removeRec.Code, removeRec.Body.String())
	}
	assertSiteVersion(t, router, "localhost", endpoint+"file", "plain", http.StatusOK)
	assertSiteVersion(t, router, "localhost", endpoint+"file%20", "trailing", http.StatusOK)
}
