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

func refreshMigration(t *testing.T, f totpReplayFixture, direction string) {
	t.Helper()
	name := "104_mcp_oauth_refresh"
	if f.engine == "mariadb" {
		name = "103_mcp_oauth_refresh"
	}
	if err := runEngineMigration(t, f.db, f.engine, name, direction); err != nil {
		t.Fatal(err)
	}
}

func verifyMCPOAuthRotations(t *testing.T, f totpReplayFixture, policy *services.MCPOAuthPolicy, uid int64, binding services.MCPOAuthBinding, exchange services.MCPOAuthExchange) {
	ctx := t.Context()
	store := repository.NewMCPOAuthStore(f.open(t))
	a := services.NewMCPOAuthCodes(policy, store)
	b := services.NewMCPOAuthCodes(policy, repository.NewMCPOAuthStore(f.open(t)))
	req := services.MCPOAuthRefreshRequest{ClientID: binding.ClientID, Resource: binding.Resource}
	digest := func(raw string) string {
		d := sha256.Sum256([]byte(raw))
		return hex.EncodeToString(d[:])
	}
	issue := func(t *testing.T) services.MCPOAuthTokens {
		t.Helper()
		code, err := a.IssueAfterConsent(ctx, uid, binding)
		if err != nil {
			t.Fatal(err)
		}
		pair, err := a.Exchange(ctx, code, exchange)
		if err != nil {
			t.Fatal(err)
		}
		return pair
	}
	rotate := func(t *testing.T, old services.MCPOAuthTokens) services.MCPOAuthTokens {
		t.Helper()
		pair, err := b.Refresh(ctx, old.Refresh, req)
		if err != nil || pair.Refresh == old.Refresh || pair.Access == old.Access {
			t.Fatal("failed to replace both tokens:", err)
		}
		return pair
	}
	deny := func(t *testing.T, pair services.MCPOAuthTokens, request services.MCPOAuthRefreshRequest) {
		t.Helper()
		got, err := a.Refresh(ctx, pair.Refresh, request)
		if !errors.Is(err, services.ErrMCPOAuthGrant) || got != (services.MCPOAuthTokens{}) {
			t.Fatal("expected refresh denial with no credentials:", err)
		}
	}
	check := func(t *testing.T, pair services.MCPOAuthTokens, generations int, revoked bool) {
		t.Helper()
		var count int
		err := f.db.NewRaw(`SELECT COUNT(*) FROM mcp_oauth_grants g JOIN mcp_oauth_refresh_tokens r ON g.id=r.grant_id
			WHERE g.user_id=? AND g.access_digest=? AND g.refresh_digest=? AND (g.revoked_at IS NOT NULL)=?
			AND g.scope='mcp:read' AND g.expires_at-g.issued_at=2592000 AND g.access_expires_at<=g.expires_at`,
			uid, digest(pair.Access), digest(pair.Refresh), revoked).Scan(ctx, &count)
		if err != nil || count != generations {
			t.Fatalf("refresh history count %d, want %d: %v", count, generations, err)
		}
	}
	t.Run("RefreshReplay", func(t *testing.T) {
		first, unrelated := issue(t), issue(t)
		second := rotate(t, first)
		third := rotate(t, second)
		wrong := req
		wrong.Resource += "/other"
		deny(t, first, wrong)
		check(t, third, 3, false)
		deny(t, first, req)
		check(t, third, 3, true)
		deny(t, third, req)
		check(t, rotate(t, unrelated), 2, false)
	})
	t.Run("ConcurrentRefresh", func(t *testing.T) {
		pair := issue(t)
		type result struct {
			pair services.MCPOAuthTokens
			err  error
		}
		start := make(chan struct{})
		done := make(chan result, 2)
		for _, svc := range []*services.MCPOAuthCodes{a, b} {
			go func() {
				<-start
				got, err := svc.Refresh(ctx, pair.Refresh, req)
				done <- result{got, err}
			}()
		}
		close(start)
		winner, loser := <-done, <-done
		if winner.err != nil {
			winner, loser = loser, winner
		}
		if winner.err != nil || !errors.Is(loser.err, services.ErrMCPOAuthGrant) || loser.pair != (services.MCPOAuthTokens{}) {
			t.Fatal("expected one rotation and one replay:", winner.err, loser.err)
		}
		check(t, winner.pair, 2, true)
		deny(t, winner.pair, req)
	})
	t.Run("RefreshRollback", func(t *testing.T) {
		first := issue(t)
		current := rotate(t, first)
		// The old digest is absent from the grants unique index, but still
		// in history. Fail the INSERT after the conditional UPDATE.
		collision := domain.MCPOAuthTokenDigests{Access: digest(first.Access), Refresh: digest(first.Refresh)}
		err := store.Rotate(ctx, digest(current.Refresh), collision, func(got domain.MCPOAuthBinding) error {
			if got != binding {
				return services.ErrMCPOAuthGrant
			}
			return nil
		})
		if err == nil || errors.Is(err, services.ErrMCPOAuthGrant) {
			t.Fatal("expected a digest collision")
		}
		check(t, current, 2, false)
		check(t, rotate(t, current), 3, false)
	})
	t.Run("RefreshDeadlines", func(t *testing.T) {
		pair := issue(t)
		if _, err := f.db.ExecContext(ctx, `UPDATE mcp_oauth_grants SET access_expires_at=0, expires_at=issued_at+120 WHERE refresh_digest=?`, digest(pair.Refresh)); err != nil {
			t.Fatal(err)
		}
		next := rotate(t, pair)
		var capped bool
		err := f.db.NewRaw(`SELECT expires_at=issued_at+120 AND access_expires_at=expires_at FROM mcp_oauth_grants WHERE refresh_digest=?`, digest(next.Refresh)).Scan(ctx, &capped)
		if err != nil || !capped {
			t.Fatal("rotation extended the absolute deadline:", err)
		}
		if _, err := f.db.ExecContext(ctx, "UPDATE mcp_oauth_grants SET expires_at=0 WHERE refresh_digest=?", digest(next.Refresh)); err != nil {
			t.Fatal(err)
		}
		deny(t, next, req)
		other := issue(t)
		if _, err := f.db.ExecContext(ctx, "UPDATE users SET active=0 WHERE id=?", uid); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if _, err := f.db.ExecContext(ctx, "UPDATE users SET active=1 WHERE id=?", uid); err != nil {
				t.Error(err)
			}
		})
		deny(t, other, req)
		check(t, other, 1, false)
	})
	t.Run("RefreshMigration", func(t *testing.T) {
		untouched := issue(t)
		rotated := rotate(t, issue(t))
		refreshMigration(t, f, "down")
		refreshMigration(t, f, "up")
		check(t, rotated, 1, true)
		deny(t, rotated, req)
		check(t, rotate(t, untouched), 2, false)
	})
}
