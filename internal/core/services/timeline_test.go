package services

import (
	"context"
	"testing"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

type timelineAlerts struct {
	fakeAlertRepo
	rows []*domain.Alert
}

func (a *timelineAlerts) List(context.Context, ports.AlertFilter) ([]*domain.Alert, error) {
	return a.rows, nil
}

type timelineMaintenance struct {
	windows []*domain.MaintenanceWindow
}

func (timelineMaintenance) IsActive(context.Context, int64) (bool, error) { return false, nil }
func (m timelineMaintenance) ListForMonitors(context.Context, []int64) ([]*domain.MaintenanceWindow, error) {
	return m.windows, nil
}

func TestTimelineOmitsHiddenDataAndBoundsEvents(t *testing.T) {
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	start := now.Add(-time.Hour)
	set := &domain.MonitorProbeAssignments{Assignments: []domain.ProbeAssignment{{ProbeID: domain.LocalProbeID}}}
	health := NewMonitorHealthService(
		healthMonitorRepo{monitors: map[int64]*domain.Monitor{1: {ID: 1, Active: true}}},
		healthAssignmentRepo{sets: map[int64]*domain.MonitorProbeAssignments{1: set}},
		nil, healthAccess{allow: map[int64]bool{1: true}},
	)
	src := &investigationSources{beats: []*domain.Heartbeat{{Time: start.Add(time.Minute), Status: domain.StatusDown, Msg: "secret"}}}
	maintenance := timelineMaintenance{windows: []*domain.MaintenanceWindow{{
		ID: 9, Title: "secret", Strategy: "single", Active: true, StartDate: start.Add(2 * time.Minute), EndDate: now.Add(time.Minute),
	}}}
	svc := NewInvestigationService(health, src, &timelineAlerts{fakeAlertRepo: fakeAlertRepo{}}, maintenance)
	out, err := svc.Timeline(t.Context(), 4, 1, start.Format(time.RFC3339), now.Format(time.RFC3339), now)
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Events) != 2 || out.Events[0].Kind != "maintenance_started" || out.Events[1].Kind != "observation_down" || out.Events[0].MaintenanceID != 9 {
		t.Fatalf("timeline %+v", out)
	}
	if _, err := svc.Timeline(t.Context(), 4, 2, "", "", now); err != ports.ErrNotFound {
		t.Fatal("hidden monitor", err)
	}
}
