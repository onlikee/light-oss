package service

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"light-oss/backend/internal/signing"
)

func TestSignedOperationsCannotBeInterchanged(t *testing.T) {
	signer := signing.NewSigner("secret")
	service := NewSignService(signer, 300, 3600)
	downloadPath, _, err := service.GenerateDownloadPath("demo-bucket", "a.txt", 60)
	if err != nil {
		t.Fatalf("sign download: %v", err)
	}
	downloadToken := tokenFromPath(t, downloadPath)
	if _, err := service.VerifyUpload("demo-bucket", "a.txt", downloadToken); err == nil {
		t.Fatal("download token must not authorize upload")
	}
	upload, err := service.GenerateUpload(SignUploadInput{BucketName: "demo-bucket", ObjectKey: "a.txt", MaxSizeBytes: 10, Identity: "identity"}, 100)
	if err != nil {
		t.Fatalf("sign upload: %v", err)
	}
	if err := service.VerifyDownload("demo-bucket", "a.txt", tokenFromPath(t, upload.Path)); err == nil {
		t.Fatal("upload token must not authorize download")
	}
}

func TestSignedTokenExpiryIsEnforced(t *testing.T) {
	signer := signing.NewSigner("secret")
	service := NewSignService(signer, 300, 3600)
	token, err := signer.Sign(signing.Claims{
		Version: signing.TokenVersion, Operation: signOperationDownload, Method: http.MethodGet,
		Bucket: "demo-bucket", ObjectKey: "a.txt", ExpiresAt: time.Now().Add(-time.Second).Unix(),
	})
	if err != nil {
		t.Fatalf("sign expired token: %v", err)
	}
	if err := service.VerifyDownload("demo-bucket", "a.txt", token); err == nil {
		t.Fatal("expired token must be rejected")
	}
}

func TestSignedUploadUsesUTF8SafeFilenameNormalization(t *testing.T) {
	service := NewSignService(signing.NewSigner("secret"), 300, 3600)
	upload, err := service.GenerateUpload(SignUploadInput{
		BucketName: "demo-bucket", ObjectKey: "a.txt", MaxSizeBytes: 10,
		OriginalFilename: strings.Repeat("界", 100) + ".txt", Identity: "identity",
	}, 100)
	if err != nil {
		t.Fatalf("sign upload: %v", err)
	}
	if len(upload.Claims.OriginalFilename) > 255 || !utf8.ValidString(upload.Claims.OriginalFilename) {
		t.Fatalf("filename is not valid UTF-8 within 255 bytes: %q", upload.Claims.OriginalFilename)
	}
}

func tokenFromPath(t *testing.T, path string) string {
	t.Helper()
	parsed, err := url.Parse(path)
	if err != nil {
		t.Fatalf("parse signed path: %v", err)
	}
	return parsed.Query().Get("token")
}
