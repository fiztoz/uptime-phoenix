package services

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

type comparisonMaintenance struct{}

func (comparisonMaintenance) IsActive(context.Context, int64) (bool, error) { return false, nil }

func TestCompareRejectsHiddenMembership(t *testing.T) {
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	set := &domain.MonitorProbeAssignments{Assignments: []domain.ProbeAssignment{{ProbeID: domain.LocalProbeID}}}
	health := NewMonitorHealthService(
		healthMonitorRepo{monitors: map[int64]*domain.Monitor{1: {ID: 1, Active: true}, 2: {ID: 2, Active: false}}},
		healthAssignmentRepo{sets: map[int64]*domain.MonitorProbeAssignments{1: set, 2: set}},
		nil, healthAccess{allow: map[int64]bool{1: true, 2: true}},
	)
	src := &investigationSources{}
	svc := NewInvestigationService(health, src, src, comparisonMaintenance{})
	out, err := svc.Compare(t.Context(), 7, []int64{1, 2}, "", "", now)
	if err != nil || len(out.Monitors) != 2 || out.Monitors[0].MonitorID != 1 || out.Monitors[1].Paused != true {
		t.Fatalf("%+v %v", out, err)
	}
	if _, err := svc.Compare(t.Context(), 7, []int64{1, 3}, "", "", now); !errors.Is(err, ports.ErrNotFound) {
		t.Fatal("partial comparison disclosed hidden monitor", err)
	}
	if _, err := svc.Compare(t.Context(), 7, []int64{1, 1}, "", "", now); !errors.Is(err, domain.ErrValidation) {
		t.Fatal("duplicate accepted", err)
	}
}
