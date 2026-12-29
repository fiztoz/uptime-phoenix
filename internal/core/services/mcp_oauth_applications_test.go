package services

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

func TestMCPOAuthApplications(t *testing.T) {
	p, b, _ := mcpOAuthFixture(t)
	store := new(oauthAccessFixture)
	svc := NewMCPOAuthAccess(p, store)
	ctx := t.Context()
	grant := func(id int64) domain.MCPOAuthIssuedGrant {
		return domain.MCPOAuthIssuedGrant{MCPOAuthGrant: domain.MCPOAuthGrant{ID: id, UserID: 7, Binding: b}, IssuedAt: 1700000000, ExpiresAt: 1700006000}
	}
	if _, err := svc.ListOwned(ctx, 0, 0); err != ErrMCPOAuthRequest || store.limit != 0 {
		t.Fatal("missing owner reached store")
	}
	if _, err := svc.ListOwned(ctx, 7, -1); err != ErrMCPOAuthRequest || store.limit != 0 {
		t.Fatal("negative cursor reached store")
	}
	for i := range 51 {
		store.owned = append(store.owned, grant(int64(110-2*i)))
	}
	store.owned[0].LastUsedAt = 1700000300
	page, err := svc.ListOwned(ctx, 7, 111)
	if err != nil || store.owner != 7 || store.before != 111 || store.limit != 51 || len(page.Applications) != 50 || page.NextBeforeID != 12 {
		t.Fatal("wrong bounded grant page")
	}
	app := page.Applications[0]
	if app.GrantID != 110 || app.ClientName != "Desktop" || app.ClientID != b.ClientID || app.EffectiveScope != "mcp:read" || app.IssuedAt.Location() != time.UTC || app.IssuedAt.Unix() != 1700000000 || app.ExpiresAt.Unix() != 1700006000 {
		t.Fatal("wrong application facts")
	}
	if app.LastUsedAt.Location() != time.UTC || app.LastUsedAt.Unix() != 1700000300 || !page.Applications[1].LastUsedAt.IsZero() {
		t.Fatal("last use must be UTC when recorded and zero, not the epoch, when absent")
	}
	store.owned = store.owned[:50]
	page, err = svc.ListOwned(ctx, 7, 0)
	if err != nil || page.NextBeforeID != 0 {
		t.Fatal("exact page should not advertise a continuation")
	}
	for _, change := range []string{"registration", "callback", "resource", "scope", "challenge"} {
		g := grant(5)
		switch change {
		case "registration":
			g.Binding.ClientID = "uninstalled"
		case "callback":
			g.Binding.RedirectURI += "/changed"
		case "resource":
			g.Binding.Resource += "/changed"
		case "scope":
			g.Binding.Scope = "mcp"
		case "challenge":
			g.Binding.CodeChallenge = ""
		}
		store.owned = []domain.MCPOAuthIssuedGrant{g}
		page, err = svc.ListOwned(ctx, 7, 0)
		if err != nil || len(page.Applications) != 1 {
			t.Fatal("unavailable connection should remain revocable")
		}
		item := page.Applications[0]
		if item.GrantID != 5 || item.ClientID != g.Binding.ClientID || item.ClientName != "" || item.EffectiveScope != "" {
			t.Fatal("stale binding inherited current registration")
		}
	}
	known := grant(5)
	known.Binding.ClientID, known.Binding.RedirectURI = claudeCodeApp, "http://localhost:55783/callback"
	store.owned = []domain.MCPOAuthIssuedGrant{known}
	for policy, name := range map[*MCPOAuthPolicy]string{p.WithKnownApps(): "Claude Code", p: ""} {
		page, err = NewMCPOAuthAccess(policy, store).ListOwned(ctx, 7, 0)
		if err != nil || len(page.Applications) != 1 || page.Applications[0].ClientName != name || page.Applications[0].ClientID != claudeCodeApp {
			t.Fatalf("known app: want name %q, got %+v, %v", name, page, err)
		}
	}
	foreign := grant(2)
	foreign.UserID = 9
	for _, bad := range []domain.MCPOAuthIssuedGrant{foreign, grant(0), grant(3), grant(4)} {
		store.owned = []domain.MCPOAuthIssuedGrant{grant(3), bad}
		if page, err = svc.ListOwned(ctx, 7, 4); err == nil || len(page.Applications) != 0 {
			t.Fatal("inconsistent page released data")
		}
	}
	store.owned = []domain.MCPOAuthIssuedGrant{grant(3)}
	store.failure = context.DeadlineExceeded
	if page, err = svc.ListOwned(ctx, 7, 0); !errors.Is(err, context.DeadlineExceeded) || len(page.Applications) != 0 {
		t.Fatal("partial read released data")
	}
	store.failure = nil
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if page, err = svc.ListOwned(canceled, 7, 0); !errors.Is(err, context.Canceled) || len(page.Applications) != 0 {
		t.Fatal("canceled read released data")
	}
}
