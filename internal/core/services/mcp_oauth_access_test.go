package services

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

type oauthAccessFixture struct {
	digest        string
	grant         domain.MCPOAuthGrant
	failure       error
	lookups       int
	owned         []domain.MCPOAuthIssuedGrant
	owner, before int64
	limit         int
	uses          []string
	useFailure    error
}

func (f *oauthAccessFixture) RecordUse(_ context.Context, digest string) error {
	f.uses = append(f.uses, digest)
	return f.useFailure
}

func (f *oauthAccessFixture) ListOwned(_ context.Context, uid, before int64, limit int) ([]domain.MCPOAuthIssuedGrant, error) {
	f.owner, f.before, f.limit = uid, before, limit
	return f.owned, f.failure
}

func (f *oauthAccessFixture) ActiveGrant(ctx context.Context, digest string) (domain.MCPOAuthGrant, error) {
	f.lookups++
	if err := ctx.Err(); err != nil {
		return domain.MCPOAuthGrant{}, err
	}
	if digest != f.digest || f.grant.ID == 0 {
		return domain.MCPOAuthGrant{}, ports.ErrNotFound
	}
	return f.grant, f.failure
}

func (f *oauthAccessFixture) RevokeOwned(_ context.Context, uid, id int64) error {
	if f.failure != nil {
		return f.failure
	}
	if f.grant.UserID != uid || f.grant.ID != id {
		return ports.ErrNotFound
	}
	f.grant = domain.MCPOAuthGrant{}
	return nil
}

func TestMCPOAuthAccessRecheck(t *testing.T) {
	p, b, _ := mcpOAuthFixture(t)
	ctx := t.Context()
	raw := mcpAccessPrefix + strings.Repeat("A", 43)
	original := domain.MCPOAuthGrant{ID: 5, UserID: 7, Binding: b}
	store := &oauthAccessFixture{digest: mcpOAuthDigest(raw), grant: original}
	svc := NewMCPOAuthAccess(p, store)
	deny := func(value string, want error) {
		t.Helper()
		principal, recheck, err := svc.Authenticate(ctx, value)
		if !errors.Is(err, want) || principal != (MCPOAuthPrincipal{}) || recheck != nil {
			t.Fatal("invalid access retained authority")
		}
	}
	for _, value := range []string{"", raw + "=", raw[:len(raw)-1], mcpCodePrefix + strings.Repeat("A", 43), mcpRefreshPrefix + strings.Repeat("A", 43)} {
		deny(value, ErrMCPOAuthGrant)
	}
	if store.lookups != 0 {
		t.Fatal("wrong credential type or syntax reached storage")
	}
	deny(mcpAccessPrefix+strings.Repeat("B", 42)+"A", ErrMCPOAuthGrant)
	if len(store.uses) != 0 {
		t.Fatal("a refused credential was recorded as activity")
	}
	first, cancel := context.WithCancel(ctx)
	principal, recheck, err := svc.Authenticate(first, raw)
	cancel()
	if err != nil || principal != (MCPOAuthPrincipal{UserID: 7, GrantID: 5, ClientID: b.ClientID, Scope: "mcp:read"}) || recheck == nil {
		t.Fatal("missing read-only principal")
	}
	if err := recheck(ctx); err != nil {
		t.Fatal("recheck reused first context:", err)
	}
	if err := recheck(first); !errors.Is(err, context.Canceled) {
		t.Fatal("recheck ignored caller cancellation")
	}
	if len(store.uses) != 1 || store.uses[0] != mcpOAuthDigest(raw) {
		t.Fatal("acceptance must record exactly one use, and rechecks none:", len(store.uses))
	}
	for _, change := range []func(*domain.MCPOAuthGrant){
		func(g *domain.MCPOAuthGrant) { g.ID++ },
		func(g *domain.MCPOAuthGrant) { g.UserID++ },
		func(g *domain.MCPOAuthGrant) { g.Binding.ClientID = "removed" },
		func(g *domain.MCPOAuthGrant) { g.Binding.RedirectURI += "/" },
		func(g *domain.MCPOAuthGrant) { g.Binding.Resource += "/" },
		func(g *domain.MCPOAuthGrant) { g.Binding.Scope = "mcp" },
	} {
		store.grant = original
		change(&store.grant)
		if !errors.Is(recheck(ctx), ErrMCPOAuthGrant) {
			t.Fatal("stale or substituted identity survived recheck")
		}
	}
	store.grant = original
	store.useFailure = errors.New("activity write failed")
	deny(raw, store.useFailure)
	store.useFailure, store.uses = nil, nil
	store.failure = errors.New("storage offline")
	deny(raw, store.failure)
	if len(store.uses) != 0 {
		t.Fatal("an unresolved credential was recorded as activity")
	}
	if !errors.Is(recheck(ctx), store.failure) || !errors.Is(svc.RevokeOwned(ctx, 7, 5), store.failure) {
		t.Fatal("storage error was masked")
	}
	store.failure = nil
	if err := svc.RevokeOwned(ctx, 7, 5); err != nil {
		t.Fatal(err)
	}
	deny(raw, ErrMCPOAuthGrant)
	if !errors.Is(recheck(ctx), ErrMCPOAuthGrant) || len(store.uses) != 0 {
		t.Fatal("revocation did not invalidate recheck, or a revoked grant recorded use")
	}
}
