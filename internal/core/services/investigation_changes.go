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

// downPeriods returns when the investigated monitor was down in its window,
// and whether a part of the window was not examined.
func (s *InvestigationService) downPeriods(ctx context.Context, evidence *Investigation) ([]span, bool, error) {
	if evidence.Scope != "local" || len(evidence.Observations) == 0 {
		return downSpans(evidence.Observations), evidence.Truncated, nil
	}
	from := evidence.Window.From
	changes, more, ok, err := s.statusChanges(ctx, evidence.MonitorID, from, evidence.Window.To)
	if err != nil {
		return nil, false, err
	}
	if !ok {
		return downSpans(evidence.Observations), evidence.Truncated, nil
	}
	// A status holds until the next change, but not past the newest check: a
	// monitor that was paused while it was down has no later evidence.
	end := evidence.Observations[0].Time.Add(time.Second)
	var out []span
	hold := func(status domain.Status, start time.Time) {
		if status == domain.StatusDown && end.After(start) {
			out = append(out, span{from: start, to: end})
		}
		end = start
	}
	for _, change := range changes {
		hold(change.Status, change.Time.UTC())
	}
	if more {
		return out, true, nil
	}
	// The status at the start of the window comes from the change before it.
	before, err := s.heartbeats.(ports.HeartbeatImportantReader).
		ListRecentImportantByMonitor(ctx, evidence.MonitorID, firstHeartbeat, from.Add(-time.Nanosecond), 1)
	if err != nil {
		return nil, false, fmt.Errorf("reading the status before the window: %w", err)
	}
	if len(before) > 0 {
		hold(before[0].Status, from)
	}
	return out, false, nil
}
