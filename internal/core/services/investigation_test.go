package services

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

type investigationSources struct {
	ports.AlertRepository
	healthProjectionRepo
	beats                   []*domain.Heartbeat
	intervals               []domain.MonitorHealthInterval
	start, end              time.Time
	limit                   int
	primaryErr, optionalErr error
}

func (s *investigationSources) ListRecentByMonitor(_ context.Context, _ int64, from, to time.Time, limit int) ([]*domain.Heartbeat, error) {
	s.start, s.end, s.limit = from, to, limit
	return s.beats, s.primaryErr
}

func (s *investigationSources) RecentPolicyHistory(_ context.Context, _ int64, from, to time.Time, limit int) ([]domain.MonitorHealthInterval, error) {
	s.start, s.end, s.limit = from, to, limit
	return s.intervals, s.primaryErr
}

func (s *investigationSources) GetOpenByMonitorID(context.Context, int64) (*domain.Alert, error) {
	if s.optionalErr != nil {
		return nil, s.optionalErr
	}
	return nil, ports.ErrNotFound
}

func (s *investigationSources) IsActive(context.Context, int64) (bool, error) {
	return true, s.optionalErr
}

func TestInvestigateMonitor(t *testing.T) {
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.FixedZone("east", 7*3600))
	start := now.Add(-24 * time.Hour)
	ctx := t.Context()
	set := &domain.MonitorProbeAssignments{Assignments: []domain.ProbeAssignment{{ProbeID: domain.LocalProbeID}}}
	health := NewMonitorHealthService(
		healthMonitorRepo{monitors: map[int64]*domain.Monitor{1: {ID: 1, Active: false}}},
		healthAssignmentRepo{sets: map[int64]*domain.MonitorProbeAssignments{1: set}},
		nil, healthAccess{allow: map[int64]bool{1: true, 2: true}},
	)
	src := &investigationSources{}
	health.SetProjections(src)
	svc := NewInvestigationService(health, src, src, src)
	for _, id := range []int64{2, 3} {
		if out, err := svc.Investigate(ctx, 12, id, "", "", now); !errors.Is(err, ports.ErrNotFound) || out != nil || src.limit != 0 {
			t.Fatalf("missing or hidden monitor %d: %+v %v", id, out, err)
		}
	}
	get := func() *Investigation {
		t.Helper()
		out, err := svc.Investigate(ctx, 12, 1, "", now.Format(time.RFC3339), now)
		if err != nil {
			t.Fatal(err)
		}
		if src.limit != 101 || src.start != start.UTC() || out.AsOf != now.UTC() || out.Window.To != now.UTC() {
			t.Fatalf("unbounded or non-UTC read: %d %v %+v", src.limit, src.start, out)
		}
		return out
	}
	empty := get()
	if src.end != now.UTC().Add(-time.Nanosecond) || empty.Coverage.Complete || len(empty.Observations) != 0 || !empty.Current.Paused || empty.Current.MaintenanceActive == nil || !*empty.Current.MaintenanceActive || empty.Current.OpenAlert == nil || *empty.Current.OpenAlert {
		t.Fatalf("no measurements must not imply uptime: %+v", empty)
	}
	for i := range 101 {
		src.beats = append(src.beats, &domain.Heartbeat{Time: start, Status: domain.StatusPending, Ping: 101 - i})
	}
	out := get()
	if !out.Truncated || len(out.Observations) != 100 || out.Observations[99].Ping == nil || *out.Observations[99].Ping != 2 || out.Observations[0].Status != "pending" || !out.Coverage.Complete {
		t.Fatalf("limit or tie order: %+v", out)
	}
	src.optionalErr = errors.New("unavailable")
	out = get()
	if out.Coverage.Complete || out.Current.MaintenanceActive != nil || out.Current.OpenAlert != nil || len(out.Coverage.Gaps) != 2 {
		t.Fatalf("missing context reported as facts: %+v", out)
	}
	set.Assignments = append(set.Assignments, domain.ProbeAssignment{ProbeID: "region"})
	out = get()
	if out.Scope != "overall" || src.end != now.UTC() || len(out.Observations) != 0 || len(out.Coverage.Gaps) == 0 || out.Coverage.Gaps[0] != "policy_history_incomplete" {
		t.Fatalf("local evidence substituted for missing history: %+v", out)
	}
	src.primaryErr = errors.New("unavailable")
	if out, err := svc.Investigate(ctx, 12, 1, "", "", now); out != nil || !errors.Is(err, src.primaryErr) {
		t.Fatalf("unavailable policy source: %+v %v", out, err)
	}
}

func TestInvestigationWindow(t *testing.T) {
	now := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	for _, tc := range [][2]string{{"bad", ""}, {"", "bad"}, {"2026-12-12T10:00:00Z", ""}, {"", "2026-12-12T10:00:01Z"}, {"2026-11-12T09:59:59Z", ""}} {
		if _, _, err := investigationWindow(tc[0], tc[1], now); !errors.Is(err, domain.ErrValidation) {
			t.Errorf("accepted %q", tc)
		}
	}
	start, end, err := investigationWindow("2026-11-12T17:00:00+07:00", "", now)
	if err != nil || start != now.Add(-30*24*time.Hour) || end != now {
		t.Fatalf("maximum window: %v %v %v", start, end, err)
	}
}
