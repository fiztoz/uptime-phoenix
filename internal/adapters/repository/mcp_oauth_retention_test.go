package repository_test

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"testing"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

func retentionMigration(t *testing.T, f totpReplayFixture, direction string) {
	t.Helper()
	name := "105_mcp_oauth_retention"
	if f.engine == "mariadb" {
		name = "104_mcp_oauth_retention"
	}
	if err := runEngineMigration(t, f.db, f.engine, name, direction); err != nil {
		t.Fatal(err)
	}
}

func TestMCPOAuthRetentionContract(t *testing.T) {
	for _, engine := range []string{"sqlite", "mariadb"} {
		t.Run(engine, func(t *testing.T) { verifyMCPOAuthRetention(t, engine) })
	}
}

func verifyMCPOAuthRetention(t *testing.T, engine string) {
	ctx := t.Context()
	f := newTOTPReplayFixture(t, engine)
	user := &domain.User{Username: "oauth-retention", Active: true, Timezone: "UTC"}
	if err := f.users(f.db).Create(ctx, user); err != nil {
		t.Fatal(err)
	}
	policy, binding, exchange := oauthContractPolicy(t)
	store := repository.NewMCPOAuthStore(f.open(t))
	a := services.NewMCPOAuthCodes(policy, store)
	b := services.NewMCPOAuthCodes(policy, repository.NewMCPOAuthStore(f.open(t)))
	req := services.MCPOAuthRefreshRequest{ClientID: binding.ClientID, Resource: binding.Resource}
	digest := func(raw string) string { sum := sha256.Sum256([]byte(raw)); return hex.EncodeToString(sum[:]) }
	must := func(t *testing.T, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	pending := func(t *testing.T) string {
		t.Helper()
		code, err := a.IssueAfterConsent(ctx, user.ID, binding)
		must(t, err)
		return code
	}
	issue := func(t *testing.T) services.MCPOAuthTokens {
		t.Helper()
		pair, err := b.Exchange(ctx, pending(t), exchange)
		must(t, err)
		return pair
	}
	rotate := func(t *testing.T, svc *services.MCPOAuthCodes, pair services.MCPOAuthTokens) services.MCPOAuthTokens {
		t.Helper()
		next, err := svc.Refresh(ctx, pair.Refresh, req)
		must(t, err)
		return next
	}
	scalar := func(t *testing.T, query string, args ...any) int64 {
		t.Helper()
		var n int64
		must(t, f.db.NewRaw(query, args...).Scan(ctx, &n))
		return n
	}
	t.Run("RotationBudget", func(t *testing.T) {
		first := issue(t)
		second := rotate(t, a, first)
		third := rotate(t, b, second)
		current := rotate(t, a, third)
		restarted := services.NewMCPOAuthCodes(policy, repository.NewMCPOAuthStore(f.open(t)))
		for _, svc := range []*services.MCPOAuthCodes{b, restarted} {
			got, err := svc.Refresh(ctx, current.Refresh, req)
			var limited *domain.MCPOAuthRefreshLimit
			if !errors.As(err, &limited) || limited.RetryAfterSeconds <= 0 || limited.RetryAfterSeconds > 300 || got != (services.MCPOAuthTokens{}) {
				t.Fatal("missing bounded denial:", err)
			}
		}
		rotate(t, b, issue(t)) // same owner and client, different grant
		if scalar(t, `SELECT COUNT(*) FROM mcp_oauth_refresh_tokens r JOIN mcp_oauth_grants g ON r.grant_id=g.id WHERE g.refresh_digest=? AND g.revoked_at IS NULL`, digest(current.Refresh)) != 4 {
			t.Fatal("throttling changed history or current credential")
		}
		// Make one slot available without sleeping or changing the database clock.
		_, err := f.db.ExecContext(ctx, `UPDATE mcp_oauth_grants SET refresh_scheduled_until=refresh_scheduled_until-300 WHERE refresh_digest=?`, digest(current.Refresh))
		must(t, err)
		next := rotate(t, restarted, current)
		if _, err := a.Refresh(ctx, first.Refresh, req); !errors.Is(err, services.ErrMCPOAuthGrant) {
			t.Fatal("throttle masked replay")
		}
		if scalar(t, "SELECT COUNT(*) FROM mcp_oauth_grants WHERE refresh_digest=? AND revoked_at IS NOT NULL", digest(next.Refresh)) != 1 {
			t.Fatal("spent-token replay did not revoke a throttled grant")
		}
	})
	t.Run("BudgetRollback", func(t *testing.T) {
		first := issue(t)
		current := rotate(t, a, first)
		const query = "SELECT refresh_scheduled_until FROM mcp_oauth_grants WHERE refresh_digest=?"
		before := scalar(t, query, digest(current.Refresh))
		collision := domain.MCPOAuthTokenDigests{Access: digest(first.Access), Refresh: digest(first.Refresh)}
		err := store.Rotate(ctx, digest(current.Refresh), collision, func(got domain.MCPOAuthBinding) error {
			if got != binding {
				return services.ErrMCPOAuthGrant
			}
			return nil
		})
		if err == nil || errors.Is(err, services.ErrMCPOAuthGrant) || scalar(t, query, digest(current.Refresh)) != before {
			t.Fatal("failed history insert spent a slot")
		}
		rotate(t, a, rotate(t, b, current))
	})
	t.Run("PruneLifecycle", func(t *testing.T) {
		stale, live := pending(t), pending(t)
		first, expired := issue(t), issue(t)
		current := rotate(t, a, first)
		_, err := f.db.ExecContext(ctx, "UPDATE mcp_oauth_grants SET code_expires_at=0 WHERE code_digest=? OR issued_at IS NOT NULL", digest(stale))
		must(t, err)
		_, err = f.db.ExecContext(ctx, "UPDATE mcp_oauth_grants SET access_expires_at=0 WHERE refresh_digest=?", digest(current.Refresh))
		must(t, err)
		_, err = f.db.ExecContext(ctx, "UPDATE mcp_oauth_grants SET expires_at=0 WHERE refresh_digest=?", digest(expired.Refresh))
		must(t, err)
		must(t, store.PruneExpired(ctx))
		if scalar(t, "SELECT COUNT(*) FROM mcp_oauth_grants WHERE code_digest=? OR refresh_digest=?", digest(stale), digest(expired.Refresh)) != 0 || scalar(t, "SELECT COUNT(*) FROM mcp_oauth_refresh_tokens WHERE digest=?", digest(expired.Refresh)) != 0 {
			t.Fatal("expired parent or history survived")
		}
		_, err = b.Exchange(ctx, live, exchange)
		must(t, err)
		next := rotate(t, b, current)
		if _, err := a.Refresh(ctx, first.Refresh, req); !errors.Is(err, services.ErrMCPOAuthGrant) {
			t.Fatal("expected replay denial")
		}
		if scalar(t, "SELECT COUNT(*) FROM mcp_oauth_grants WHERE refresh_digest=? AND revoked_at IS NOT NULL", digest(next.Refresh)) != 1 {
			t.Fatal("collection lost replay history on a live grant")
		}
	})
	t.Run("PruneBounds", func(t *testing.T) {
		for range 129 {
			pending(t)
		}
		for range 5 {
			issue(t)
		}
		_, err := f.db.ExecContext(ctx, "UPDATE mcp_oauth_grants SET code_expires_at=0 WHERE issued_at IS NULL")
		must(t, err)
		_, err = f.db.ExecContext(ctx, "UPDATE mcp_oauth_grants SET expires_at=0 WHERE issued_at IS NOT NULL")
		must(t, err)
		const issued = "SELECT COUNT(*) FROM mcp_oauth_grants WHERE issued_at IS NOT NULL"
		before := scalar(t, issued)
		must(t, store.PruneExpired(ctx))
		if scalar(t, "SELECT COUNT(*) FROM mcp_oauth_grants WHERE issued_at IS NULL") != 1 || scalar(t, issued) != before-4 {
			t.Fatal("prune did not respect both independent batch bounds")
		}
		for remaining := before - 4; remaining > 0; remaining -= 4 {
			must(t, store.PruneExpired(ctx))
		}
		if scalar(t, "SELECT COUNT(*) FROM mcp_oauth_grants") != 0 || scalar(t, "SELECT COUNT(*) FROM mcp_oauth_refresh_tokens") != 0 {
			t.Fatal("expired grants did not drain")
		}
	})
}
