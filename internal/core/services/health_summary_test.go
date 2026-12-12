package services

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

type summaryCounter struct {
	calls      int
	err        error
	restricted bool
	counts     map[string]int64
}

func (c *summaryCounter) ListSummaries(context.Context, ports.MonitorFilter, *domain.Status) ([]ports.MonitorSummary, error) {
	return nil, errors.New("page query must not stand in for fleet counts")
}
func (c *summaryCounter) CountSummaries(_ context.Context, f ports.MonitorFilter, status *domain.Status) (int64, error) {
	c.calls++
	if f.Limit != 0 || f.RestrictToIDs != c.restricted || (c.restricted && len(f.MonitorIDs) != 1) || (!c.restricted && f.MonitorIDs != nil) {
		return 0, errors.New("visibility filter lost")
	}
	key := "all"
	if f.Active != nil && !*f.Active {
		key = "paused"
	}
	if status != nil {
		key = status.String()
	}
	return c.counts[key], c.err
}

func TestHealthSummaryUsesVisibilityAndDoesNotFlattenUnknown(t *testing.T) {
	h := newAccessHarness(t)
	owner, other := h.addUser(t, "owner", false), h.addUser(t, "other", false)
	visible, hidden := h.addMonitor(t, "visible", nil), h.addMonitor(t, "hidden", nil)
	if err := h.perms.Grant(t.Context(), &domain.UserPermission{UserID: owner, MonitorID: &visible}); err != nil {
		t.Fatal(err)
	}
	counter := &summaryCounter{restricted: true, counts: map[string]int64{"all": 3, "paused": 1, "UP": 1, "UNKNOWN": 1}}
	svc := NewHealthSummaryService(h.svc, counter)
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.FixedZone("east", 7*3600))
	out, err := svc.Summarize(t.Context(), owner, now)
	if err != nil {
		t.Fatal(err)
	}
	if out.AsOf != now.UTC() || out.Total != 3 || out.Paused != 1 || out.Up != 1 || out.Unknown != 1 || out.Down != 0 || counter.calls != 7 {
		t.Fatalf("unexpected summary %+v calls=%d", out, counter.calls)
	}
	if out, err := svc.Summarize(t.Context(), other, now); err != nil || out.Total != 0 || counter.calls != 7 {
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
