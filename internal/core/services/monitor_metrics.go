package services

import (
	"context"
	"fmt"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

// MonitorMetricsService reads the state of all active monitors for the metrics
// endpoint. It reads what is stored, so the process that answers a scrape need
// not be the one that runs the checks, and a restart loses nothing.
type MonitorMetricsService struct {
	summaries    ports.MonitorSummaryReader
	heartbeats   ports.HeartbeatBatchReader
	certificates ports.CertificateDaysReader
}

// NewMonitorMetricsService creates a MonitorMetricsService.
func NewMonitorMetricsService(summaries ports.MonitorSummaryReader, heartbeats ports.HeartbeatBatchReader, certificates ports.CertificateDaysReader) *MonitorMetricsService {
	return &MonitorMetricsService{summaries: summaries, heartbeats: heartbeats, certificates: certificates}
}

// MonitorSamples implements ports.MonitorSampleReader.
func (s *MonitorMetricsService) MonitorSamples(ctx context.Context) ([]ports.MonitorSample, error) {
	active := true
	rows, err := s.summaries.ListSummaries(ctx, ports.MonitorFilter{Active: &active}, nil)
	if err != nil {
		return nil, fmt.Errorf("monitor metrics: list monitors: %w", err)
	}
	ids := make([]int64, len(rows))
	for i, m := range rows {
		ids[i] = m.ID
	}
	latest, err := s.heartbeats.GetLatestForMonitors(ctx, ids)
	if err != nil {
		return nil, fmt.Errorf("monitor metrics: list newest checks: %w", err)
	}
	certificates, err := s.certificates.CertificateDays(ctx, ids)
	if err != nil {
		return nil, fmt.Errorf("monitor metrics: list certificates: %w", err)
	}
	samples := make([]ports.MonitorSample, len(rows))
	for i, m := range rows {
		samples[i] = ports.MonitorSample{ID: m.ID, Name: m.Name, Type: m.Type, Status: m.Status}
		if beat := latest[m.ID]; beat != nil {
			samples[i].LatencyMs = beat.Ping
		}
		if days, ok := certificates[m.ID]; ok {
			samples[i].CertDays = &days
		}
	}
	return samples, nil
}

// heartbeatCounter counts recorded checks. ports.MetricsExporter satisfies it.
type heartbeatCounter interface {
	IncHeartbeat(monitorID int64, status string)
}

// CountHeartbeats counts every "heartbeat" event until the bus closes events.
func CountHeartbeats(events <-chan ports.Event, counter heartbeatCounter) {
	for event := range events {
		if id, status, ok := recordedHeartbeat(event.Payload); ok {
			counter.IncHeartbeat(id, status.String())
		}
	}
}

// recordedHeartbeat reads a "heartbeat" payload. Between processes it arrives
// as decoded JSON, where the domain types have no tags and numbers are floats.
func recordedHeartbeat(payload any) (int64, domain.Status, bool) {
	switch p := payload.(type) {
	case *domain.Heartbeat:
		if p != nil {
			return p.MonitorID, p.Status, true
		}
	case domain.HeartbeatPublication:
		return recordedHeartbeat(p.Heartbeat)
	case map[string]any:
		if inner, ok := p["Heartbeat"]; ok {
			return recordedHeartbeat(inner)
		}
		id, okID := p["MonitorID"].(float64)
		status, okStatus := p["Status"].(float64)
		return int64(id), domain.Status(int(status)), okID && okStatus && id > 0
	}
	return 0, 0, false
}
