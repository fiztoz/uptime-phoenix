package services

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

const investigationLimit = 100

// Investigation is a safe projection for automation clients. Current describes
// the live monitor, not the end of a historical observation window.
type Investigation struct {
	MonitorID int64     `json:"monitor_id"`
	AsOf      time.Time `json:"as_of"`
	Window    struct {
		From time.Time `json:"from"`
		To   time.Time `json:"to"`
	} `json:"window"`
	Scope   string `json:"scope"`
	Current struct {
		Paused            bool  `json:"paused"`
		MaintenanceActive *bool `json:"maintenance_active"`
		OpenAlert         *bool `json:"open_alert"`
	} `json:"current"`
	Observations []InvestigationObservation `json:"observations"`
	Coverage     struct {
		Complete bool     `json:"complete"`
		Gaps     []string `json:"gaps"`
	} `json:"coverage"`
	Truncated      bool       `json:"truncated"`
	NextBeforeTime *time.Time `json:"next_before_time,omitempty"`
	NextBeforeID   *int64     `json:"next_before_id,omitempty"`
}

// InvestigationObservation is either a local sample or a policy interval.
// Never include message text, check configuration or regional identifiers.
type InvestigationObservation struct {
	Time   time.Time  `json:"time"`
	Status string     `json:"status"`
	End    *time.Time `json:"end,omitempty"`
	Ping   *int       `json:"ping_ms,omitempty"`
}

type maintenanceWindows interface {
	ListForMonitors(context.Context, []int64) ([]*domain.MaintenanceWindow, error)
}

// InvestigationService combines existing monitor reads without executing checks.
type InvestigationService struct {
	health      *MonitorHealthService
	heartbeats  ports.HeartbeatRecentReader
	alerts      ports.AlertRepository
	maintenance maintenanceChecker
	windows     maintenanceWindows
	stats       uptimeReader
}

// NewInvestigationService shares the policy selection and access rules used by monitor health.
func NewInvestigationService(health *MonitorHealthService, heartbeats ports.HeartbeatRecentReader, alerts ports.AlertRepository, maintenance maintenanceChecker) *InvestigationService {
	windows, _ := maintenance.(maintenanceWindows)
	return &InvestigationService{health: health, heartbeats: heartbeats, alerts: alerts, maintenance: maintenance, windows: windows}
}

// Investigate returns at most 100 observations newest first on [from,to).
// The explicit clock anchors defaults and prevents transport-dependent windows.
func (s *InvestigationService) Investigate(ctx context.Context, userID, id int64, from, to string, now time.Time) (*Investigation, error) {
	return s.investigate(ctx, userID, id, from, to, "", 0, now)
}

// InvestigateBefore resumes a local page strictly before the returned cursor.
func (s *InvestigationService) InvestigateBefore(ctx context.Context, userID, id int64, from, to, before string, beforeID int64, now time.Time) (*Investigation, error) {
	if from == "" || to == "" || before == "" || beforeID < 1 {
		return nil, domain.ErrValidation
	}
	return s.investigate(ctx, userID, id, from, to, before, beforeID, now)
}

func (s *InvestigationService) investigate(ctx context.Context, userID, id int64, from, to, before string, beforeID int64, now time.Time) (*Investigation, error) {
	now = now.UTC()
	start, end, err := investigationWindow(from, to, now)
	if err != nil || id < 1 {
		return nil, domain.ErrValidation
	}
	var cursor time.Time
	if before != "" {
		cursor, err = time.Parse(time.RFC3339Nano, before)
		if err != nil || cursor.Before(start) || !cursor.Before(end) {
			return nil, domain.ErrValidation
		}
		cursor = cursor.UTC()
	}
	ctx = WithLiveAccess(ctx)
	if err := s.health.denyIfHidden(ctx, userID, id); err != nil {
		return nil, err
	}
	monitor, set, err := s.health.loadMonitorAssignments(ctx, id)
	if err != nil {
		return nil, err
	}
	out := &Investigation{MonitorID: id, AsOf: now, Observations: []InvestigationObservation{}}
	out.Window.From, out.Window.To = start, end
	out.Current.Paused = !monitor.Active
	out.Coverage.Gaps = []string{}
	intervals, overall, err := s.health.recentPolicyIntervals(ctx, id, set, start, end, investigationLimit+1)
	if err != nil {
		return nil, fmt.Errorf("reading policy observations: %w", err)
	}
	if overall {
		if before != "" {
			return nil, domain.ErrValidation
		}
		out.Scope = "overall"
		out.addIntervals(intervals)
		// The unbound alert store only describes the local assignment. A false
		// result would wrongly imply there are no remote or aggregate alerts.
		out.Coverage.Gaps = append(out.Coverage.Gaps, "overall_alerts_unavailable")
	} else {
		out.Scope = "local"
		var rows []*domain.Heartbeat
		if before != "" {
			reader, ok := s.heartbeats.(ports.HeartbeatCursorReader)
			if !ok {
				return nil, domain.ErrValidation
			}
			rows, err = reader.ListRecentBefore(ctx, id, start, end.Add(-time.Nanosecond), cursor, beforeID, investigationLimit+1)
		} else {
			rows, err = s.heartbeats.ListRecentByMonitor(ctx, id, start, end.Add(-time.Nanosecond), investigationLimit+1)
		}
		if err != nil {
			return nil, fmt.Errorf("reading local observations: %w", err)
		}
		var lastID int64
		for _, row := range rows {
			if row.Time.Before(start) || !row.Time.Before(end) {
				continue
			}
			if len(out.Observations) == investigationLimit {
				out.Truncated = true
				break
			}
			lastID = row.ID
			obs := InvestigationObservation{Time: row.Time.UTC(), Status: strings.ToLower(row.Status.String())}
			if row.Ping > 0 {
				obs.Ping = new(row.Ping)
			}
			out.Observations = append(out.Observations, obs)
		}
		if out.Truncated && len(out.Observations) > 0 {
			out.NextBeforeTime = new(out.Observations[len(out.Observations)-1].Time)
			out.NextBeforeID = new(lastID)
		}
		if len(out.Observations) == 0 {
			out.Coverage.Gaps = append(out.Coverage.Gaps, "no_local_observations")
		}
		_, err = s.alerts.GetOpenByMonitorID(ctx, id)
		if err == nil || errors.Is(err, ports.ErrNotFound) {
			out.Current.OpenAlert = new(err == nil)
		} else {
			out.Coverage.Gaps = append(out.Coverage.Gaps, "alerts_unavailable")
		}
	}
	if active, err := s.maintenance.IsActive(ctx, id); err == nil {
		out.Current.MaintenanceActive = &active
	} else {
		out.Coverage.Gaps = append(out.Coverage.Gaps, "maintenance_unavailable")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	out.Coverage.Complete = len(out.Coverage.Gaps) == 0
	return out, nil
}

func (out *Investigation) addIntervals(intervals []domain.MonitorHealthInterval) {
	out.Truncated = len(intervals) > investigationLimit
	if out.Truncated {
		intervals = intervals[:investigationLimit]
	}
	cursor := out.Window.To
	missing := false
	for _, iv := range intervals {
		if iv.To.Before(cursor) || iv.Status == domain.StatusUnknown {
			missing = true
		}
		cursor = iv.From
		out.Observations = append(out.Observations, InvestigationObservation{
			Time: iv.From.UTC(), End: new(iv.To.UTC()), Status: strings.ToLower(iv.Status.String()),
		})
	}
	if missing || (!out.Truncated && cursor.After(out.Window.From)) {
		out.Coverage.Gaps = append(out.Coverage.Gaps, "policy_history_incomplete")
	}
}

func investigationWindow(from, to string, now time.Time) (time.Time, time.Time, error) {
	end := now
	var err error
	if to != "" {
		end, err = time.Parse(time.RFC3339Nano, to)
		if err != nil || end.After(now) {
			return time.Time{}, time.Time{}, domain.ErrValidation
		}
	}
	start := end.Add(-24 * time.Hour)
	if from != "" {
		start, err = time.Parse(time.RFC3339Nano, from)
	}
	if err != nil || !start.Before(end) || end.Sub(start) > 30*24*time.Hour || start.UTC().Year() < 1 {
		return time.Time{}, time.Time{}, domain.ErrValidation
	}
	return start.UTC(), end.UTC(), nil
}
