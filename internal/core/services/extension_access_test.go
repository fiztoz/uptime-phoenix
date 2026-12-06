package services

import (
	"context"
	"errors"
	"sort"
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

// SetExtensionGrant mirrors the adapter's single-row semantics for service tests:
// it changes one grant and keeps every other grant's stored attribution.
func (f *accessGrantFake) SetExtensionGrant(_ context.Context, actorID, userID int64, extensionID string, level domain.ExtensionLevel, at time.Time) ([]domain.ExtensionGrant, error) {
	next := make([]domain.ExtensionGrant, 0, len(f.records[userID])+1)
	for _, g := range f.records[userID] {
		if g.ExtensionID == extensionID {
			continue
		}
		next = append(next, g)
	}
	if level != "" {
		next = append(next, domain.ExtensionGrant{ExtensionID: extensionID, Level: level, GrantedBy: actorID, GrantedAt: at})
	}
	sort.Slice(next, func(i, j int) bool { return next[i].ExtensionID < next[j].ExtensionID })
	f.records[userID] = next
	return next, nil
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

func TestSetExtensionAccessMutatesExactlyOneGrant(t *testing.T) {
	h := newAccessHarness(t)
	ctx := t.Context()
	member := h.addUser(t, "member", false)
	admin := h.addUser(t, "admin", true)
	otherAdmin := h.addUser(t, "other-admin", true)
	fake := &accessGrantFake{records: map[int64][]domain.ExtensionGrant{}}
	h.svc.extensions = fake
	seeded := time.Unix(1000, 0).UTC()
	if err := h.svc.ReplaceExtensionAccess(ctx, admin, member, []domain.ExtensionGrant{
		{ExtensionID: "*", Level: domain.ExtensionRead, GrantedBy: admin, GrantedAt: seeded},
		{ExtensionID: "one", Level: domain.ExtensionView, GrantedBy: admin, GrantedAt: seeded},
	}); err != nil {
		t.Fatal(err)
	}
	// A non-admin actor is rejected before any repository mutation.
	if _, err := h.svc.SetExtensionAccess(ctx, member, member, "one", domain.ExtensionWrite); !errors.Is(err, domain.ErrUnauthorized) {
		t.Fatalf("non-admin actor: %v", err)
	}
	// The wildcard is the legacy capability, not an exact grant, and a level the
	// catalog does not define is rejected rather than persisted.
	if _, err := h.svc.SetExtensionAccess(ctx, admin, member, "*", domain.ExtensionWrite); !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("wildcard target: %v", err)
	}
	if _, err := h.svc.SetExtensionAccess(ctx, admin, member, "one", "admin"); !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("unknown level: %v", err)
	}
	if _, err := h.svc.SetExtensionAccess(ctx, admin, 0, "one", domain.ExtensionRead); !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("missing target: %v", err)
	}
	if len(fake.records[member]) != 2 {
		t.Fatalf("rejected calls mutated grants: %+v", fake.records[member])
	}
	grants, err := h.svc.SetExtensionAccess(ctx, otherAdmin, member, "one", domain.ExtensionWrite)
	if err != nil {
		t.Fatal(err)
	}
	if len(grants) != 2 || grants[0].ExtensionID != "*" || grants[0].Level != domain.ExtensionRead || grants[0].GrantedBy != admin || !grants[0].GrantedAt.Equal(seeded) {
		t.Fatalf("wildcard grant was rewritten: %+v", grants)
	}
	if grants[1].ExtensionID != "one" || grants[1].Level != domain.ExtensionWrite || grants[1].GrantedBy != otherAdmin || grants[1].GrantedAt.IsZero() {
		t.Fatalf("exact grant attribution: %+v", grants[1])
	}
	// An empty level revokes only that exact grant and keeps the wildcard.
	grants, err = h.svc.SetExtensionAccess(ctx, otherAdmin, member, "one", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(grants) != 1 || grants[0].ExtensionID != "*" || grants[0].Level != domain.ExtensionRead {
		t.Fatalf("revoke: %+v", grants)
	}
}
