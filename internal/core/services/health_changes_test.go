package services

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

type changesMaintenance struct{}

func (changesMaintenance) IsActive(context.Context, int64) (bool, error) { return false, nil }

func TestHealthChangesUsesDelegatedVisibility(t *testing.T) {
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	h := newAccessHarness(t)
	owner := h.addUser(t, "owner", false)
	admin := h.addUser(t, "admin", true)
	visible := h.addMonitor(t, "visible", nil)
	if err := h.perms.Grant(t.Context(), &domain.UserPermission{UserID: owner, MonitorID: &visible}); err != nil {
		t.Fatal(err)
	}
	set := &domain.MonitorProbeAssignments{Assignments: []domain.ProbeAssignment{{ProbeID: domain.LocalProbeID}}}
	sets := map[int64]*domain.MonitorProbeAssignments{visible: set}
	health := NewMonitorHealthService(h.monitors, healthAssignmentRepo{sets: sets}, nil, h.svc)
	svc := NewInvestigationService(health, &investigationSources{}, &investigationSources{}, changesMaintenance{})
	out, err := svc.Changes(t.Context(), h.svc, owner, now.Add(-time.Hour).Format(time.RFC3339), now)
	if err != nil || out.Truncated || len(out.Changes) != 1 || out.Changes[0].MonitorID != visible {
		t.Fatalf("%+v %v", out, err)
	}
	hidden := h.addMonitor(t, "hidden from owner", nil)
	sets[hidden] = set
	out, err = svc.Changes(t.Context(), h.svc, admin, now.Add(-time.Hour).Format(time.RFC3339), now)
	if err != nil || out.Truncated || len(out.Changes) != 2 {
		t.Fatalf("administrator changes: %+v %v", out, err)
	}
	for i := range healthChangeLimit {
		sets[h.addMonitor(t, fmt.Sprintf("fleet-%03d", i), nil)] = set
	}
	out, err = svc.Changes(t.Context(), h.svc, admin, now.Add(-time.Hour).Format(time.RFC3339), now)
	if err != nil || !out.Truncated || len(out.Changes) != healthChangeLimit {
		t.Fatalf("administrator scan is not bounded: %d truncated=%v %v", len(out.Changes), out.Truncated, err)
	}
	if _, err := svc.Changes(t.Context(), h.svc, owner, "", now); !errors.Is(err, domain.ErrValidation) {
		t.Fatal("empty since accepted", err)
	}
}

var _ ports.MonitorRepository = (*grpFakeMonitorRepo)(nil)
