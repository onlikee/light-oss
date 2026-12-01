package handler

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"path"
	"slices"
	"strings"

	"github.com/gin-gonic/gin"

	apperrors "light-oss/backend/internal/pkg/errors"
	"light-oss/backend/internal/pkg/response"
	"light-oss/backend/internal/service"
)

type uploadBatchManifestItemRequest struct {
	FileField    string `json:"file_field"`
	RelativePath string `json:"relative_path"`
}

type uploadBatchResponse struct {
	UploadedCount int              `json:"uploaded_count"`
	Items         []objectResponse `json:"items"`
}

type streamedUploadBatchFile struct {
	Filename    string
	ContentType string
	TempPath    string
	Size        uint64
	PartCount   int
}

func (h *apiHandler) uploadObjectBatch(c *gin.Context) {
	reader, err := c.Request.MultipartReader()
	if err != nil {
		response.Error(c, apperrors.New(http.StatusBadRequest, "invalid_multipart_request", "multipart form is invalid"))
		return
	}

	tempDir, err := os.MkdirTemp("", "light-oss-batch-*")
	if err != nil {
		response.Error(c, apperrors.Wrap(http.StatusInternalServerError, "batch_file_buffer_failed", "failed to buffer uploaded files", err))
		return
	}
	defer func() {
		_ = os.RemoveAll(tempDir)
	}()

	form, err := readBatchMultipartRequest(reader, tempDir, h.cfg.MaxMultipartMemoryBytes, "prefix", "visibility")
	if err != nil {
		response.Error(c, err)
		return
	}

	prefix := strings.TrimSpace(form.values["prefix"])
	visibility := strings.TrimSpace(form.values["visibility"])
	allowOverwrite, err := parseOptionalBool(c.GetHeader("X-Allow-Overwrite"))
	if err != nil {
		response.Error(c, apperrors.New(http.StatusBadRequest, "invalid_request", "X-Allow-Overwrite must be true or false"))
		return
	}

	items, err := buildUploadBatchItemsFromManifest(form.files, form.manifest)
	if err != nil {
		response.Error(c, err)
		return
	}

	result, err := h.objectService.UploadBatch(c.Request.Context(), service.UploadObjectBatchInput{
		BucketName:     c.Param("bucket"),
		Prefix:         prefix,
		Visibility:     visibility,
		AllowOverwrite: allowOverwrite,
		Items:          items,
	})
	if err != nil {
		response.Error(c, err)
		return
	}

	objects := make([]objectResponse, 0, len(result.Items))
	for _, item := range result.Items {
		objects = append(objects, objectToResponse(item))
	}

	response.JSON(c, http.StatusCreated, uploadBatchResponse{
		UploadedCount: result.UploadedCount,
		Items:         objects,
	})
}

func buildUploadBatchItemsFromManifest(
	fileParts map[string]*streamedUploadBatchFile,
	manifest []uploadBatchManifestItemRequest,
) ([]service.UploadObjectBatchItemInput, error) {
	seenFileFields := make(map[string]struct{}, len(manifest))
	items := make([]service.UploadObjectBatchItemInput, 0, len(manifest))

	for _, entry := range manifest {
		fileField := strings.TrimSpace(entry.FileField)
		relativePath := strings.TrimSpace(entry.RelativePath)
		if fileField == "" || relativePath == "" {
			return nil, apperrors.New(http.StatusBadRequest, "invalid_batch_manifest", "manifest entry is invalid")
		}
		if _, exists := seenFileFields[fileField]; exists {
			return nil, apperrors.New(http.StatusBadRequest, "invalid_batch_manifest", "manifest contains duplicate file fields")
		}
		seenFileFields[fileField] = struct{}{}

		filePart, err := getSingleStreamedMultipartFile(fileParts, fileField)
		if err != nil {
			return nil, err
		}

		currentFilePart := filePart
		originalFilename := strings.TrimSpace(currentFilePart.Filename)
		if originalFilename == "" {
			originalFilename = path.Base(relativePath)
		}

		items = append(items, service.UploadObjectBatchItemInput{
			RelativePath:     relativePath,
			OriginalFilename: originalFilename,
			ContentType:      currentFilePart.ContentType,
			Size:             &currentFilePart.Size,
			Open: func() (io.ReadCloser, error) {
				file, err := os.Open(currentFilePart.TempPath)
				if err != nil {
					return nil, err
				}

				return file, nil
			},
		})
	}

	return items, nil
}

type batchMultipartForm struct {
	files    map[string]*streamedUploadBatchFile
	values   map[string]string
	manifest []uploadBatchManifestItemRequest
}

func readBatchMultipartRequest(reader *multipart.Reader, tempDir string, metadataBudget int64, fields ...string) (*batchMultipartForm, error) {
	form := &batchMultipartForm{
		files:  make(map[string]*streamedUploadBatchFile),
		values: make(map[string]string),
	}
	// A nonpositive file-memory setting still permits ordinary form fields,
	// just as net/http does for disk-backed multipart forms.
	if metadataBudget <= 0 {
		metadataBudget = 8 << 20
	}
	fileCount := 0
	for {
		part, err := reader.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, multipartReadError(err)
		}

		name := strings.TrimSpace(part.FormName())
		filename := part.FileName()
		if filename != "" {
			fileCount++
			if fileCount > service.MaxBatchUploadItems {
				return nil, apperrors.New(http.StatusBadRequest, "invalid_batch_manifest", "batch contains too many file parts")
			}
		}

		_, haveValue := form.values[name]
		wantManifest := name == "manifest" && form.manifest == nil
		switch {
		case name != "" && filename != "":
			if previous := form.files[name]; previous != nil {
				previous.PartCount++
				break
			}
			contentType := part.Header.Get("Content-Type")
			metadataBudget -= int64(len(name) + len(filename) + len(contentType))
			if metadataBudget < 0 {
				return nil, multipartMetadataTooLarge()
			}
			tempPath, size, err := writeMultipartFilePart(tempDir, part)
			if err != nil {
				return nil, err
			}
			form.files[strings.Clone(name)] = &streamedUploadBatchFile{
				Filename:    strings.Clone(filename),
				ContentType: strings.Clone(contentType),
				TempPath:    tempPath,
				Size:        size,
				PartCount:   1,
			}
			continue
		case filename == "" && (wantManifest || (!haveValue && slices.Contains(fields, name))):
			raw, err := readMultipartMetadata(part, metadataBudget)
			if err != nil {
				return nil, err
			}
			metadataBudget -= int64(len(raw))
			if wantManifest {
				form.manifest, err = parseUploadBatchManifestValue(raw)
				if err != nil {
					return nil, err
				}
			} else {
				form.values[strings.Clone(name)] = strings.TrimSpace(string(raw))
			}
			continue
		}

		// Ignore unused and repeated fields without buffering their contents.
		if err := drainMultipartPart(part); err != nil {
			return nil, err
		}
	}
	if form.manifest == nil {
		return nil, apperrors.New(http.StatusBadRequest, "invalid_batch_manifest", "manifest is required")
	}
	return form, nil
}

func readMultipartMetadata(part *multipart.Part, remaining int64) ([]byte, error) {
	raw, err := io.ReadAll(http.MaxBytesReader(nil, part, remaining))
	if err != nil {
		var limit *http.MaxBytesError
		if errors.As(err, &limit) && limit.Limit == remaining {
			return nil, multipartMetadataTooLarge()
		}
		return nil, multipartReadError(err)
	}
	return raw, nil
}

func multipartMetadataTooLarge() error {
	return apperrors.New(http.StatusRequestEntityTooLarge, "payload_too_large", "multipart metadata exceeds the configured size limit")
}

func multipartReadError(err error) error {
	if isRequestBodyTooLarge(err) {
		return apperrors.New(http.StatusRequestEntityTooLarge, "payload_too_large", "request body exceeds configured upload size")
	}
	return apperrors.New(http.StatusBadRequest, "invalid_multipart_request", "multipart form is invalid")
}

func parseUploadBatchManifestValue(raw []byte) ([]uploadBatchManifestItemRequest, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	invalid := apperrors.New(http.StatusBadRequest, "invalid_batch_manifest", "manifest is invalid")
	start, err := decoder.Token()
	if err != nil || start != json.Delim('[') {
		return nil, invalid
	}

	var manifest []uploadBatchManifestItemRequest
	for decoder.More() {
		if len(manifest) == service.MaxBatchUploadItems {
			return nil, apperrors.New(http.StatusBadRequest, "invalid_batch_manifest", "manifest contains too many files")
		}
		var item uploadBatchManifestItemRequest
		if err := decoder.Decode(&item); err != nil {
			return nil, invalid
		}
		manifest = append(manifest, item)
	}
	if end, err := decoder.Token(); err != nil || end != json.Delim(']') {
		return nil, invalid
	}
	if _, err := decoder.Token(); err != io.EOF {
		return nil, invalid
	}
	if len(manifest) == 0 {
		return nil, apperrors.New(http.StatusBadRequest, "invalid_batch_manifest", "manifest must contain at least one file")
	}
	return manifest, nil
}

func getSingleStreamedMultipartFile(
	fileParts map[string]*streamedUploadBatchFile,
	fileField string,
) (*streamedUploadBatchFile, error) {
	filePart, exists := fileParts[fileField]
	if !exists {
		return nil, apperrors.New(http.StatusBadRequest, "batch_file_missing", "manifest references a missing file")
	}
	if filePart.PartCount > 1 {
		return nil, apperrors.New(http.StatusBadRequest, "invalid_batch_manifest", "manifest must reference exactly one file per field")
	}

	return filePart, nil
}

func writeMultipartFilePart(tempDir string, part *multipart.Part) (string, uint64, error) {
	tempFile, err := os.CreateTemp(tempDir, "part-*")
	if err != nil {
		_ = part.Close()
		return "", 0, apperrors.Wrap(http.StatusInternalServerError, "batch_file_buffer_failed", "failed to buffer uploaded files", err)
	}

	tempPath := tempFile.Name()
	size, err := io.Copy(tempFile, part)
	if err != nil {
		_ = tempFile.Close()
		_ = part.Close()
		_ = os.Remove(tempPath)
		if isRequestBodyTooLarge(err) {
			return "", 0, apperrors.New(http.StatusRequestEntityTooLarge, "payload_too_large", "request body exceeds configured upload size")
		}

		return "", 0, apperrors.New(http.StatusBadRequest, "invalid_multipart_request", "multipart form is invalid")
	}
	if err := tempFile.Close(); err != nil {
		_ = part.Close()
		_ = os.Remove(tempPath)
		return "", 0, apperrors.Wrap(http.StatusInternalServerError, "batch_file_buffer_failed", "failed to buffer uploaded files", err)
	}
	if err := part.Close(); err != nil {
		_ = os.Remove(tempPath)
		return "", 0, apperrors.New(http.StatusBadRequest, "invalid_multipart_request", "multipart form is invalid")
	}

	return tempPath, uint64(size), nil
}

func drainMultipartPart(part *multipart.Part) error {
	if _, err := io.Copy(io.Discard, part); err != nil {
		_ = part.Close()
		if isRequestBodyTooLarge(err) {
			return apperrors.New(http.StatusRequestEntityTooLarge, "payload_too_large", "request body exceeds configured upload size")
		}

		return apperrors.New(http.StatusBadRequest, "invalid_multipart_request", "multipart form is invalid")
	}
	if err := part.Close(); err != nil {
		return apperrors.New(http.StatusBadRequest, "invalid_multipart_request", "multipart form is invalid")
	}

	return nil
}

func isRequestBodyTooLarge(err error) bool {
	var tooLarge *http.MaxBytesError
	return errors.As(err, &tooLarge)
}
