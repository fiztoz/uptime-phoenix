package services

import (
	"testing"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

func TestInvestigationCursorRejectsOverall(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	set := &domain.MonitorProbeAssignments{Assignments: []domain.ProbeAssignment{{ProbeID: domain.LocalProbeID}, {ProbeID: "remote"}}}
	health := NewMonitorHealthService(
		healthMonitorRepo{monitors: map[int64]*domain.Monitor{1: {ID: 1, Active: true}}},
		healthAssignmentRepo{sets: map[int64]*domain.MonitorProbeAssignments{1: set}},
		nil, healthAccess{allow: map[int64]bool{1: true}},
	)
	health.SetProjections(availabilityProjections{})
	svc := NewInvestigationService(health, &investigationSources{}, &investigationSources{}, changesMaintenance{})
	if _, err := svc.InvestigateBefore(t.Context(), 4, 1, now.Add(-time.Hour).Format(time.RFC3339), now.Format(time.RFC3339), now.Add(-time.Minute).Format(time.RFC3339), 9, now); err != domain.ErrValidation {
		t.Fatal(err)
	}
}
