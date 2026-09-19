package service

import (
	"net/http"

	"light-oss/backend/internal/model"
	apperrors "light-oss/backend/internal/pkg/errors"
)

// uploadMetadata contains domain values; transport decoding happens at the HTTP boundary.
type uploadMetadata struct {
	Visibility       model.Visibility
	OriginalFilename string
	ContentType      string
}

func normalizeUploadMetadata(visibility, filename, contentType string) (uploadMetadata, error) {
	parsed, err := ParseVisibility(visibility)
	if err != nil {
		return uploadMetadata{}, err
	}
	normalized := NormalizeContentType(contentType)
	for _, character := range normalized {
		if (character < 32 && character != '\t') || character == 127 {
			return uploadMetadata{}, apperrors.New(http.StatusBadRequest, "invalid_content_type", "content_type must be a valid HTTP header value")
		}
	}
	return uploadMetadata{
		Visibility:       parsed,
		OriginalFilename: SanitizeOriginalFilename(filename),
		ContentType:      normalized,
	}, nil
}
