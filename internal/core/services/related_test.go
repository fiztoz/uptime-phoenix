package services

import (
	"context"
	"testing"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

type relatedBeats struct {
	byID map[int64][]*domain.Heartbeat
}

func (b relatedBeats) ListRecentByMonitor(_ context.Context, id int64, _, _ time.Time, _ int) ([]*domain.Heartbeat, error) {
	return b.byID[id], nil
}

func TestRelatedFailureIsOverlapNotHiddenMembership(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	at := now.Add(-10 * time.Minute)
	h := newAccessHarness(t)
	owner := h.addUser(t, "owner", false)
	visible, other, hidden := h.addMonitor(t, "visible", nil), h.addMonitor(t, "other", nil), h.addMonitor(t, "hidden", nil)
	for _, id := range []int64{visible, other} {
		if err := h.perms.Grant(t.Context(), &domain.UserPermission{UserID: owner, MonitorID: &id}); err != nil {
			t.Fatal(err)
		}
	}
	set := &domain.MonitorProbeAssignments{Assignments: []domain.ProbeAssignment{{ProbeID: domain.LocalProbeID}}}
	health := NewMonitorHealthService(h.monitors, healthAssignmentRepo{sets: map[int64]*domain.MonitorProbeAssignments{visible: set, other: set, hidden: set}}, nil, h.svc)
	beats := relatedBeats{byID: map[int64][]*domain.Heartbeat{
		visible: {{Time: at, Status: domain.StatusDown}},
		other:   {{Time: at.Add(time.Minute), Status: domain.StatusDown}},
		hidden:  {{Time: at, Status: domain.StatusDown}},
	}}
	svc := NewInvestigationService(health, beats, &timelineAlerts{fakeAlertRepo: fakeAlertRepo{}}, changesMaintenance{})
	out, err := svc.Related(t.Context(), h.svc, owner, visible, at.Add(-time.Hour).Format(time.RFC3339), now.Format(time.RFC3339), now)
	if err != nil || len(out.Failures) != 1 || out.Failures[0].MonitorID != other || out.Relation != "time_overlap" {
		t.Fatalf("%+v %v", out, err)
	}
	for _, failure := range out.Failures {
		if failure.MonitorID == hidden {
			t.Fatal("hidden monitor included")
		}
	}
	admin := h.addUser(t, "admin", true)
	out, err = svc.Related(t.Context(), h.svc, admin, visible, at.Add(-time.Hour).Format(time.RFC3339), now.Format(time.RFC3339), now)
	if err != nil || len(out.Failures) != 2 || out.Truncated {
		t.Fatalf("administrator: %+v %v", out, err)
	}
}
