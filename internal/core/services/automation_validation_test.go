package services

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

// recordingValidator stands in for the checker registry's ValidateConfig.
type recordingValidator struct {
	calls []string
	urls  []any
	err   error
}

func (v *recordingValidator) validate(monitorType string, config map[string]any) error {
	v.calls = append(v.calls, monitorType)
	v.urls = append(v.urls, config["url"])
	return v.err
}

// Plans must pass the same checker validation as every other monitor create,
// both when a key prepares them and again just before the owner applies one.
func TestAutomationPlansUseSharedValidation(t *testing.T) {
	ctx := context.Background()

	t.Run("prepare", func(t *testing.T) {
		users := newInMemUserRepo()
		owner := &domain.User{Username: "owner", Active: true, IsAdmin: true, PrivilegeRevision: 2}
		if err := users.Create(ctx, owner); err != nil {
			t.Fatal(err)
		}
		now := time.Unix(1_800_000_000, 0).UTC()
		key := domain.APIKeyPrincipal{ID: 50, Scopes: []string{domain.MCPAutomationScope}}
		store := &fakeEnrollmentStore{byKey: map[int64]domain.AutomationEnrollment{50: {
			ID: 8, Revision: 3, KeyID: 50, OwnerID: owner.ID, EnrolledBy: owner.ID, OwnerPrivilegeRevision: 2,
			Actions: []domain.AutomationAction{domain.ActionMonitorCreate}, GroupIDs: []int64{3}, ExpiresAt: now.Add(time.Hour),
		}}}
		journal := &fakePrepareJournal{}
		v := &recordingValidator{}
		p := NewAutomationProposals(users, store, journal, &fakeGroups{ids: []int64{3}}, &fakeRights{groups: []int64{3}}, &fakeClock{now: now}).
			WithConfigValidator(v.validate)
		fields := map[string]any{"name": "Checkout", "url": "https://shop.example.com/health"}

		if _, _, err := p.PrepareCreate(ctx, owner.ID, key, domain.TransportMCP, "req-1", 3, fields); err != nil {
			t.Fatalf("prepare: %v", err)
		}
		if len(v.calls) != 1 || v.calls[0] != "http" || v.urls[0] != "https://shop.example.com/health" {
			t.Fatalf("the checker validation saw %v %v", v.calls, v.urls)
		}

		v.err = errors.New("url host is not allowed")
		_, _, err := p.PrepareCreate(ctx, owner.ID, key, domain.TransportMCP, "req-2", 3, fields)
		if !errors.Is(err, domain.ErrValidation) || len(journal.prepared) != 1 {
			t.Fatalf("a plan the checker refuses was stored: %v (%d stored)", err, len(journal.prepared))
		}

		// The plan's own stricter rules still apply before the checker's.
		v.err = nil
		calls := len(v.calls)
		_, _, err = p.PrepareCreate(ctx, owner.ID, key, domain.TransportMCP, "req-3", 3,
			map[string]any{"name": "x", "url": "https://a.example.com/?key=abc"})
		if !errors.Is(err, domain.ErrValidation) || len(v.calls) != calls {
			t.Fatalf("a query string reached the checker or was accepted: %v", err)
		}
	})

	t.Run("approve", func(t *testing.T) {
		f := newApprovalFixture(t)
		_, command, err := domain.NormalizeAutomationHTTPCreate(map[string]any{"name": "Checkout", "url": "https://shop.example.com/health"})
		if err != nil {
			t.Fatal(err)
		}
		f.journal.op.Action, f.journal.op.Command = domain.ActionMonitorCreate, command
		applier := &fakeApplier{}
		v := &recordingValidator{err: errors.New("url host is not allowed")}
		f.svc.WithApplier(applier, &recordingBus{}, &recordingScopes{}).WithConfigValidator(v.validate)

		if _, err := f.svc.ApproveAndApply(ctx, f.owner.ID, "session-token", f.journal.op.OperationID, []byte(`{}`)); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("a plan the checker now refuses was approved: %v", err)
		}
		if len(applier.got) != 0 || len(v.calls) != 1 {
			t.Fatal("a refused plan reached the store, or the checker was not asked")
		}

		v.err = nil
		receipt, err := f.svc.ApproveAndApply(ctx, f.owner.ID, "session-token", f.journal.op.OperationID, []byte(`{}`))
		if err != nil || receipt.MonitorID != 41 || len(applier.got) != 1 {
			t.Fatalf("a valid plan did not apply: %+v %v", receipt, err)
		}
	})
}
