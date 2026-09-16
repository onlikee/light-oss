package signing

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
)

const TokenVersion = 1

var ErrInvalidToken = errors.New("invalid signed token")

type Claims struct {
	Version   int           `json:"v"`
	Operation string        `json:"operation"`
	Method    string        `json:"method"`
	Bucket    string        `json:"bucket"`
	ObjectKey string        `json:"object_key"`
	ExpiresAt int64         `json:"expires_at"`
	Upload    *UploadClaims `json:"upload,omitempty"`
}

type UploadClaims struct {
	MaxSizeBytes     int64  `json:"max_size_bytes"`
	Visibility       string `json:"visibility"`
	AllowOverwrite   bool   `json:"allow_overwrite"`
	OriginalFilename string `json:"original_filename"`
	ContentType      string `json:"content_type"`
	Identity         string `json:"identity"`
}

type Signer struct{ secret []byte }

func NewSigner(secret string) *Signer { return &Signer{secret: []byte(secret)} }

func (s *Signer) Sign(claims Claims) (string, error) {
	payload, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(payload) + "." + base64.RawURLEncoding.EncodeToString(s.signature(payload)), nil
}

func (s *Signer) Verify(token string) (Claims, error) {
	var claims Claims
	parts := strings.Split(token, ".")
	if len(parts) != 2 {
		return claims, ErrInvalidToken
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return claims, ErrInvalidToken
	}
	provided, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil || !hmac.Equal(s.signature(payload), provided) {
		return claims, ErrInvalidToken
	}
	if err := json.Unmarshal(payload, &claims); err != nil || claims.Version != TokenVersion {
		return Claims{}, ErrInvalidToken
	}
	return claims, nil
}

func (s *Signer) signature(payload []byte) []byte {
	mac := hmac.New(sha256.New, s.secret)
	_, _ = mac.Write(payload)
	return mac.Sum(nil)
}
