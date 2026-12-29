package services

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

const timelineLimit = 100

// TimelineEvent is one authorized boundary. It carries no message, title, token, or region.
type TimelineEvent struct {
	Time          time.Time `json:"time"`
	Kind          string    `json:"kind"`
	AlertID       int64     `json:"alert_id,omitempty"`
	MaintenanceID int64     `json:"maintenance_id,omitempty"`
}

// MonitorTimeline orders recent evidence and lifecycle boundaries for one visible monitor.
type MonitorTimeline struct {
	MonitorID int64     `json:"monitor_id"`
	AsOf      time.Time `json:"as_of"`
	Window    struct {
		From time.Time `json:"from"`
		To   time.Time `json:"to"`
	} `json:"window"`
	Scope    string          `json:"scope"`
	Events   []TimelineEvent `json:"events"`
	Coverage struct {
		Complete bool     `json:"complete"`
		Gaps     []string `json:"gaps"`
	} `json:"coverage"`
	Truncated bool `json:"truncated"`
}

// Timeline reads the same visibility and observation sources as investigation.
func (s *InvestigationService) Timeline(ctx context.Context, userID, id int64, from, to string, now time.Time) (*MonitorTimeline, error) {
	evidence, err := s.Investigate(ctx, userID, id, from, to, now)
	if err != nil {
		return nil, err
	}
	out := &MonitorTimeline{MonitorID: evidence.MonitorID, AsOf: evidence.AsOf, Scope: evidence.Scope, Events: []TimelineEvent{}, Truncated: evidence.Truncated}
	out.Window = evidence.Window
	out.Coverage.Gaps = append([]string{}, evidence.Coverage.Gaps...)
	observations := evidence.Observations
	if evidence.Scope == "local" && len(observations) > 0 {
		changes, more, ok, err := s.statusChanges(ctx, id, evidence.Window.From, evidence.Window.To)
		if err != nil {
			return nil, err
		}
		if ok {
			// The newest check shows how the window ended. Every other check
			// that repeats a status is not a boundary.
			observations, out.Truncated = observations[:1], more
			for _, change := range changes {
				if at := change.Time.UTC(); !at.Equal(observations[0].Time) {
					observations = append(observations, InvestigationObservation{Time: at, Status: strings.ToLower(change.Status.String())})
				}
			}
		}
	}
	for _, observation := range observations {
		out.add(TimelineEvent{Time: observation.Time, Kind: "observation_" + observation.Status})
		if observation.End != nil {
			out.add(TimelineEvent{Time: *observation.End, Kind: "observation_ended"})
		}
	}
	if evidence.Scope == "local" {
		rows, err := s.alerts.List(ctx, ports.AlertFilter{MonitorID: &id, Limit: timelineLimit + 1})
		if err != nil {
			return nil, fmt.Errorf("reading alert history: %w", err)
		}
		if len(rows) > timelineLimit {
			out.Truncated = true
			rows = rows[:timelineLimit]
		}
		for _, alert := range rows {
			if alert == nil || alert.MonitorID != id {
				return nil, errors.New("alert history crossed monitors")
			}
			out.add(TimelineEvent{Time: alert.FiredAt.UTC(), Kind: "alert_fired", AlertID: alert.ID})
			if alert.AckedAt != nil {
				out.add(TimelineEvent{Time: alert.AckedAt.UTC(), Kind: "alert_acknowledged", AlertID: alert.ID})
			}
			if alert.ResolvedAt != nil {
				out.add(TimelineEvent{Time: alert.ResolvedAt.UTC(), Kind: "alert_resolved", AlertID: alert.ID})
			}
		}
	}
	if s.windows != nil {
		windows, err := s.windows.ListForMonitors(ctx, []int64{id})
		if err != nil {
			return nil, fmt.Errorf("reading maintenance windows: %w", err)
		}
		for _, window := range windows {
			if window.Strategy != "single" || !window.Active {
				out.Coverage.Gaps = append(out.Coverage.Gaps, "unsupported_maintenance")
				continue
			}
			out.add(TimelineEvent{Time: window.StartDate.UTC(), Kind: "maintenance_started", MaintenanceID: window.ID})
			out.add(TimelineEvent{Time: window.EndDate.UTC(), Kind: "maintenance_ended", MaintenanceID: window.ID})
		}
	} else {
		out.Coverage.Gaps = append(out.Coverage.Gaps, "maintenance_history_unavailable")
	}
	sort.SliceStable(out.Events, func(i, j int) bool {
		if out.Events[i].Time.Equal(out.Events[j].Time) {
			return out.Events[i].Kind < out.Events[j].Kind
		}
		return out.Events[i].Time.After(out.Events[j].Time)
	})
	filtered := out.Events[:0]
	for _, event := range out.Events {
		if !event.Time.Before(out.Window.From) && event.Time.Before(out.Window.To) {
			filtered = append(filtered, event)
		}
	}
	out.Events = filtered
	if len(out.Events) > timelineLimit {
		out.Events = out.Events[:timelineLimit]
		out.Truncated = true
	}
	out.Coverage.Complete = len(out.Coverage.Gaps) == 0 && !out.Truncated
	return out, nil
}

func (t *MonitorTimeline) add(event TimelineEvent) {
	event.Time = event.Time.UTC()
	if event.Time.IsZero() {
		t.Coverage.Gaps = append(t.Coverage.Gaps, "incomplete_event_time")
		return
	}
	t.Events = append(t.Events, event)
}
