package services

import (
	"context"
	"testing"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

type availabilityProjections struct{ *healthProjectionRepo }

func (availabilityProjections) RecentPolicyHistory(context.Context, int64, time.Time, time.Time, int) ([]domain.MonitorHealthInterval, error) {
	return nil, nil
}

type availabilityStats struct{ stats *MonitorStats }

func (a availabilityStats) GetStats(context.Context, int64) (*MonitorStats, error) {
	return a.stats, nil
}

func TestAvailabilityDoesNotInventOverallUptime(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	set := &domain.MonitorProbeAssignments{Assignments: []domain.ProbeAssignment{{ProbeID: domain.LocalProbeID}, {ProbeID: "remote"}}}
	health := NewMonitorHealthService(
		healthMonitorRepo{monitors: map[int64]*domain.Monitor{1: {ID: 1, Active: true}}},
		healthAssignmentRepo{sets: map[int64]*domain.MonitorProbeAssignments{1: set}},
		nil, healthAccess{allow: map[int64]bool{1: true}},
	)
	health.SetProjections(availabilityProjections{})
	svc := NewInvestigationService(health, &investigationSources{}, &investigationSources{}, changesMaintenance{})
	pct := 99.0
	svc.SetStats(availabilityStats{stats: &MonitorStats{Uptime24h: &pct, Uptime30d: &pct}})
	out, err := svc.Availability(t.Context(), 4, 1, now)
	if err != nil || out.Uptime24h != nil || out.Uptime30d != nil || out.Coverage.Gaps[0] != "overall_uptime_unavailable" {
		t.Fatalf("overall sample reused as availability: %+v %v", out, err)
	}
	if _, err := svc.Availability(t.Context(), 4, 2, now); err != ports.ErrNotFound {
		t.Fatal(err)
	}
}
