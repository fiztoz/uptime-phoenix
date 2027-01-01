// Package auth provides adapters for the ports.Authenticator interface.
package auth

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"golang.org/x/crypto/bcrypt"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

// ticketPurpose is a private JWT claim value that distinguishes a 2FA
// challenge ticket from a regular session token. Keeping it as a typed
// constant prevents typos and keeps all usages auditable.
const ticketPurpose = "2fa_challenge"

// ticketTTL is the lifetime of a 2FA challenge ticket — short enough to
// limit the window in which a stolen ticket can be redeemed, long enough
// to let a user fumble for their authenticator app.
const ticketTTL = 5 * time.Minute

// credentialClaim names the claim that ties a token to the password its user had
// when it was issued. Changing the password ends every token that carries the
// previous value.
const credentialClaim = "cred"

// credentialClaimDomain separates this use of the signing key from the
// signature itself.
const credentialClaimDomain = "phoenix-session-credential\x00"

// Session JWT lifetime bounds. expireHours <= 0 used to mint a token whose
// exp was at or before iat (JWT_EXPIRE_HOURS=0) or in the past (negative).
// The dashboard then upgraded the WebSocket (101) and the hub immediately
// closed it as unauthorized — an already-expired session looks like
// "pending forever". Clamp instead of trusting the env blindly.
const (
	defaultSessionExpireHours = 24
	maxSessionExpireHours     = 24 * 365
)

func normalizeSessionExpireHours(hours int) int {
	if hours <= 0 {
		return defaultSessionExpireHours
	}
	if hours > maxSessionExpireHours {
		return maxSessionExpireHours
	}
	return hours
}

// JWTAuthenticator implements ports.Authenticator using HS256-signed JWTs.
type JWTAuthenticator struct {
	signingKey  []byte
	expireHours int
	userRepo    ports.UserRepository
}

// NewJWTAuthenticator creates a new JWT-based authenticator.
// signingKey is the HMAC secret used to sign and verify tokens.
// expireHours controls the lifetime of a regular session token; values
// outside (0, 1 year] are clamped so a bad JWT_EXPIRE_HOURS cannot mint
// an already-expired session.
func NewJWTAuthenticator(signingKey string, expireHours int, userRepo ports.UserRepository) *JWTAuthenticator {
	return &JWTAuthenticator{
		signingKey:  []byte(signingKey),
		expireHours: normalizeSessionExpireHours(expireHours),
		userRepo:    userRepo,
	}
}

// Login authenticates a user and returns a JWT session token.
func (a *JWTAuthenticator) Login(ctx context.Context, username, password string) (string, error) {
	user, err := a.userRepo.GetByUsername(ctx, username)
	if err != nil {
		return "", fmt.Errorf("login: %w", err)
	}
	if !user.Active {
		return "", fmt.Errorf("login: user is inactive")
	}

	if err := bcrypt.CompareHashAndPassword([]byte(user.PasswordHash), []byte(password)); err != nil {
		return "", fmt.Errorf("login: invalid credentials")
	}

	return a.signToken(user.ID, "session", time.Duration(a.expireHours)*time.Hour, a.credentialFingerprint(user))
}

// VerifyToken validates a JWT session token and returns the user ID.
//
// Tokens that are valid but carry a non-session purpose (e.g. a 2FA ticket)
// are rejected — only the AuthMiddleware and similar session consumers
// should use this method. The 2FA ticket has its own verifier.
func (a *JWTAuthenticator) VerifyToken(ctx context.Context, tokenStr string) (int64, error) {
	userID, _, err := a.VerifySessionToken(ctx, tokenStr)
	return userID, err
}

// VerifySessionToken validates a JWT session token and returns both its user ID
// and absolute expiry so long-lived transports can enforce the same deadline.
func (a *JWTAuthenticator) VerifySessionToken(_ context.Context, tokenStr string) (int64, time.Time, error) {
	claims, err := a.parseClaims(tokenStr)
	if err != nil {
		return 0, time.Time{}, err
	}
	if purpose, _ := claims["purpose"].(string); purpose != "session" {
		return 0, time.Time{}, fmt.Errorf("verify token: unexpected token purpose %q", purpose)
	}
	userID, err := a.userIDFromClaims(claims)
	if err != nil {
		return 0, time.Time{}, err
	}
	expiresAt, err := claims.GetExpirationTime()
	if err != nil || expiresAt == nil {
		return 0, time.Time{}, fmt.Errorf("verify token: exp claim missing or invalid")
	}
	return userID, expiresAt.Time.UTC(), nil
}

// IssuePending2FATicket signs a short-lived ticket that records a successful
// password step. It carries only the user ID and a purpose claim, never
// any privileges on its own.
func (a *JWTAuthenticator) IssuePending2FATicket(ctx context.Context, userID int64) (string, error) {
	return a.issueFor(ctx, userID, ticketPurpose, ticketTTL)
}

// IssueSession mints a regular session JWT for an already-authenticated
// user. The token is signed with the same key and shares the session
// expiry configured at construction time.
func (a *JWTAuthenticator) IssueSession(ctx context.Context, userID int64) (string, error) {
	return a.issueFor(ctx, userID, "session", time.Duration(a.expireHours)*time.Hour)
}

// VerifyPending2FATicket validates a 2FA challenge ticket and returns the
// user ID. Like VerifyToken, it rejects any token that is not a ticket
// (purpose mismatch) to make ticket → session confusion impossible.
func (a *JWTAuthenticator) VerifyPending2FATicket(ctx context.Context, tokenStr string) (int64, error) {
	claims, err := a.parseClaims(tokenStr)
	if err != nil {
		return 0, err
	}
	if purpose, _ := claims["purpose"].(string); purpose != ticketPurpose {
		return 0, fmt.Errorf("verify 2fa ticket: unexpected token purpose %q", purpose)
	}
	return a.userIDFromClaims(claims)
}

// VerifyTokenCredential reports whether tokenStr was issued for the password
// user has now. It expects a token whose signature, purpose and expiry have
// already been checked, and user to be its current principal.
//
// Tokens issued before this claim existed cannot name a password. They stay
// valid until the account is next changed.
func (a *JWTAuthenticator) VerifyTokenCredential(tokenStr string, user *domain.User) error {
	claims, err := a.parseClaims(tokenStr)
	if err != nil {
		return err
	}
	if user == nil {
		return fmt.Errorf("verify token: missing principal")
	}
	if value, present := claims[credentialClaim]; present {
		got, _ := value.(string)
		if !hmac.Equal([]byte(got), []byte(a.credentialFingerprint(user))) {
			return fmt.Errorf("verify token: credentials changed after the token was issued")
		}
		return nil
	}
	issuedAt, err := claims.GetIssuedAt()
	if err != nil || issuedAt == nil {
		return fmt.Errorf("verify token: iat claim missing or invalid")
	}
	if issuedAt.Unix() < user.UpdatedAt.Unix() {
		return fmt.Errorf("verify token: account changed after the token was issued")
	}
	return nil
}

// credentialFingerprint is a keyed digest, so a token reveals nothing about the
// stored hash.
func (a *JWTAuthenticator) credentialFingerprint(user *domain.User) string {
	mac := hmac.New(sha256.New, a.signingKey)
	mac.Write([]byte(credentialClaimDomain))
	mac.Write([]byte(user.PasswordHash))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil)[:16])
}

// issueFor signs a token tied to the user's current password. An authenticator
// without a user repository can only sign, so its tokens omit the claim.
func (a *JWTAuthenticator) issueFor(ctx context.Context, userID int64, purpose string, ttl time.Duration) (string, error) {
	if a.userRepo == nil {
		return a.signToken(userID, purpose, ttl, "")
	}
	user, err := a.userRepo.GetByID(ctx, userID)
	if err != nil {
		return "", fmt.Errorf("issue token: %w", err)
	}
	return a.signToken(userID, purpose, ttl, a.credentialFingerprint(user))
}

// signToken mints an HS256 JWT containing the user ID, the token purpose, the
// credential fingerprint when there is one, and the issued-at / expires-at
// claims required by RFC 7519 §4.1.
func (a *JWTAuthenticator) signToken(userID int64, purpose string, ttl time.Duration, credential string) (string, error) {
	now := time.Now()
	claims := jwt.MapClaims{
		"sub":     userID,
		"purpose": purpose,
		"iat":     now.Unix(),
		"exp":     now.Add(ttl).Unix(),
	}
	if credential != "" {
		claims[credentialClaim] = credential
	}
	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	signed, err := token.SignedString(a.signingKey)
	if err != nil {
		return "", fmt.Errorf("sign token: %w", err)
	}
	return signed, nil
}

// parseClaims verifies the signature, algorithm, and expiry of a token
// and returns its claims. All errors funnel through a single fmt.Errorf
// wrapper so callers can use errors.Is / errors.As for higher-level
// mapping (e.g. "401 Unauthorized") without leaking JWT internals.
func (a *JWTAuthenticator) parseClaims(tokenStr string) (jwt.MapClaims, error) {
	token, err := jwt.Parse(tokenStr, func(t *jwt.Token) (any, error) {
		if _, ok := t.Method.(*jwt.SigningMethodHMAC); !ok {
			return nil, fmt.Errorf("unexpected signing method: %v", t.Header["alg"])
		}
		return a.signingKey, nil
	})
	if err != nil {
		return nil, fmt.Errorf("verify token: %w", err)
	}
	claims, ok := token.Claims.(jwt.MapClaims)
	if !ok || !token.Valid {
		return nil, fmt.Errorf("verify token: invalid claims")
	}
	return claims, nil
}

// userIDFromClaims extracts and validates the "sub" claim as an int64.
func (a *JWTAuthenticator) userIDFromClaims(claims jwt.MapClaims) (int64, error) {
	sub, ok := claims["sub"].(float64)
	if !ok {
		return 0, fmt.Errorf("verify token: sub claim missing or invalid")
	}
	return int64(sub), nil
}

// HashPassword hashes a plaintext password using bcrypt.
func (a *JWTAuthenticator) HashPassword(password string) (string, error) {
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return "", fmt.Errorf("hash password: %w", err)
	}
	return string(hash), nil
}

// VerifyPassword compares a plaintext password against a bcrypt hash.
func (a *JWTAuthenticator) VerifyPassword(hashed, password string) error {
	return bcrypt.CompareHashAndPassword([]byte(hashed), []byte(password))
}

// Ensure JWTAuthenticator implements Authenticator.
var (
	_ ports.Authenticator           = (*JWTAuthenticator)(nil)
	_ ports.TokenCredentialVerifier = (*JWTAuthenticator)(nil)
)
