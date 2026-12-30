package services

import (
	"context"
	"fmt"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

// firstHeartbeat is before any stored heartbeat and valid on every engine.
var firstHeartbeat = time.Date(1970, 1, 2, 0, 0, 0, 0, time.UTC)

// statusChanges returns the newest status changes of a local monitor in
// [from, to), newest first, and whether there are more. A day has 1440 checks
// at the default interval, but only a few changes. ok is false when the
// heartbeat store cannot select them.
func (s *InvestigationService) statusChanges(ctx context.Context, id int64, from, to time.Time) (rows []*domain.Heartbeat, more, ok bool, err error) {
	reader, ok := s.heartbeats.(ports.HeartbeatImportantReader)
	if !ok {
		return nil, false, false, nil
	}
	rows, err = reader.ListRecentImportantByMonitor(ctx, id, from, to.Add(-time.Nanosecond), investigationLimit+1)
	if err != nil {
		return nil, false, true, fmt.Errorf("reading status changes: %w", err)
	}
	if len(rows) > investigationLimit {
		return rows[:investigationLimit], true, true, nil
	}
	return rows, false, true, nil
}

// leadingChecks is how far back the newest check before a window is looked for
// first. Without a bound the database looks into every month of history.
const leadingChecks = 48 * time.Hour

// statusBefore returns the check that tells a local monitor's status at the
// start of a window, or nil when it had none.
func (s *InvestigationService) statusBefore(ctx context.Context, id int64, from time.Time) (*domain.Heartbeat, error) {
	last := from.Add(-time.Nanosecond)
	rows, err := s.heartbeats.ListRecentByMonitor(ctx, id, from.Add(-leadingChecks), last, 1)
	if err == nil && len(rows) == 0 {
		rows, _, _, err = s.statusChanges(ctx, id, firstHeartbeat, from)
	}
	if err != nil {
		return nil, fmt.Errorf("reading the status before the window: %w", err)
	}
	if len(rows) == 0 {
		return nil, nil
	}
	return rows[0], nil
}

// downPeriods returns when a monitor was down in [from, to), and whether a part
// of the window was not examined. The caller has checked that it is visible.
func (s *InvestigationService) downPeriods(ctx context.Context, id int64, from, to time.Time) ([]span, bool, error) {
	_, set, err := s.health.loadMonitorAssignments(ctx, id)
	if err != nil {
		return nil, false, err
	}
	intervals, overall, err := s.health.recentPolicyIntervals(ctx, id, set, from, to, investigationLimit+1)
	if err != nil {
		return nil, false, fmt.Errorf("reading policy observations: %w", err)
	}
	if overall {
		evidence := &Investigation{}
		evidence.addIntervals(intervals)
		return downSpans(evidence.Observations), evidence.Truncated, nil
	}
	changes, more, ok, err := s.statusChanges(ctx, id, from, to)
	if err != nil {
		return nil, false, err
	}
	if !ok {
		return nil, false, domain.ErrInternal
	}
	if !more {
		before, err := s.statusBefore(ctx, id, from)
		if err != nil {
			return nil, false, err
		}
		if before != nil {
			changes = append(changes, &domain.Heartbeat{Status: before.Status, Time: from})
		}
	}
	if len(changes) == 0 {
		return nil, more, nil
	}
	// A status holds until the next change, but not past the newest check: a
	// monitor that was paused while it was down has no later evidence.
	end := changes[0].Time
	if changes[0].Status == domain.StatusDown {
		newest, err := s.heartbeats.ListRecentByMonitor(ctx, id, from, to.Add(-time.Nanosecond), 1)
		if err != nil {
			return nil, false, fmt.Errorf("reading the newest check: %w", err)
		}
		if len(newest) > 0 {
			end = newest[0].Time.Add(time.Second)
		}
	}
	var out []span
	for _, change := range changes {
		if change.Status == domain.StatusDown && end.After(change.Time) {
			out = append(out, span{from: change.Time.UTC(), to: end.UTC()})
		}
		end = change.Time
	}
	return out, more, nil
}
