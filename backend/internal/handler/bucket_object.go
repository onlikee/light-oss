package handler

import (
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"light-oss/backend/internal/middleware"
	"light-oss/backend/internal/model"
	apperrors "light-oss/backend/internal/pkg/errors"
	"light-oss/backend/internal/pkg/response"
	"light-oss/backend/internal/service"
	"light-oss/backend/internal/signing"
)

type createBucketRequest struct {
	Name string `json:"name"`
}

type updateObjectVisibilityRequest struct {
	Visibility *string `json:"visibility"`
}

type signDownloadRequest struct {
	Bucket           string `json:"bucket"`
	ObjectKey        string `json:"object_key"`
	ExpiresInSeconds *int64 `json:"expires_in_seconds"`
}

type signUploadRequest struct {
	Bucket           string `json:"bucket"`
	ObjectKey        string `json:"object_key"`
	MaxSizeBytes     int64  `json:"max_size_bytes"`
	Visibility       string `json:"visibility"`
	AllowOverwrite   bool   `json:"allow_overwrite"`
	OriginalFilename string `json:"original_filename"`
	ContentType      string `json:"content_type"`
	ExpiresInSeconds *int64 `json:"expires_in_seconds"`
}

type bucketResponse struct {
	ID        uint64    `json:"id"`
	Name      string    `json:"name"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

type objectResponse struct {
	ID               uint64    `json:"id"`
	BucketName       string    `json:"bucket_name"`
	ObjectKey        string    `json:"object_key"`
	OriginalFilename string    `json:"original_filename"`
	Size             int64     `json:"size"`
	ContentType      string    `json:"content_type"`
	ETag             string    `json:"etag"`
	Visibility       string    `json:"visibility"`
	CreatedAt        time.Time `json:"created_at"`
	UpdatedAt        time.Time `json:"updated_at"`
}

func (h *apiHandler) createBucket(c *gin.Context) {
	var req createBucketRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.Error(c, apperrors.New(http.StatusBadRequest, "invalid_request", "request body is invalid"))
		return
	}

	bucket, err := h.bucketService.Create(c.Request.Context(), req.Name)
	if err != nil {
		response.Error(c, err)
		return
	}

	response.JSON(c, http.StatusCreated, bucketToResponse(*bucket))
}

func (h *apiHandler) listBuckets(c *gin.Context) {
	buckets, err := h.bucketService.List(c.Request.Context(), c.Query("search"))
	if err != nil {
		response.Error(c, err)
		return
	}

	items := make([]bucketResponse, 0, len(buckets))
	for _, bucket := range buckets {
		items = append(items, bucketToResponse(bucket))
	}

	response.JSON(c, http.StatusOK, gin.H{"items": items})
}

func (h *apiHandler) deleteBucket(c *gin.Context) {
	if err := h.bucketService.Delete(c.Request.Context(), c.Param("bucket")); err != nil {
		response.Error(c, err)
		return
	}

	response.NoContent(c, http.StatusNoContent)
}

func (h *apiHandler) uploadObject(c *gin.Context) {
	allowOverwrite, err := parseOptionalBool(c.GetHeader("X-Allow-Overwrite"))
	if err != nil {
		response.Error(c, apperrors.New(http.StatusBadRequest, "invalid_request", "X-Allow-Overwrite must be true or false"))
		return
	}

	object, err := h.objectService.Upload(c.Request.Context(), service.UploadObjectInput{
		BucketName:       c.Param("bucket"),
		ObjectKey:        normalizeObjectKey(c.Param("key")),
		Visibility:       c.GetHeader("X-Object-Visibility"),
		AllowOverwrite:   allowOverwrite,
		OriginalFilename: c.GetHeader("X-Original-Filename"),
		ContentType:      c.GetHeader("Content-Type"),
		Body:             c.Request.Body,
	})
	if err != nil {
		if strings.Contains(err.Error(), "http: request body too large") {
			response.Error(c, apperrors.New(http.StatusRequestEntityTooLarge, "payload_too_large", "request body exceeds configured upload size"))
			return
		}

		response.Error(c, err)
		return
	}

	response.JSON(c, http.StatusCreated, objectToResponse(*object))
}

func (h *apiHandler) authorizeObjectUpload(c *gin.Context) {
	token, hasToken := c.GetQuery("token")
	if !hasToken {
		if !h.authValidator.HasValidBearer(c) {
			response.Error(c, apperrors.New(http.StatusUnauthorized, "unauthorized", "missing or invalid bearer token"))
			c.Abort()
			return
		}
		c.Next()
		return
	}

	bucketName := c.Param("bucket")
	objectKey := normalizeObjectKey(c.Param("key"))
	claims, err := h.signService.VerifyUpload(bucketName, objectKey, token)
	if err != nil {
		response.Error(c, err)
		c.Abort()
		return
	}
	if !signedUploadHeadersMatch(c, claims) {
		response.Error(c, apperrors.New(http.StatusUnauthorized, "invalid_signature", "signed upload headers do not match"))
		c.Abort()
		return
	}
	if c.Request.ContentLength > claims.MaxSizeBytes {
		response.Error(c, apperrors.New(http.StatusRequestEntityTooLarge, "payload_too_large", "request body exceeds signed upload size"))
		c.Abort()
		return
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, claims.MaxSizeBytes)
	middleware.SetAuthenticatedIdentity(c, claims.Identity)
	c.Next()
}

func signedUploadHeadersMatch(c *gin.Context, claims *signing.UploadClaims) bool {
	visibility, err := service.ParseVisibility(c.GetHeader("X-Object-Visibility"))
	if err != nil {
		return false
	}
	allowOverwrite, err := parseOptionalBool(c.GetHeader("X-Allow-Overwrite"))
	return err == nil && claims.Visibility == string(visibility) && claims.AllowOverwrite == allowOverwrite &&
		claims.OriginalFilename == service.SanitizeOriginalFilename(c.GetHeader("X-Original-Filename")) &&
		claims.ContentType == service.NormalizeContentType(c.GetHeader("Content-Type"))
}

func (h *apiHandler) listObjects(c *gin.Context) {
	rawLimit, limitProvided := c.GetQuery("limit")
	limit, err := parseOptionalIntQuery(rawLimit, limitProvided)
	if err != nil {
		response.Error(c, apperrors.New(http.StatusBadRequest, "invalid_request", "limit must be an integer"))
		return
	}
	if limitProvided && (limit < 1 || limit > 100) {
		response.Error(c, apperrors.New(http.StatusBadRequest, "invalid_request", "limit must be between 1 and 100"))
		return
	}
	result, err := h.objectService.List(c.Request.Context(), service.ListObjectsInput{
		BucketName: c.Param("bucket"),
		Prefix:     c.Query("prefix"),
		Limit:      limit,
		Cursor:     c.Query("cursor"),
	})
	if err != nil {
		response.Error(c, err)
		return
	}

	items := make([]objectResponse, 0, len(result.Items))
	for _, object := range result.Items {
		items = append(items, objectToResponse(object))
	}

	response.JSON(c, http.StatusOK, gin.H{
		"items":       items,
		"next_cursor": result.NextCursor,
	})
}

func (h *apiHandler) updateObjectVisibility(c *gin.Context) {
	var req updateObjectVisibilityRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.Error(c, apperrors.New(http.StatusBadRequest, "invalid_request", "request body is invalid"))
		return
	}
	if req.Visibility == nil {
		response.Error(c, apperrors.New(http.StatusBadRequest, "invalid_request", "visibility is required"))
		return
	}

	object, err := h.objectService.UpdateVisibility(
		c.Request.Context(),
		c.Param("bucket"),
		normalizeObjectKey(c.Param("key")),
		*req.Visibility,
	)
	if err != nil {
		response.Error(c, err)
		return
	}

	response.JSON(c, http.StatusOK, objectToResponse(*object))
}

func (h *apiHandler) deleteObject(c *gin.Context) {
	if err := h.objectService.Delete(c.Request.Context(), c.Param("bucket"), normalizeObjectKey(c.Param("key"))); err != nil {
		response.Error(c, err)
		return
	}

	response.NoContent(c, http.StatusNoContent)
}

func (h *apiHandler) headObject(c *gin.Context) {
	h.serveObject(c, true)
}

func (h *apiHandler) downloadObject(c *gin.Context) {
	h.serveObject(c, false)
}

func (h *apiHandler) serveObject(c *gin.Context, headOnly bool) {
	bucketName := c.Param("bucket")
	objectKey := normalizeObjectKey(c.Param("key"))
	forceDownload, err := parseOptionalBoolQuery(c.Query("download"))
	if err != nil {
		response.Error(c, apperrors.New(http.StatusBadRequest, "invalid_request", "download query is invalid"))
		return
	}

	object, reader, err := h.objectService.Open(c.Request.Context(), bucketName, objectKey)
	if err != nil {
		response.Error(c, err)
		return
	}
	defer func() {
		if reader != nil {
			_ = reader.Close()
		}
	}()

	if object.Visibility == model.VisibilityPrivate {
		if headOnly {
			if !h.authValidator.HasValidBearer(c) {
				response.Error(c, apperrors.New(http.StatusUnauthorized, "unauthorized", "missing or invalid bearer token"))
				return
			}
		} else if !h.authValidator.HasValidBearer(c) {
			if err := h.signService.VerifyDownload(bucketName, objectKey, c.Query("token")); err != nil {
				response.Error(c, err)
				return
			}
		}
	}

	setObjectHeaders(c, object, forceDownload)
	if headOnly {
		c.Status(http.StatusOK)
		return
	}

	c.Status(http.StatusOK)
	if _, err := io.Copy(c.Writer, reader); err != nil {
		h.logger.Error("stream object", zap.Error(err))
	}
}

func (h *apiHandler) signDownload(c *gin.Context) {
	var req signDownloadRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.Error(c, apperrors.New(http.StatusBadRequest, "invalid_request", "request body is invalid"))
		return
	}
	expiresInSeconds, err := parseSignedExpiry(req.ExpiresInSeconds)
	if err != nil {
		response.Error(c, err)
		return
	}

	path, expiresAt, err := h.signService.GenerateDownloadPath(req.Bucket, req.ObjectKey, expiresInSeconds)
	if err != nil {
		response.Error(c, err)
		return
	}

	response.JSON(c, http.StatusOK, gin.H{
		"path":       path,
		"expires_at": expiresAt,
	})
}

func (h *apiHandler) signUpload(c *gin.Context) {
	var req signUploadRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.Error(c, apperrors.New(http.StatusBadRequest, "invalid_request", "request body is invalid"))
		return
	}
	expiresInSeconds, err := parseSignedExpiry(req.ExpiresInSeconds)
	if err != nil {
		response.Error(c, err)
		return
	}
	identity, ok := middleware.AuthenticatedIdentity(c)
	if !ok {
		response.Error(c, apperrors.New(http.StatusUnauthorized, "unauthorized", "authenticated identity is required"))
		return
	}
	signed, err := h.signService.GenerateUpload(service.SignUploadInput{
		BucketName:       req.Bucket,
		ObjectKey:        req.ObjectKey,
		MaxSizeBytes:     req.MaxSizeBytes,
		Visibility:       req.Visibility,
		AllowOverwrite:   req.AllowOverwrite,
		OriginalFilename: req.OriginalFilename,
		ContentType:      req.ContentType,
		ExpiresInSeconds: expiresInSeconds,
		Identity:         identity,
	}, h.cfg.MaxUploadSizeBytes)
	if err != nil {
		response.Error(c, err)
		return
	}
	response.JSON(c, http.StatusOK, gin.H{
		"method": http.MethodPut,
		"path":   signed.Path,
		"headers": gin.H{
			"Content-Type":        signed.Claims.ContentType,
			"X-Allow-Overwrite":   strconv.FormatBool(signed.Claims.AllowOverwrite),
			"X-Object-Visibility": signed.Claims.Visibility,
			"X-Original-Filename": url.PathEscape(signed.Claims.OriginalFilename),
		},
		"expires_at": signed.ExpiresAt,
	})
}

func parseSignedExpiry(value *int64) (int64, error) {
	if value == nil {
		return 0, nil
	}
	if *value <= 0 {
		return 0, apperrors.New(http.StatusBadRequest, "invalid_expiry", "expires_in_seconds must be greater than zero")
	}
	return *value, nil
}

func bucketToResponse(bucket model.Bucket) bucketResponse {
	return bucketResponse{
		ID:        bucket.ID,
		Name:      bucket.Name,
		CreatedAt: bucket.CreatedAt,
		UpdatedAt: bucket.UpdatedAt,
	}
}

func objectToResponse(object model.Object) objectResponse {
	return objectResponse{
		ID:               object.ID,
		BucketName:       object.BucketName,
		ObjectKey:        object.ObjectKey,
		OriginalFilename: object.OriginalFilename,
		Size:             object.Size,
		ContentType:      object.ContentType,
		ETag:             object.ETag,
		Visibility:       string(object.Visibility),
		CreatedAt:        object.CreatedAt,
		UpdatedAt:        object.UpdatedAt,
	}
}
