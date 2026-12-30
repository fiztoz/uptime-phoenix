package services

import (
	"context"
	"slices"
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

func TestAvailabilityOfAMonitorCheckedFromSeveralRegions(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	start := now.Add(-20 * time.Minute)
	set := &domain.MonitorProbeAssignments{MonitorID: 1, Revision: 1, HealthPolicy: domain.HealthPolicyAnyDown}
	history := make([]domain.AssignmentInterval, 0, 2)
	for _, probe := range []string{domain.LocalProbeID, "asia"} {
		set.Assignments = append(set.Assignments, domain.ProbeAssignment{MonitorID: 1, ProbeID: probe, Generation: 1, CreatedAt: start})
		history = append(history, domain.AssignmentInterval{ProbeID: probe, Generation: 1, Revision: 1, Policy: domain.HealthPolicyAnyDown, From: start})
	}
	regional := &healthRegionalRepo{observations: map[int64][]domain.RegionalObservation{}}
	health := NewMonitorHealthService(
		healthMonitorRepo{monitors: map[int64]*domain.Monitor{1: {ID: 1, Active: true, Interval: 60, Timeout: 5}}},
		healthAssignmentRepo{sets: map[int64]*domain.MonitorProbeAssignments{1: set}, history: map[int64][]domain.AssignmentInterval{1: history}},
		regional, healthAccess{allow: map[int64]bool{1: true}},
	)
	health.SetProjections(availabilityProjections{})
	svc := NewInvestigationService(health, &investigationSources{}, &investigationSources{}, changesMaintenance{})
	// The checks of one region say 100%. That is not the monitor's uptime.
	local := 100.0
	svc.SetStats(availabilityStats{stats: &MonitorStats{Uptime24h: &local, Uptime30d: &local}})
	out, err := svc.Availability(t.Context(), 4, 1, now)
	if err != nil || out.Uptime24h != nil || out.Uptime30d != nil || out.Coverage.Complete || !slices.Contains(out.Coverage.Gaps, "no_24h_observations") {
		t.Fatalf("no evidence was reported as uptime: %+v %v", out, err)
	}
	// The other region was down for the first quarter of the window.
	for i := range 20 {
		at := start.Add(time.Duration(i) * time.Minute)
		for j, probe := range []string{domain.LocalProbeID, "asia"} {
			status := domain.StatusUp
			if probe == "asia" && i < 5 {
				status = domain.StatusDown
			}
			regional.observations[1] = append(regional.observations[1], domain.RegionalObservation{ID: int64(2*i + j + 1), MonitorID: 1, ProbeID: probe, AssignmentGeneration: 1, Status: status, ObservedAt: at})
		}
	}
	out, err = svc.Availability(t.Context(), 4, 1, now)
	if err != nil || out.Basis != "overall_status_time" || out.Uptime24h == nil || *out.Uptime24h != 75 || out.Uptime30d == nil || *out.Uptime30d != 75 {
		t.Fatalf("overall uptime: %+v %v", out, err)
	}
	if _, err := svc.Availability(t.Context(), 4, 2, now); err != ports.ErrNotFound {
		t.Fatal(err)
	}
}
