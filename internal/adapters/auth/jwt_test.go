package auth

import (
	"context"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

func TestNormalizeSessionExpireHours(t *testing.T) {
	t.Parallel()
	cases := []struct {
		in, want int
	}{
		{24, 24},
		{168, 168},
		{0, defaultSessionExpireHours},
		{-1, defaultSessionExpireHours},
		{-1920, defaultSessionExpireHours},
		{maxSessionExpireHours, maxSessionExpireHours},
		{maxSessionExpireHours + 1, maxSessionExpireHours},
	}
	for _, tc := range cases {
		if got := normalizeSessionExpireHours(tc.in); got != tc.want {
			t.Errorf("normalizeSessionExpireHours(%d) = %d; want %d", tc.in, got, tc.want)
		}
	}
}

func TestIssueSession_ZeroExpireHoursMints24hToken(t *testing.T) {
	t.Parallel()
	a := NewJWTAuthenticator("test-signing-key", 0, nil)
	tok, err := a.IssueSession(context.Background(), 1)
	if err != nil {
		t.Fatalf("IssueSession: %v", err)
	}
	assertSessionTTL(t, tok, "test-signing-key", 24*time.Hour)
}

func TestIssueSession_NegativeExpireHoursMints24hToken(t *testing.T) {
	t.Parallel()
	// The v2 "pending forever" token was issued with exp ~80 days before iat.
	// A negative JWT_EXPIRE_HOURS is the only way signToken produces that.
	a := NewJWTAuthenticator("test-signing-key", -1920, nil)
	tok, err := a.IssueSession(context.Background(), 1)
	if err != nil {
		t.Fatalf("IssueSession: %v", err)
	}
	assertSessionTTL(t, tok, "test-signing-key", 24*time.Hour)
}

func TestIssueSession_ConfiguredTTL(t *testing.T) {
	t.Parallel()
	a := NewJWTAuthenticator("test-signing-key", 168, nil)
	tok, err := a.IssueSession(context.Background(), 7)
	if err != nil {
		t.Fatalf("IssueSession: %v", err)
	}
	assertSessionTTL(t, tok, "test-signing-key", 168*time.Hour)
}

func TestVerifyToken_RejectsExpiredSession(t *testing.T) {
	t.Parallel()
	a := NewJWTAuthenticator("test-signing-key", 24, nil)
	now := time.Now().Add(-2 * time.Hour)
	raw := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"sub":     int64(1),
		"purpose": "session",
		"iat":     now.Unix(),
		"exp":     now.Add(time.Hour).Unix(),
	})
	tok, err := raw.SignedString([]byte("test-signing-key"))
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	if _, err := a.VerifyToken(context.Background(), tok); err == nil {
		t.Fatal("VerifyToken accepted an expired session; want error")
	}
}

func TestVerifyToken_RejectsSessionWithoutExpiry(t *testing.T) {
	t.Parallel()
	a := NewJWTAuthenticator("test-signing-key", 24, nil)
	raw := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"sub":     int64(1),
		"purpose": "session",
		"iat":     time.Now().Unix(),
	})
	tok, err := raw.SignedString([]byte("test-signing-key"))
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	if _, err := a.VerifyToken(context.Background(), tok); err == nil {
		t.Fatal("VerifyToken accepted a session without an expiry; want error")
	}
}

func TestVerifyToken_AcceptsFreshSession(t *testing.T) {
	t.Parallel()
	a := NewJWTAuthenticator("test-signing-key", 24, nil)
	tok, err := a.IssueSession(context.Background(), 1)
	if err != nil {
		t.Fatalf("IssueSession: %v", err)
	}
	uid, err := a.VerifyToken(context.Background(), tok)
	if err != nil {
		t.Fatalf("VerifyToken: %v", err)
	}
	if uid != 1 {
		t.Errorf("user id = %d; want 1", uid)
	}
}

func TestVerifySessionToken_ReturnsSignedExpiry(t *testing.T) {
	t.Parallel()
	a := NewJWTAuthenticator("test-signing-key", 24, nil)
	tok, err := a.IssueSession(context.Background(), 7)
	if err != nil {
		t.Fatalf("IssueSession: %v", err)
	}
	uid, expiresAt, err := a.VerifySessionToken(context.Background(), tok)
	if err != nil {
		t.Fatalf("VerifySessionToken: %v", err)
	}
	if uid != 7 {
		t.Errorf("user id = %d; want 7", uid)
	}
	if !expiresAt.After(time.Now()) || expiresAt.After(time.Now().Add(24*time.Hour+time.Second)) {
		t.Errorf("session expiry = %s; want the signed 24h deadline", expiresAt)
	}
}

func assertSessionTTL(t *testing.T, token, key string, want time.Duration) {
	t.Helper()
	parsed, err := jwt.Parse(token, func(tok *jwt.Token) (any, error) {
		return []byte(key), nil
	})
	if err != nil {
		t.Fatalf("parse token: %v", err)
	}
	claims, ok := parsed.Claims.(jwt.MapClaims)
	if !ok {
		t.Fatal("token claims are not MapClaims")
	}
	exp, err := claims.GetExpirationTime()
	if err != nil {
		t.Fatalf("exp: %v", err)
	}
	iat, err := claims.GetIssuedAt()
	if err != nil {
		t.Fatalf("iat: %v", err)
	}
	got := exp.Sub(iat.Time)
	slack := 2 * time.Second
	if got < want-slack || got > want+slack {
		t.Errorf("session TTL = %s; want %s ± %s", got, want, slack)
	}
	if !exp.After(time.Now()) {
		t.Errorf("token exp %s is not in the future; minted already-expired", exp.Time)
	}
}

// TestVerifyToken_RejectsTokenSignedWithPublishedDefault proves a session
// minted with the old published placeholder key cannot authenticate against
// a server running with its own secret (issue #87).
func TestVerifyToken_RejectsTokenSignedWithPublishedDefault(t *testing.T) {
	t.Parallel()
	for _, published := range []string{"change-me-in-production", "change_me_jwt"} {
		forger := NewJWTAuthenticator(published, 24, nil)
		forged, err := forger.IssueSession(context.Background(), 1)
		if err != nil {
			t.Fatalf("IssueSession: %v", err)
		}
		server := NewJWTAuthenticator("server-own-random-signing-key-0123456789abcdef", 24, nil)
		if uid, err := server.VerifyToken(context.Background(), forged); err == nil {
			t.Fatalf("token signed with %q accepted as user %d", published, uid)
		}
	}
}

type credentialUserRepo struct {
	ports.UserRepository
	user domain.User
}

func (r *credentialUserRepo) GetByID(context.Context, int64) (*domain.User, error) {
	user := r.user
	return &user, nil
}

func TestTokensFollowTheUsersPassword(t *testing.T) {
	t.Parallel()
	repo := &credentialUserRepo{user: domain.User{ID: 1, PasswordHash: "first hash", UpdatedAt: time.Now().UTC()}}
	a := NewJWTAuthenticator("test-signing-key", 24, repo)
	session, err := a.IssueSession(t.Context(), 1)
	if err != nil {
		t.Fatal(err)
	}
	ticket, err := a.IssuePending2FATicket(t.Context(), 1)
	if err != nil {
		t.Fatal(err)
	}
	for name, token := range map[string]string{"session": session, "ticket": ticket} {
		// Unrelated account changes keep the token.
		if err := a.VerifyTokenCredential(token, &domain.User{ID: 1, PasswordHash: "first hash", UpdatedAt: time.Now().Add(time.Hour)}); err != nil {
			t.Errorf("%s under the same password: %v", name, err)
		}
		if err := a.VerifyTokenCredential(token, &domain.User{ID: 1, PasswordHash: "second hash"}); err == nil {
			t.Errorf("%s accepted after the password changed", name)
		}
		if err := a.VerifyTokenCredential(token, nil); err == nil {
			t.Errorf("%s accepted without a principal", name)
		}
		claims, err := a.parseClaims(token)
		if err != nil {
			t.Fatal(err)
		}
		if value, _ := claims[credentialClaim].(string); value == "" || value == "first hash" {
			t.Errorf("%s credential claim = %q", name, value)
		}
	}
	other := NewJWTAuthenticator("another-signing-key", 24, repo)
	if a.credentialFingerprint(&repo.user) == other.credentialFingerprint(&repo.user) {
		t.Error("the fingerprint does not depend on the signing key")
	}
}

// Sessions opened before tokens named a password end with the next account
// change instead of outliving it.
func TestTokensWithoutCredentialEndWhenTheAccountChanges(t *testing.T) {
	t.Parallel()
	a := NewJWTAuthenticator("test-signing-key", 24, nil)
	token, err := a.IssueSession(t.Context(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.VerifyTokenCredential(token, &domain.User{ID: 1, UpdatedAt: time.Now().Add(-time.Minute)}); err != nil {
		t.Errorf("token issued after the last account change: %v", err)
	}
	if err := a.VerifyTokenCredential(token, &domain.User{ID: 1, UpdatedAt: time.Now().Add(time.Minute)}); err == nil {
		t.Error("token accepted although the account changed later")
	}
}
