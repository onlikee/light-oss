package service

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	apperrors "light-oss/backend/internal/pkg/errors"
	"light-oss/backend/internal/signing"
)

const (
	signOperationDownload = "object-download"
	signOperationUpload   = "object-upload"
)

type SignUploadInput struct {
	BucketName       string
	ObjectKey        string
	MaxSizeBytes     int64
	Visibility       string
	AllowOverwrite   bool
	OriginalFilename string
	ContentType      string
	ExpiresInSeconds int64
	Identity         string
}

type SignedUpload struct {
	Path      string
	ExpiresAt int64
	Claims    signing.UploadClaims
}

type SignService struct {
	signer     *signing.Signer
	defaultTTL int64
	maxTTL     int64
}

func NewSignService(signer *signing.Signer, defaultTTL int64, maxTTL int64) *SignService {
	return &SignService{
		signer:     signer,
		defaultTTL: defaultTTL,
		maxTTL:     maxTTL,
	}
}

func (s *SignService) GenerateDownloadPath(bucketName string, objectKey string, expiresInSeconds int64) (string, int64, error) {
	if err := ValidateBucketName(bucketName); err != nil {
		return "", 0, err
	}
	if err := ValidateObjectKey(objectKey); err != nil {
		return "", 0, err
	}
	expiresAt, err := s.expiry(expiresInSeconds)
	if err != nil {
		return "", 0, err
	}
	token, err := s.signer.Sign(signing.Claims{
		Version:   signing.TokenVersion,
		Operation: signOperationDownload,
		Method:    http.MethodGet,
		Bucket:    bucketName,
		ObjectKey: objectKey,
		ExpiresAt: expiresAt,
	})
	if err != nil {
		return "", 0, apperrors.Wrap(http.StatusInternalServerError, "signing_failed", "failed to sign download", err)
	}
	return signedObjectPath(bucketName, objectKey, token), expiresAt, nil
}

func (s *SignService) GenerateUpload(input SignUploadInput, systemMaxSize int64) (*SignedUpload, error) {
	if err := ValidateBucketName(input.BucketName); err != nil {
		return nil, err
	}
	if err := ValidateUserObjectKey(input.ObjectKey); err != nil {
		return nil, err
	}
	if input.MaxSizeBytes <= 0 || input.MaxSizeBytes > systemMaxSize {
		return nil, apperrors.New(http.StatusBadRequest, "invalid_upload_size", "max_size_bytes must be greater than zero and not exceed the configured upload size")
	}
	visibility, err := ParseVisibility(input.Visibility)
	if err != nil {
		return nil, err
	}
	if input.Identity == "" {
		return nil, apperrors.New(http.StatusUnauthorized, "unauthorized", "authenticated identity is required")
	}
	contentType := NormalizeContentType(input.ContentType)
	if strings.ContainsAny(contentType, "\r\n") {
		return nil, apperrors.New(http.StatusBadRequest, "invalid_content_type", "content_type must be a valid HTTP header value")
	}
	expiresAt, err := s.expiry(input.ExpiresInSeconds)
	if err != nil {
		return nil, err
	}
	upload := signing.UploadClaims{
		MaxSizeBytes:     input.MaxSizeBytes,
		Visibility:       string(visibility),
		AllowOverwrite:   input.AllowOverwrite,
		OriginalFilename: SanitizeOriginalFilename(input.OriginalFilename),
		ContentType:      contentType,
		Identity:         input.Identity,
	}
	token, err := s.signer.Sign(signing.Claims{
		Version:   signing.TokenVersion,
		Operation: signOperationUpload,
		Method:    http.MethodPut,
		Bucket:    input.BucketName,
		ObjectKey: input.ObjectKey,
		ExpiresAt: expiresAt,
		Upload:    &upload,
	})
	if err != nil {
		return nil, apperrors.Wrap(http.StatusInternalServerError, "signing_failed", "failed to sign upload", err)
	}
	return &SignedUpload{
		Path:      signedObjectPath(input.BucketName, input.ObjectKey, token),
		ExpiresAt: expiresAt,
		Claims:    upload,
	}, nil
}

func (s *SignService) VerifyDownload(bucketName string, objectKey string, token string) error {
	claims, err := s.verify(token)
	if err != nil {
		return err
	}
	if claims.Operation != signOperationDownload || claims.Method != http.MethodGet || claims.Bucket != bucketName || claims.ObjectKey != objectKey || claims.Upload != nil {
		return invalidSignature()
	}
	return nil
}

func (s *SignService) VerifyUpload(bucketName string, objectKey string, token string) (*signing.UploadClaims, error) {
	claims, err := s.verify(token)
	if err != nil {
		return nil, err
	}
	if claims.Operation != signOperationUpload || claims.Method != http.MethodPut || claims.Bucket != bucketName || claims.ObjectKey != objectKey || claims.Upload == nil {
		return nil, invalidSignature()
	}
	return claims.Upload, nil
}

func (s *SignService) verify(token string) (signing.Claims, error) {
	if token == "" {
		return signing.Claims{}, invalidSignature()
	}
	claims, err := s.signer.Verify(token)
	if err != nil {
		return signing.Claims{}, invalidSignature()
	}
	if time.Now().UTC().Unix() > claims.ExpiresAt {
		return signing.Claims{}, apperrors.New(http.StatusUnauthorized, "signature_expired", "signature has expired")
	}
	return claims, nil
}

func (s *SignService) expiry(seconds int64) (int64, error) {
	if seconds <= 0 {
		seconds = s.defaultTTL
	}
	if seconds > s.maxTTL {
		return 0, apperrors.New(http.StatusBadRequest, "invalid_expiry", "expires_in_seconds exceeds maximum")
	}
	return time.Now().UTC().Add(time.Duration(seconds) * time.Second).Unix(), nil
}

func signedObjectPath(bucketName, objectKey, token string) string {
	path := fmt.Sprintf("/api/v1/buckets/%s/objects/%s", bucketName, escapeObjectKey(objectKey))
	values := url.Values{}
	values.Set("token", token)
	return path + "?" + values.Encode()
}

func invalidSignature() error {
	return apperrors.New(http.StatusUnauthorized, "invalid_signature", "signature is invalid")
}

func escapeObjectKey(objectKey string) string {
	parts := strings.Split(objectKey, "/")
	escaped := make([]string, 0, len(parts))
	for _, part := range parts {
		escaped = append(escaped, url.PathEscape(part))
	}

	return strings.Join(escaped, "/")
}
