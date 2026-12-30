package services

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

type summaryReader struct {
	calls int
	err   error
	rows  []ports.MonitorSummary
}

func (c *summaryReader) ListSummaries(_ context.Context, f ports.MonitorFilter, status *domain.Status) ([]ports.MonitorSummary, error) {
	c.calls++
	if status != nil || f.Limit != 0 || !f.RestrictToIDs || len(f.MonitorIDs) != 1 {
		return nil, errors.New("visibility filter lost")
	}
	return c.rows, c.err
}

func TestHealthSummaryUsesVisibilityAndDoesNotFlattenUnknown(t *testing.T) {
	h := newAccessHarness(t)
	owner, other := h.addUser(t, "owner", false), h.addUser(t, "other", false)
	visible, hidden := h.addMonitor(t, "visible", nil), h.addMonitor(t, "hidden", nil)
	if err := h.perms.Grant(t.Context(), &domain.UserPermission{UserID: owner, MonitorID: &visible}); err != nil {
		t.Fatal(err)
	}
	// The last status of a paused monitor is not its current health.
	counter := &summaryReader{rows: []ports.MonitorSummary{
		{ID: 1, Active: true, Status: domain.StatusUp}, {ID: 2, Active: true, Status: domain.StatusUnknown}, {ID: 3, Status: domain.StatusDown}}}
	svc := NewHealthSummaryService(h.svc, counter)
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.FixedZone("east", 7*3600))
	out, err := svc.Summarize(t.Context(), owner, now)
	if err != nil {
		t.Fatal(err)
	}
	if out.AsOf != now.UTC() || out.Total != 3 || out.Paused != 1 || out.Up != 1 || out.Unknown != 1 || out.Down != 0 || counter.calls != 1 {
		t.Fatalf("unexpected summary %+v calls=%d", out, counter.calls)
	}
	if out, err := svc.Summarize(t.Context(), other, now); err != nil || out.Total != 0 || counter.calls != 1 {
		t.Fatal("zero grants queried storage", err)
	}
	counter.err = errors.New("unavailable")
	if _, err := svc.Summarize(t.Context(), owner, now); err == nil {
		t.Fatal("storage failure became an empty healthy fleet")
	}
	if hidden == visible {
		t.Fatal("fixture did not create distinct monitors")
	}
}
