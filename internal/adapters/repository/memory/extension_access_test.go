package memory

import (
	"errors"
	"testing"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

// TestSetExtensionGrantChangesOneRow proves the in-memory adapter mutates exactly
// one grant: unrelated grants keep their original grantor, the legacy wildcard
// capability is not re-derived, and a demoted actor is refused.
func TestSetExtensionGrantChangesOneRow(t *testing.T) {
	ctx := t.Context()
	repo := NewUserRepo()
	create := func(name string, admin bool) *domain.User {
		t.Helper()
		u := &domain.User{Username: name, IsAdmin: admin, Active: true}
		if err := repo.Create(ctx, u); err != nil {
			t.Fatal(err)
		}
		return u
	}
	first := create("first-admin", true)
	second := create("second-admin", true)
	member := create("member", false)
	seeded := time.Unix(1000, 0).UTC()
	repo.extensions[member.ID] = map[string]domain.ExtensionGrant{
		"*":   {ExtensionID: "*", Level: domain.ExtensionView, GrantedBy: first.ID, GrantedAt: seeded},
		"two": {ExtensionID: "two", Level: domain.ExtensionWrite, GrantedBy: first.ID, GrantedAt: seeded},
	}
	// Create stores a clone, so mutate the stored rows the authority check reads.
	repo.users[member.ID].CanViewExtensions = true

	grants, err := repo.SetExtensionGrant(ctx, second.ID, member.ID, "one", domain.ExtensionRead, time.Unix(2000, 0).UTC())
	if err != nil {
		t.Fatal(err)
	}
	if len(grants) != 3 || grants[0].ExtensionID != "*" || grants[1].ExtensionID != "one" || grants[2].ExtensionID != "two" {
		t.Fatalf("resulting grants: %+v", grants)
	}
	if grants[1].GrantedBy != second.ID || grants[1].Level != domain.ExtensionRead {
		t.Fatalf("changed grant attribution: %+v", grants[1])
	}
	for _, g := range []domain.ExtensionGrant{grants[0], grants[2]} {
		if g.GrantedBy != first.ID || !g.GrantedAt.Equal(seeded) {
			t.Fatalf("preserved grant was rewritten: %+v", g)
		}
	}
	if !repo.users[member.ID].CanViewExtensions {
		t.Fatal("exact mutation resynchronized the legacy wildcard capability")
	}

	// Revoking the exact grant keeps the wildcard and the unrelated grant.
	grants, err = repo.SetExtensionGrant(ctx, second.ID, member.ID, "one", "", time.Unix(3000, 0).UTC())
	if err != nil {
		t.Fatal(err)
	}
	if len(grants) != 2 || grants[0].ExtensionID != "*" || grants[1].ExtensionID != "two" {
		t.Fatalf("revoked grants: %+v", grants)
	}

	// Authority is re-checked on the stored actor, not the caller's claim.
	repo.users[member.ID].IsAdmin = true
	repo.users[member.ID].Active = false
	if _, err := repo.SetExtensionGrant(ctx, member.ID, member.ID, "two", domain.ExtensionView, time.Now().UTC()); !errors.Is(err, domain.ErrUnauthorized) {
		t.Fatalf("inactive actor: %v", err)
	}
	repo.users[first.ID].IsAdmin = false
	if _, err := repo.SetExtensionGrant(ctx, first.ID, member.ID, "two", domain.ExtensionView, time.Now().UTC()); !errors.Is(err, domain.ErrUnauthorized) {
		t.Fatalf("demoted actor: %v", err)
	}
	if _, err := repo.SetExtensionGrant(ctx, second.ID, member.ID+1000, "two", domain.ExtensionView, time.Now().UTC()); !errors.Is(err, ports.ErrNotFound) {
		t.Fatalf("unknown target: %v", err)
	}
}
