package services

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

type metricsStore struct {
	rows     []ports.MonitorSummary
	beats    map[int64]*domain.Heartbeat
	days     map[int64]int
	failures map[string]error
}

func (s *metricsStore) ListSummaries(_ context.Context, f ports.MonitorFilter, status *domain.Status) ([]ports.MonitorSummary, error) {
	if f.Active == nil || !*f.Active || f.Limit != 0 || status != nil {
		return nil, errors.New("want every active monitor")
	}
	return s.rows, s.failures["monitors"]
}

func (s *metricsStore) GetLatestForMonitors(context.Context, []int64) (map[int64]*domain.Heartbeat, error) {
	return s.beats, s.failures["beats"]
}

func (s *metricsStore) CertificateDays(context.Context, []int64) (map[int64]int, error) {
	return s.days, s.failures["certificates"]
}

func TestMonitorMetricsReadsStoredState(t *testing.T) {
	store := &metricsStore{
		rows: []ports.MonitorSummary{
			{ID: 1, Name: "web", Type: "http", Active: true, Status: domain.StatusDown},
			{ID: 2, Name: "job", Type: "push", Active: true, Status: domain.StatusUnknown},
		},
		beats:    map[int64]*domain.Heartbeat{1: {MonitorID: 1, Status: domain.StatusUp, Ping: 42}},
		days:     map[int64]int{1: 0},
		failures: map[string]error{},
	}
	svc := NewMonitorMetricsService(store, store, store)
	got, err := svc.MonitorSamples(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	// The status comes from the summary: the newest check of a monitor with
	// several regions is the view of one region. A certificate that expires
	// today has 0 days left, which is not the same as no certificate.
	zero := 0
	want := []ports.MonitorSample{
		{ID: 1, Name: "web", Type: "http", Status: domain.StatusDown, LatencyMs: 42, CertDays: &zero},
		{ID: 2, Name: "job", Type: "push", Status: domain.StatusUnknown},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("samples = %+v, want %+v", got, want)
	}
	for _, part := range []string{"monitors", "beats", "certificates"} {
		store.failures = map[string]error{part: errors.New("unavailable")}
		if _, err := svc.MonitorSamples(t.Context()); err == nil {
			t.Errorf("a failed read of %s looks like a healthy install", part)
		}
	}
}

type countedHeartbeats map[string]int

func (c countedHeartbeats) IncHeartbeat(monitorID int64, status string) {
	c[status] += int(monitorID)
}

func TestCountHeartbeatsReadsBothBusForms(t *testing.T) {
	overall := domain.StatusUp
	hb := func(id int64, status domain.Status) *domain.Heartbeat {
		return &domain.Heartbeat{MonitorID: id, Status: status}
	}
	payloads := []any{
		hb(1, domain.StatusDown),
		domain.HeartbeatPublication{Heartbeat: hb(10, domain.StatusUp), Overall: &overall},
	}
	events := make(chan ports.Event, 16)
	for _, payload := range payloads {
		event := ports.Event{Type: "heartbeat", Payload: payload}
		events <- event
		raw, err := json.Marshal(event) // As the Redis bus sends it.
		if err != nil {
			t.Fatal(err)
		}
		var decoded ports.Event
		if err := json.Unmarshal(raw, &decoded); err != nil {
			t.Fatal(err)
		}
		events <- decoded
	}
	for _, payload := range []any{nil, "text", (*domain.Heartbeat)(nil), domain.HeartbeatPublication{}, map[string]any{}, map[string]any{"Heartbeat": nil}} {
		events <- ports.Event{Type: "heartbeat", Payload: payload}
	}
	close(events)
	got := countedHeartbeats{}
	CountHeartbeats(events, got)
	if want := (countedHeartbeats{"DOWN": 2, "UP": 20}); !reflect.DeepEqual(got, want) {
		t.Fatalf("counted %v, want %v", got, want)
	}
}
