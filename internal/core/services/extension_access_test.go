package services

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

type accessGrantFake struct {
	records map[int64][]domain.ExtensionGrant
}

func (f *accessGrantFake) ExtensionGrants(_ context.Context, id int64) ([]domain.ExtensionGrant, error) {
	return f.records[id], nil
}
func (f *accessGrantFake) ReplaceExtensionGrants(_ context.Context, _, userID int64, grants []domain.ExtensionGrant, _ time.Time) error {
	f.records[userID] = grants
	return nil
}

func TestExtensionLevelsRespectCurrentOwnerCatalogAndExactGrants(t *testing.T) {
	h := newAccessHarness(t)
	member := h.addUser(t, "member", false)
	admin := h.addUser(t, "admin", true)
	h.svc.extensions = &accessGrantFake{records: map[int64][]domain.ExtensionGrant{}}
	ctx := t.Context()
	h.svc.SetExtensionCatalog([]string{"one", "two"})
	grants := []domain.ExtensionGrant{{ExtensionID: "*", Level: domain.ExtensionRead}, {ExtensionID: "one", Level: domain.ExtensionView}, {ExtensionID: "retired", Level: domain.ExtensionWrite}}
	if err := h.svc.ReplaceExtensionAccess(ctx, member, member, grants); !errors.Is(err, domain.ErrUnauthorized) {
		t.Fatalf("member replace: %v", err)
	}
	if err := h.svc.ReplaceExtensionAccess(ctx, admin, member, grants); err != nil {
		t.Fatal(err)
	}
	expect := func(owner int64, id string, want domain.ExtensionLevel) {
		t.Helper()
		got, err := h.svc.ExtensionLevel(ctx, owner, id)
		if err != nil || got != want {
			t.Fatalf("owner=%d extension=%q got %q, %v want %q", owner, id, got, err, want)
		}
	}
	expect(member, "one", domain.ExtensionView)
	expect(member, "two", domain.ExtensionRead)
	expect(member, "retired", "")
	expect(admin, "one", domain.ExtensionWrite)
	expect(admin, "retired", "")
	h.svc.SetExtensionCatalog([]string{"retired"})
	expect(member, "retired", domain.ExtensionWrite)
	if err := h.svc.ReplaceExtensionAccess(ctx, admin, member, nil); err != nil {
		t.Fatal(err)
	}
	expect(member, "retired", "")
	h.users.users[member].Active = false
	if level, err := h.svc.ExtensionLevel(ctx, member, "retired"); level != "" || !errors.Is(err, domain.ErrUnauthorized) {
		t.Fatalf("disabled: %q %v", level, err)
	}
}

func TestProgrammaticAccessReadsCurrentMonitorGrantsAndAdminFlag(t *testing.T) {
	h := newAccessHarness(t)
	ctx := t.Context()
	member := h.addUser(t, "member", false)
	id := h.addMonitor(t, "visible", nil)
	if err := h.svc.GrantMonitor(ctx, member, id); err != nil {
		t.Fatal(err)
	}
	if ok, err := h.svc.CanViewMonitor(ctx, member, id); !ok || err != nil {
		t.Fatal(ok, err)
	}
	// A second replica changes durable policy without touching the first cache.
	second := NewAccessService(h.users, h.perms, h.groups, h.monitors)
	if err := second.RevokeMonitor(ctx, member, id); err != nil {
		t.Fatal(err)
	}
	if ok, err := h.svc.CanViewMonitor(WithLiveAccess(ctx), member, id); ok || err != nil {
		t.Fatalf("key retained revoked grant: %t %v", ok, err)
	}
	h.users.users[member].IsAdmin = true
	if admin, err := h.svc.IsAdmin(WithLiveAccess(ctx), member); !admin || err != nil {
		t.Fatal(admin, err)
	}
	h.users.users[member].IsAdmin = false
	if admin, err := h.svc.IsAdmin(WithLiveAccess(ctx), member); admin || err != nil {
		t.Fatal(admin, err)
	}
}
