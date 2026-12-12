package services

import (
	"context"
	"errors"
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
	health := NewMonitorHealthService(h.monitors, healthAssignmentRepo{sets: map[int64]*domain.MonitorProbeAssignments{visible: set}}, nil, h.svc)
	svc := NewInvestigationService(health, &investigationSources{}, &investigationSources{}, changesMaintenance{})
	out, err := svc.Changes(t.Context(), h.svc, owner, now.Add(-time.Hour).Format(time.RFC3339), now)
	if err != nil || out.Truncated || len(out.Changes) != 1 || out.Changes[0].MonitorID != visible {
		t.Fatalf("%+v %v", out, err)
	}
	if _, err := svc.Changes(t.Context(), h.svc, admin, now.Add(-time.Hour).Format(time.RFC3339), now); !errors.Is(err, domain.ErrValidation) {
		t.Fatal("unrestricted visibility was scanned", err)
	}
	if _, err := svc.Changes(t.Context(), h.svc, owner, "", now); !errors.Is(err, domain.ErrValidation) {
		t.Fatal("empty since accepted", err)
	}
}

var _ ports.MonitorRepository = (*grpFakeMonitorRepo)(nil)
