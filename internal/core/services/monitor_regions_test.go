package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

func TestMonitorRegionsCurrent(t *testing.T) {
	at := time.Date(2026, 10, 10, 8, 0, 0, 0, time.FixedZone("east", 7*3600))
	m := &domain.Monitor{ID: 7, Interval: 60, Timeout: 5, Active: true}
	set := &domain.MonitorProbeAssignments{MonitorID: m.ID, HealthPolicy: domain.HealthPolicyAnyDown}
	states := make([]domain.RegionalState, 0, 6)
	window, err := RegionalFreshnessWindow(m.Interval, 0, m.Timeout)
	if err != nil {
		t.Fatal(err)
	}
	for i, id := range []string{"private-up", "private-down", "private-expired", "private-clock", "private-other", "private-old", "private-missing"} {
		set.Assignments = append(set.Assignments, domain.ProbeAssignment{MonitorID: m.ID, ProbeID: id, Generation: 2})
		state := domain.RegionalState{MonitorID: m.ID, ProbeID: id, AssignmentGeneration: 2, ObservedAt: at, Status: domain.StatusUp}
		switch i {
		case 1:
			state.Status = domain.StatusDown
		case 2:
			state.ObservedAt = at.Add(-window)
		case 3:
			state.ObservedAt = at.Add(time.Minute)
		case 4:
			state.UnknownReason = "private diagnostic"
		case 5:
			state.AssignmentGeneration = 1
		case 6:
			continue
		}
		states = append(states, state)
	}
	regional := &healthRegionalRepo{states: map[int64][]domain.RegionalState{m.ID: states}}
	health := NewMonitorHealthService(healthMonitorRepo{monitors: map[int64]*domain.Monitor{m.ID: m}}, healthAssignmentRepo{sets: map[int64]*domain.MonitorProbeAssignments{m.ID: set}}, regional, healthAccess{allow: map[int64]bool{m.ID: true}})
	svc := NewMonitorRegionsService(health, "test installation")
	read := func() *MonitorRegions {
		t.Helper()
		got, err := svc.Current(t.Context(), 1, m.ID, at)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	if _, err := svc.Current(t.Context(), 1, 99, at); !errors.Is(err, ports.ErrNotFound) || regional.listCalls != 0 {
		t.Fatal("read evidence for a hidden monitor")
	}
	got := read()
	if got.Scope != "overall" || got.AsOf.Location() != time.UTC || got.OverallStatus == nil || *got.OverallStatus != "down" || got.TotalCount != 7 || got.FreshCount != 2 || got.Truncated {
		t.Fatalf("unexpected overall summary: %+v", got)
	}
	counts := map[string]int{}
	for _, r := range got.Regions {
		counts[r.Status+"/"+r.Freshness]++
	}
	if !reflect.DeepEqual(counts, map[string]int{"up/fresh": 1, "down/fresh": 1, "unknown/stale": 1, "unknown/incomplete": 3, "unknown/missing": 1}) {
		t.Fatalf("regional states: %v", counts)
	}
	data, err := json.Marshal(got)
	if err != nil || strings.Contains(string(data), "private") {
		t.Fatal("private probe fields escaped")
	}
	slices.Reverse(set.Assignments)
	if !reflect.DeepEqual(got, read()) {
		t.Fatal("alias order depended on registry order")
	}
	alias := svc.alias(m.ID, "private-up")
	if alias != NewMonitorRegionsService(health, "test installation").alias(m.ID, "private-up") || alias == svc.alias(m.ID+1, "private-up") || alias == NewMonitorRegionsService(health, "other installation").alias(m.ID, "private-up") {
		t.Fatal("unstable or linkable alias")
	}
	m.Active = false
	paused := read()
	if *paused.OverallStatus != "paused" || paused.FreshCount != 0 || paused.Regions[0].Status != "paused" {
		t.Fatal("paused evidence treated as live")
	}
	m.Active = true
	for i := 0; i < 100; i++ {
		set.Assignments = append(set.Assignments, domain.ProbeAssignment{MonitorID: m.ID, ProbeID: fmt.Sprintf("extra-%d", i), Generation: 1})
	}
	large := read()
	if !large.Truncated || len(large.Regions) != 100 || large.TotalCount != 107 || large.FreshCount != 2 || *large.OverallStatus != "down" {
		t.Fatal("truncation lost policy evidence or coverage")
	}
	set.Assignments = []domain.ProbeAssignment{{MonitorID: m.ID, ProbeID: domain.LocalProbeID, Generation: 1}}
	// Local-only checks can legitimately lack a regional freshness window.
	m.Interval = 0
	before := regional.listCalls
	local := read()
	if regional.listCalls != before {
		t.Fatal("local-only monitor queried regional storage")
	}
	if local.Scope != "local" || local.OverallStatus != nil || local.Regions == nil || len(local.Regions) != 0 {
		t.Fatal("local-only monitor fabricated regional health")
	}
	health.SetAccess(&revokingRegionViewer{})
	if result, err := svc.Current(t.Context(), 1, m.ID, at); !errors.Is(err, ports.ErrNotFound) || result != nil {
		t.Fatal("returned data after visibility revocation")
	}
}

type revokingRegionViewer struct{ checked bool }

func (v *revokingRegionViewer) CanViewMonitor(context.Context, int64, int64) (bool, error) {
	allow := !v.checked
	v.checked = true
	return allow, nil
}
