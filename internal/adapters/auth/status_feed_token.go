package auth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"fmt"
	"strconv"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

const statusFeedTokenPurpose = "status_page_feed"

// StatusFeedTokenCodec signs purpose-bound status-page feed capabilities with
// the application JWT secret. It stores no plaintext token server-side.
type StatusFeedTokenCodec struct {
	signingKey []byte
}

type statusFeedTokenClaims struct {
	Purpose       string `json:"purpose"`
	AccessBinding string `json:"access_binding"`
	jwt.RegisteredClaims
}

// NewStatusFeedTokenCodec creates a feed-token codec using the application JWT secret.
func NewStatusFeedTokenCodec(signingKey string) *StatusFeedTokenCodec {
	return &StatusFeedTokenCodec{signingKey: []byte(signingKey)}
}

// Issue implements ports.StatusFeedTokenCodec.
func (c *StatusFeedTokenCodec) Issue(statusPageID int64, accessHash string) (string, error) {
	if statusPageID <= 0 || accessHash == "" || len(c.signingKey) == 0 {
		return "", fmt.Errorf("issue status feed token: %w", ports.ErrStatusFeedToken)
	}

	jtiBytes := make([]byte, 32)
	if _, err := rand.Read(jtiBytes); err != nil {
		return "", fmt.Errorf("issue status feed token: random identifier: %w", err)
	}
	now := time.Now().UTC()
	claims := statusFeedTokenClaims{
		Purpose:       statusFeedTokenPurpose,
		AccessBinding: c.accessBinding(accessHash),
		RegisteredClaims: jwt.RegisteredClaims{
			Subject:  strconv.FormatInt(statusPageID, 10),
			ID:       base64.RawURLEncoding.EncodeToString(jtiBytes),
			IssuedAt: jwt.NewNumericDate(now),
		},
	}
	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	signed, err := token.SignedString(c.signingKey)
	if err != nil {
		return "", fmt.Errorf("issue status feed token: sign: %w", err)
	}
	return signed, nil
}

// Verify implements ports.StatusFeedTokenCodec.
func (c *StatusFeedTokenCodec) Verify(tokenString string, statusPageID int64, accessHash string) error {
	if tokenString == "" || statusPageID <= 0 || accessHash == "" || len(c.signingKey) == 0 {
		return ports.ErrStatusFeedToken
	}

	claims := new(statusFeedTokenClaims)
	token, err := jwt.ParseWithClaims(
		tokenString,
		claims,
		func(token *jwt.Token) (any, error) {
			if token.Method != jwt.SigningMethodHS256 {
				return nil, fmt.Errorf("%w: unexpected signing method", ports.ErrStatusFeedToken)
			}
			return c.signingKey, nil
		},
		jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}),
	)
	if err != nil || !token.Valid {
		return fmt.Errorf("%w: signature or claims", ports.ErrStatusFeedToken)
	}
	if claims.Purpose != statusFeedTokenPurpose || claims.ID == "" {
		return fmt.Errorf("%w: purpose or identifier", ports.ErrStatusFeedToken)
	}
	pageID, err := strconv.ParseInt(claims.Subject, 10, 64)
	if err != nil || pageID != statusPageID {
		return fmt.Errorf("%w: page scope", ports.ErrStatusFeedToken)
	}
	expectedBinding := c.accessBinding(accessHash)
	if subtle.ConstantTimeCompare([]byte(claims.AccessBinding), []byte(expectedBinding)) != 1 {
		return fmt.Errorf("%w: revoked", ports.ErrStatusFeedToken)
	}
	return nil
}

func (c *StatusFeedTokenCodec) accessBinding(accessHash string) string {
	mac := hmac.New(sha256.New, c.signingKey)
	_, _ = mac.Write([]byte(statusFeedTokenPurpose))
	_, _ = mac.Write([]byte{0})
	_, _ = mac.Write([]byte(accessHash))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

var _ ports.StatusFeedTokenCodec = (*StatusFeedTokenCodec)(nil)
