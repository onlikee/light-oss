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
	if _, err := service.VerifyUpload("demo-bucket", "a.txt", downloadToken, nil); err == nil {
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
	token, err := service.sign(signedClaims{
		Version: signTokenVersion, Operation: signOperationDownload, Method: http.MethodGet,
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
		OriginalFilename: "a" + strings.Repeat("界", 100) + ".txt", Identity: "identity",
	}, 100)
	if err != nil {
		t.Fatalf("sign upload: %v", err)
	}
	filename, err := url.PathUnescape(upload.Headers["X-Original-Filename"])
	if err != nil {
		t.Fatal(err)
	}
	if len(filename) > 255 || !utf8.ValidString(filename) {
		t.Fatalf("filename is not valid UTF-8 within 255 bytes: %q", filename)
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

func TestUploadGrantRejectsExpiredOrMismatchedClaims(t *testing.T) {
	s := NewSignService(signing.NewSigner("secret"), 300, 3600)
	upload, err := s.GenerateUpload(SignUploadInput{BucketName: "demo-bucket", ObjectKey: "a.txt", MaxSizeBytes: 4, Identity: "issuer"}, 100)
	if err != nil {
		t.Fatal(err)
	}
	claims, err := s.verify(tokenFromPath(t, upload.Path))
	if err != nil {
		t.Fatal(err)
	}
	headers := http.Header{}
	for name, value := range upload.Headers {
		headers.Set(name, value)
	}
	for name, mutate := range map[string]func(*signedClaims){
		"expired": func(c *signedClaims) { c.ExpiresAt = time.Now().Add(-time.Second).Unix() },
		"method":  func(c *signedClaims) { c.Method = http.MethodGet },
		"version": func(c *signedClaims) { c.Version++ },
		"bucket":  func(c *signedClaims) { c.Bucket = "other-bucket" },
		"key":     func(c *signedClaims) { c.ObjectKey = "other.txt" },
	} {
		t.Run(name, func(t *testing.T) {
			changed := claims
			mutate(&changed)
			token, err := s.sign(changed)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.VerifyUpload("demo-bucket", "a.txt", token, headers); err == nil {
				t.Fatal("invalid upload grant was accepted")
			}
		})
	}
}
