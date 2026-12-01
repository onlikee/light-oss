package handler

import (
	"encoding/json"
	"net/http"
	"os"
	"strings"

	"github.com/gin-gonic/gin"

	apperrors "light-oss/backend/internal/pkg/errors"
	"light-oss/backend/internal/pkg/response"
	"light-oss/backend/internal/service"
)

func (h *apiHandler) publishSite(c *gin.Context) {
	reader, err := c.Request.MultipartReader()
	if err != nil {
		response.Error(c, apperrors.New(http.StatusBadRequest, "invalid_multipart_request", "multipart form is invalid"))
		return
	}

	tempDir, err := os.MkdirTemp("", "light-oss-site-publish-*")
	if err != nil {
		response.Error(c, apperrors.Wrap(http.StatusInternalServerError, "batch_file_buffer_failed", "failed to buffer uploaded files", err))
		return
	}
	defer func() {
		_ = os.RemoveAll(tempDir)
	}()

	form, err := readBatchMultipartRequest(reader, tempDir, h.cfg.MaxMultipartMemoryBytes,
		"bucket", "parent_prefix", "index_document", "error_document", "enabled", "spa_fallback", "domains",
	)
	if err != nil {
		response.Error(c, err)
		return
	}

	items, err := buildUploadBatchItemsFromManifest(form.files, form.manifest)
	if err != nil {
		response.Error(c, err)
		return
	}

	domains, err := parseSitePublishDomains(form.values["domains"])
	if err != nil {
		response.Error(c, err)
		return
	}

	enabled, err := parseSitePublishBool(form.values["enabled"], true, "enabled")
	if err != nil {
		response.Error(c, err)
		return
	}
	spaFallback, err := parseSitePublishBool(form.values["spa_fallback"], true, "spa_fallback")
	if err != nil {
		response.Error(c, err)
		return
	}

	result, err := h.sitePublishService.Publish(c.Request.Context(), service.PublishSiteUploadInput{
		BucketName:    strings.TrimSpace(form.values["bucket"]),
		ParentPrefix:  strings.TrimSpace(form.values["parent_prefix"]),
		Enabled:       enabled,
		IndexDocument: strings.TrimSpace(form.values["index_document"]),
		ErrorDocument: strings.TrimSpace(form.values["error_document"]),
		SPAFallback:   spaFallback,
		Domains:       domains,
		Items:         items,
	})
	if err != nil {
		response.Error(c, err)
		return
	}

	response.JSON(c, http.StatusCreated, sitePublishResponse{
		UploadedCount: result.UploadedCount,
		Site:          siteToResponse(*result.Site),
	})
}

func parseSitePublishDomains(raw string) ([]string, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, apperrors.New(http.StatusBadRequest, "invalid_request", "domains is required")
	}

	var domains []string
	if err := json.Unmarshal([]byte(raw), &domains); err != nil {
		return nil, apperrors.New(http.StatusBadRequest, "invalid_request", "domains must be a JSON string array")
	}
	if len(domains) == 0 {
		return nil, apperrors.New(http.StatusBadRequest, "invalid_request", "domains is required")
	}

	return domains, nil
}

func parseSitePublishBool(raw string, defaultValue bool, fieldName string) (bool, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return defaultValue, nil
	}

	switch trimmed {
	case "true":
		return true, nil
	case "false":
		return false, nil
	default:
		return false, apperrors.New(http.StatusBadRequest, "invalid_request", fieldName+" must be true or false")
	}
}
