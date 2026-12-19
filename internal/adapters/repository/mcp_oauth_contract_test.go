package repository_test

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strings"
	"testing"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

func TestMCPOAuthCodeGrantContract(t *testing.T) {
	for _, engine := range []string{"sqlite", "mariadb"} {
		t.Run(engine, func(t *testing.T) { verifyMCPOAuthCodes(t, engine) })
	}
}

func oauthContractPolicy(t *testing.T) (*services.MCPOAuthPolicy, services.MCPOAuthBinding, services.MCPOAuthExchange) {
	t.Helper()
	client := services.MCPOAuthClient{ID: "desktop", Name: "Desktop", RedirectURI: "http://127.0.0.1:8001/callback"}
	policy, err := services.NewMCPOAuthPolicy("https://phoenix.example", []services.MCPOAuthClient{client})
	if err != nil {
		t.Fatal(err)
	}
	req := services.MCPOAuthExchange{ClientID: client.ID, RedirectURI: client.RedirectURI,
		Resource: "https://phoenix.example/api/mcp", Verifier: strings.Repeat("a", 43)}
	sum := sha256.Sum256([]byte(req.Verifier))
	binding := services.MCPOAuthBinding{ClientID: client.ID, RedirectURI: client.RedirectURI,
		Resource: req.Resource, Scope: "mcp:read", CodeChallenge: base64.RawURLEncoding.EncodeToString(sum[:])}
	return policy, binding, req
}

func verifyMCPOAuthCodes(t *testing.T, engine string) {
	ctx := t.Context()
	f := newTOTPReplayFixture(t, engine)
	user := &domain.User{Username: "oauth-member", Active: true, Timezone: "UTC"}
	if err := f.users(f.db).Create(ctx, user); err != nil {
		t.Fatal(err)
	}
	policy, binding, req := oauthContractPolicy(t)
	store := repository.NewMCPOAuthStore(f.open(t))
	a := services.NewMCPOAuthCodes(policy, store)
	b := services.NewMCPOAuthCodes(policy, repository.NewMCPOAuthStore(f.open(t)))
	digest := func(raw string) string {
		d := sha256.Sum256([]byte(raw))
		return hex.EncodeToString(d[:])
	}
	issue := func(t *testing.T) string {
		t.Helper()
		code, err := a.IssueAfterConsent(ctx, user.ID, binding)
		if err != nil || code == "" {
			t.Fatal("issue code:", err)
		}
		return code
	}
	reject := func(t *testing.T, code string, exchange services.MCPOAuthExchange) {
		t.Helper()
		got, err := b.Exchange(ctx, code, exchange)
		if !errors.Is(err, services.ErrMCPOAuthGrant) || got != (services.MCPOAuthTokens{}) {
			t.Fatal("expected invalid grant and no tokens:", err)
		}
	}
	checkIssued := func(t *testing.T, code string, tokens services.MCPOAuthTokens, revoked bool) {
		t.Helper()
		var count int
		err := f.db.NewRaw(`SELECT COUNT(*) FROM mcp_oauth_grants WHERE code_digest=? AND user_id=?
			AND client_id=? AND scope='mcp:read' AND resource=? AND redirect_uri=? AND code_challenge=?
			AND access_digest=? AND refresh_digest=? AND access_expires_at-issued_at=600
			AND expires_at-issued_at=2592000 AND (revoked_at IS NOT NULL)=?`,
			digest(code), user.ID, binding.ClientID, binding.Resource, binding.RedirectURI, binding.CodeChallenge,
			digest(tokens.Access), digest(tokens.Refresh), revoked).Scan(ctx, &count)
		if err != nil || count != 1 || tokens.Access == "" || tokens.Refresh == "" || tokens.Access == tokens.Refresh {
			t.Fatal("unexpected persisted grant or digests:", err)
		}
	}
	t.Run("BindingAndReplay", func(t *testing.T) {
		code := issue(t)
		wrong := req
		wrong.Verifier = strings.Repeat("b", 43)
		reject(t, code, wrong)
		other := req
		other.Resource += "/"
		reject(t, code, other)
		got, err := b.Exchange(ctx, code, req)
		if err != nil {
			t.Fatal(err)
		}
		reject(t, code, wrong)
		reject(t, got.Access, req)
		reject(t, got.Refresh, req)
		checkIssued(t, code, got, false)
		reject(t, code, req)
		checkIssued(t, code, got, true)
	})
	t.Run("ConcurrentRedemption", func(t *testing.T) {
		code := issue(t)
		type result struct {
			tokens services.MCPOAuthTokens
			err    error
		}
		start := make(chan struct{})
		done := make(chan result, 2)
		for _, svc := range []*services.MCPOAuthCodes{a, b} {
			go func() {
				<-start
				got, err := svc.Exchange(ctx, code, req)
				done <- result{got, err}
			}()
		}
		close(start)
		winner, loser := <-done, <-done
		if winner.err != nil {
			winner, loser = loser, winner
		}
		if winner.err != nil || !errors.Is(loser.err, services.ErrMCPOAuthGrant) || loser.tokens != (services.MCPOAuthTokens{}) {
			t.Fatal("expected one winner and one proven replay:", winner.err, loser.err)
		}
		checkIssued(t, code, winner.tokens, true)
	})
	t.Run("FailedActivation", func(t *testing.T) {
		first := issue(t)
		pair, err := b.Exchange(ctx, first, req)
		if err != nil {
			t.Fatal(err)
		}
		code := issue(t)
		// Force the activation UPDATE to violate the unique access digest constraint.
		err = store.Redeem(ctx, digest(code), domain.MCPOAuthTokenDigests{Access: digest(pair.Access), Refresh: digest(code)}, func(stored domain.MCPOAuthBinding) error {
			return policy.VerifyCodeBinding(stored, req)
		})
		if err == nil {
			t.Fatal("accepted a duplicate token digest")
		}
		got, err := b.Exchange(ctx, code, req)
		if err != nil {
			t.Fatal("failed activation burned code:", err)
		}
		checkIssued(t, first, pair, false)
		checkIssued(t, code, got, false)
	})
	verifyMCPOAuthAccess(t, f, policy, user.ID, binding, req)
	verifyMCPOAuthRotations(t, f, policy, user.ID, binding, req)
	t.Run("ExpiryAndOwner", func(t *testing.T) {
		code := issue(t)
		if _, err := f.db.ExecContext(ctx, "UPDATE mcp_oauth_grants SET code_expires_at=0 WHERE code_digest=?", digest(code)); err != nil {
			t.Fatal(err)
		}
		reject(t, code, req)
		code = issue(t)
		if _, err := f.db.ExecContext(ctx, "UPDATE users SET active=0 WHERE id=?", user.ID); err != nil {
			t.Fatal(err)
		}
		reject(t, code, req)
		if value, err := a.IssueAfterConsent(ctx, user.ID, binding); !errors.Is(err, services.ErrMCPOAuthRequest) || value != "" {
			t.Fatal("inactive user issued a code")
		}
		if _, err := f.db.ExecContext(ctx, "DELETE FROM users WHERE id=?", user.ID); err != nil {
			t.Fatal(err)
		}
		reject(t, code, req)
		var count int
		if err := f.db.NewRaw("SELECT COUNT(*) FROM mcp_oauth_grants WHERE user_id=?", user.ID).Scan(ctx, &count); err != nil || count != 0 {
			t.Fatal("owner deletion left grants:", err)
		}
		if err := f.db.NewRaw("SELECT COUNT(*) FROM mcp_oauth_refresh_tokens").Scan(ctx, &count); err != nil || count != 0 {
			t.Fatal("owner deletion left refresh history:", err)
		}
	})
	t.Run("MigrationDownUp", func(t *testing.T) {
		name := "103_mcp_oauth_grants"
		if engine == "mariadb" {
			name = "102_mcp_oauth_grants"
		}
		activityMigration(t, f, "down")
		refreshMigration(t, f, "down")
		retentionMigration(t, f, "down")
		if err := runEngineMigration(t, f.db, engine, name, "down"); err != nil {
			t.Fatal(err)
		}
		var count int
		if err := f.db.NewRaw("SELECT COUNT(*) FROM mcp_oauth_grants").Scan(ctx, &count); err == nil {
			t.Fatal("down migration retained table")
		}
		if err := runEngineMigration(t, f.db, engine, name, "up"); err != nil {
			t.Fatal(err)
		}
		refreshMigration(t, f, "up")
		retentionMigration(t, f, "up")
		activityMigration(t, f, "up")
		if err := f.db.NewRaw("SELECT COUNT(*) FROM mcp_oauth_grants").Scan(ctx, &count); err != nil || count != 0 {
			t.Fatal("up migration:", err)
		}
	})
}
