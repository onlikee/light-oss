package service

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	apperrors "light-oss/backend/internal/pkg/errors"
	"light-oss/backend/internal/signing"
)

const (
	signTokenVersion      = 1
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
	Method    string            `json:"method"`
	Path      string            `json:"path"`
	Headers   map[string]string `json:"headers"`
	ExpiresAt int64             `json:"expires_at"`
}

type UploadAuthorization struct {
	MaxSizeBytes int64
	Identity     string
}

// Token serialization belongs to this service, not its HTTP callers or the MAC primitive.
type signedClaims struct {
	Version   int           `json:"v"`
	Operation string        `json:"operation"`
	Method    string        `json:"method"`
	Bucket    string        `json:"bucket"`
	ObjectKey string        `json:"object_key"`
	ExpiresAt int64         `json:"expires_at"`
	Upload    *uploadClaims `json:"upload,omitempty"`
}

type uploadClaims struct {
	MaxSizeBytes     int64  `json:"max_size_bytes"`
	Visibility       string `json:"visibility"`
	AllowOverwrite   bool   `json:"allow_overwrite"`
	OriginalFilename string `json:"original_filename"`
	ContentType      string `json:"content_type"`
	Identity         string `json:"identity"`
}

func (u uploadClaims) headers() map[string]string {
	return map[string]string{
		"Content-Type":        u.ContentType,
		"X-Allow-Overwrite":   strconv.FormatBool(u.AllowOverwrite),
		"X-Object-Visibility": u.Visibility,
		"X-Original-Filename": url.PathEscape(u.OriginalFilename),
	}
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
	token, err := s.sign(signedClaims{
		Version:   signTokenVersion,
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
	metadata, err := normalizeUploadMetadata(input.Visibility, input.OriginalFilename, input.ContentType)
	if err != nil {
		return nil, err
	}
	if input.Identity == "" {
		return nil, apperrors.New(http.StatusUnauthorized, "unauthorized", "authenticated identity is required")
	}
	expiresAt, err := s.expiry(input.ExpiresInSeconds)
	if err != nil {
		return nil, err
	}
	upload := uploadClaims{
		MaxSizeBytes:     input.MaxSizeBytes,
		Visibility:       string(metadata.Visibility),
		AllowOverwrite:   input.AllowOverwrite,
		OriginalFilename: metadata.OriginalFilename,
		ContentType:      metadata.ContentType,
		Identity:         input.Identity,
	}
	token, err := s.sign(signedClaims{
		Version:   signTokenVersion,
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
		Method:    http.MethodPut,
		Path:      signedObjectPath(input.BucketName, input.ObjectKey, token),
		ExpiresAt: expiresAt,
		Headers:   upload.headers(),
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

func (s *SignService) VerifyUpload(bucketName string, objectKey string, token string, headers http.Header) (*UploadAuthorization, error) {
	claims, err := s.verify(token)
	if err != nil {
		return nil, err
	}
	if claims.Operation != signOperationUpload || claims.Method != http.MethodPut || claims.Bucket != bucketName || claims.ObjectKey != objectKey || claims.Upload == nil {
		return nil, invalidSignature()
	}
	for name, expected := range claims.Upload.headers() {
		values := headers.Values(name)
		if len(values) != 1 || values[0] != expected {
			return nil, invalidSignature()
		}
	}
	return &UploadAuthorization{MaxSizeBytes: claims.Upload.MaxSizeBytes, Identity: claims.Upload.Identity}, nil
}

func (s *SignService) verify(token string) (signedClaims, error) {
	if token == "" {
		return signedClaims{}, invalidSignature()
	}
	payload, err := s.signer.Verify(token)
	if err != nil {
		return signedClaims{}, invalidSignature()
	}
	var claims signedClaims
	if err := json.Unmarshal(payload, &claims); err != nil || claims.Version != signTokenVersion {
		return signedClaims{}, invalidSignature()
	}
	if time.Now().UTC().Unix() > claims.ExpiresAt {
		return signedClaims{}, apperrors.New(http.StatusUnauthorized, "signature_expired", "signature has expired")
	}
	return claims, nil
}

func (s *SignService) sign(claims signedClaims) (string, error) {
	payload, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	return s.signer.Sign(payload), nil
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
