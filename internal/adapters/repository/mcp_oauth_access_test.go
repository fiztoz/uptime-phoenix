package repository_test

import (
	"context"
	"errors"
	"testing"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

func verifyMCPOAuthAccess(t *testing.T, f totpReplayFixture, policy *services.MCPOAuthPolicy, uid int64, binding services.MCPOAuthBinding, exchange services.MCPOAuthExchange) {
	ctx := t.Context()
	// Independent pools model the issuer, MCP reader, and browser session.
	codes := services.NewMCPOAuthCodes(policy, repository.NewMCPOAuthStore(f.open(t)))
	reader := services.NewMCPOAuthAccess(policy, repository.NewMCPOAuthStore(f.open(t)))
	owner := services.NewMCPOAuthAccess(policy, repository.NewMCPOAuthStore(f.open(t)))
	request := services.MCPOAuthRefreshRequest{ClientID: binding.ClientID, Resource: binding.Resource}
	issue := func(t *testing.T) services.MCPOAuthTokens {
		t.Helper()
		code, err := codes.IssueAfterConsent(ctx, uid, binding)
		if err != nil {
			t.Fatal(err)
		}
		pair, err := codes.Exchange(ctx, code, exchange)
		if err != nil {
			t.Fatal(err)
		}
		return pair
	}
	read := func(t *testing.T, pair services.MCPOAuthTokens) (int64, func(context.Context) error) {
		t.Helper()
		p, check, err := reader.Authenticate(ctx, pair.Access)
		if err != nil || p.UserID != uid || p.ClientID != binding.ClientID || p.GrantID <= 0 || p.Scope != "mcp:read" || check == nil || check(ctx) != nil {
			t.Fatal("invalid principal:", err)
		}
		return p.GrantID, check
	}
	deny := func(t *testing.T, pair services.MCPOAuthTokens, check func(context.Context) error) {
		t.Helper()
		p, again, err := reader.Authenticate(ctx, pair.Access)
		if !errors.Is(err, services.ErrMCPOAuthGrant) || p != (services.MCPOAuthPrincipal{}) || again != nil || !errors.Is(check(ctx), services.ErrMCPOAuthGrant) {
			t.Fatal("stale access survived fresh lookup or in-flight recheck")
		}
	}
	denyRefresh := func(t *testing.T, pair services.MCPOAuthTokens) {
		t.Helper()
		got, err := codes.Refresh(ctx, pair.Refresh, request)
		if !errors.Is(err, services.ErrMCPOAuthGrant) || got != (services.MCPOAuthTokens{}) {
			t.Fatal("refresh survived grant invalidation:", err)
		}
	}
	t.Run("LiveAccess", func(t *testing.T) {
		first := issue(t)
		id, check := read(t, first)
		next, err := codes.Refresh(ctx, first.Refresh, request)
		if err != nil {
			t.Fatal(err)
		}
		deny(t, first, check)
		nextID, nextCheck := read(t, next)
		if id != nextID {
			t.Fatal("rotation changed grant identity")
		}
		denyRefresh(t, first) // Proven replay invalidates the new generation too.
		deny(t, next, nextCheck)
	})
	t.Run("AccessDeadlines", func(t *testing.T) {
		pair := issue(t)
		id, check := read(t, pair)
		if _, err := f.db.ExecContext(ctx, "UPDATE mcp_oauth_grants SET access_expires_at=0 WHERE id=?", id); err != nil {
			t.Fatal(err)
		}
		deny(t, pair, check)
		next, err := codes.Refresh(ctx, pair.Refresh, request)
		if err != nil {
			t.Fatal(err)
		}
		_, nextCheck := read(t, next)
		if _, err := f.db.ExecContext(ctx, "UPDATE mcp_oauth_grants SET expires_at=0 WHERE id=?", id); err != nil {
			t.Fatal(err)
		}
		deny(t, next, nextCheck)
		denyRefresh(t, next)
	})
	t.Run("LiveOwner", func(t *testing.T) {
		pair := issue(t)
		id, check := read(t, pair)
		if _, err := f.db.ExecContext(ctx, "UPDATE users SET active=0 WHERE id=?", uid); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if _, err := f.db.ExecContext(ctx, "UPDATE users SET active=1 WHERE id=?", uid); err != nil {
				t.Error(err)
			}
		})
		deny(t, pair, check)
		if !errors.Is(owner.RevokeOwned(ctx, uid, id), ports.ErrNotFound) {
			t.Fatal("inactive session owner changed grant")
		}
	})
	t.Run("OwnerRevocation", func(t *testing.T) {
		admin := &domain.User{Username: "oauth-other-admin", IsAdmin: true, Active: true, Timezone: "UTC"}
		if err := f.users(f.db).Create(ctx, admin); err != nil {
			t.Fatal(err)
		}
		pair, sibling := issue(t), issue(t)
		id, check := read(t, pair)
		_, siblingCheck := read(t, sibling)
		if !errors.Is(owner.RevokeOwned(ctx, admin.ID, id), ports.ErrNotFound) || !errors.Is(owner.RevokeOwned(ctx, uid, id+999999), ports.ErrNotFound) || check(ctx) != nil {
			t.Fatal("foreign and missing grants were distinguishable or changed")
		}
		if err := owner.RevokeOwned(ctx, uid, id); err != nil {
			t.Fatal(err)
		}
		deny(t, pair, check)
		denyRefresh(t, pair)
		if siblingCheck(ctx) != nil || !errors.Is(owner.RevokeOwned(ctx, uid, id), ports.ErrNotFound) {
			t.Fatal("wrong grant revoked or repeat changed state")
		}
	})
	t.Run("RevokeVersusRefresh", func(t *testing.T) {
		pair := issue(t)
		id, check := read(t, pair)
		start := make(chan struct{})
		done := make(chan error, 1)
		go func() { <-start; done <- owner.RevokeOwned(ctx, uid, id) }()
		close(start)
		next, err := codes.Refresh(ctx, pair.Refresh, request)
		if revokeErr := <-done; revokeErr != nil {
			t.Fatal(revokeErr)
		}
		deny(t, pair, check)
		if err == nil {
			// Rotation may have committed first; the replacement must be dead too.
			deny(t, next, check)
			denyRefresh(t, next)
		} else if !errors.Is(err, services.ErrMCPOAuthGrant) || next != (services.MCPOAuthTokens{}) {
			t.Fatal("unexpected concurrent refresh outcome:", err)
		}
		var revoked bool
		if err := f.db.NewRaw("SELECT revoked_at IS NOT NULL FROM mcp_oauth_grants WHERE id=?", id).Scan(ctx, &revoked); err != nil || !revoked {
			t.Fatal("revocation did not persist:", err)
		}
	})
}
