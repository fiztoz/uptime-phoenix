package services

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

const (
	// maxEvidenceWindow is the widest window that is always reconstructed from
	// raw samples. Wider ones read the stored status: a month of samples for one
	// monitor is spread over most of the table and took minutes to read.
	maxEvidenceWindow = 24 * time.Hour
	// maxEvidenceRead bounds one raw read, which fails on too many samples. The
	// parts of a longer window reconstruct to the same intervals as the whole.
	maxEvidenceRead = 7 * 24 * time.Hour
	// evidenceJoin is how close two raw reads must be to become one. Reading the
	// settled time between them costs less than another round of queries.
	evidenceJoin = time.Hour
)

// statusHistory answers what the overall status was, for callers that do not
// need the evidence behind it. Stored intervals carry only From, To and Status;
// describeChanges explains them. Time that is not stored yet, or is queued for
// recomputation, still comes from raw samples.
func (s *MonitorHealthService) statusHistory(ctx context.Context, monitorID int64, from, to, now time.Time) (*domain.MonitorHealthHistory, error) {
	from, to, now = from.UTC(), to.UTC(), now.UTC()
	if to.After(now) {
		to = now
	}
	reader, ok := s.regional.(ports.StatusTimelineReader)
	if !ok || to.Sub(from) <= maxEvidenceWindow {
		return s.reconstruct(ctx, monitorID, from, to, now)
	}
	monitor, set, freshFor, err := s.loadMonitorEvidence(ctx, monitorID)
	if err != nil {
		return nil, err
	}
	// A legacy set has no stored history. A paused monitor is reconstructed as
	// paused throughout, which its stored history does not say.
	if set.Revision == 0 || !monitor.Active {
		return s.reconstruct(ctx, monitorID, from, to, now)
	}
	timeline, err := reader.ReadStatusTimeline(ctx, monitorID, from, to, freshFor)
	if err != nil {
		return nil, fmt.Errorf("load stored status: %w", err)
	}
	intervals := timeline.Spans
	for _, window := range evidenceWindows(timeline.Missing) {
		part, err := s.reconstruct(ctx, monitorID, window.From, window.To, now)
		if err != nil {
			return nil, err
		}
		intervals = append(cutIntervals(intervals, window), part.Intervals...)
	}
	slices.SortFunc(intervals, func(a, b domain.MonitorHealthInterval) int { return a.From.Compare(b.From) })
	out := &domain.MonitorHealthHistory{MonitorID: monitorID, From: from, To: to}
	for _, interval := range intervals {
		addIntervalDuration(&out.Durations, interval)
		if n := len(out.Intervals); n > 0 && out.Intervals[n-1].Status == interval.Status && out.Intervals[n-1].To.Equal(interval.From) {
			out.Intervals[n-1].To = interval.To
			continue
		}
		out.Intervals = append(out.Intervals, interval)
	}
	return out, nil
}

// evidenceWindows joins windows that are close together and splits long ones.
func evidenceWindows(missing []ports.TimeWindow) []ports.TimeWindow {
	var joined []ports.TimeWindow
	for _, window := range missing {
		if n := len(joined); n > 0 && window.From.Sub(joined[n-1].To) <= evidenceJoin {
			joined[n-1].To = window.To
			continue
		}
		joined = append(joined, window)
	}
	var out []ports.TimeWindow
	for _, window := range joined {
		for window.To.Sub(window.From) > maxEvidenceRead {
			middle := window.From.Add(maxEvidenceRead)
			out = append(out, ports.TimeWindow{From: window.From, To: middle})
			window.From = middle
		}
		out = append(out, window)
	}
	return out
}

// cutIntervals removes window from intervals and keeps the time on both sides.
func cutIntervals(intervals []domain.MonitorHealthInterval, window ports.TimeWindow) []domain.MonitorHealthInterval {
	out := make([]domain.MonitorHealthInterval, 0, len(intervals)+1)
	for _, interval := range intervals {
		if !interval.From.Before(window.To) || !interval.To.After(window.From) {
			out = append(out, interval)
			continue
		}
		if interval.From.Before(window.From) {
			left := interval
			left.To = window.From
			out = append(out, left)
		}
		if interval.To.After(window.To) {
			right := interval
			right.From = window.To
			out = append(out, right)
		}
	}
	return out
}

// OverallStatusHistory is OverallHistory for callers that need only the status:
// Intervals say what the status was and when. Rows are the newest limit status
// changes, oldest first, each with its reason and failing regions. A limit of
// zero leaves them out.
func (s *MonitorRegionalService) OverallStatusHistory(ctx context.Context, userID, monitorID int64, from, to time.Time, limit int) (*OverallHistoryResult, error) {
	from, to, localOnly, err := s.overallWindow(ctx, userID, monitorID, from, to)
	if err != nil {
		return nil, err
	}
	if localOnly {
		return &OverallHistoryResult{LocalOnly: true}, nil
	}
	if !from.Before(to) {
		return &OverallHistoryResult{Rows: []OverallHistoryRow{}}, nil
	}
	history, err := s.health.statusHistory(ctx, monitorID, from, to, to)
	if err != nil {
		return nil, err
	}
	changes := make([]domain.MonitorHealthInterval, 0, min(limit, len(history.Intervals)))
	for i := len(history.Intervals) - 1; i >= 0 && len(changes) < limit; i-- {
		if i == 0 || history.Intervals[i].Status != history.Intervals[i-1].Status {
			changes = append(changes, history.Intervals[i])
		}
	}
	slices.Reverse(changes)
	if err := s.describeChanges(ctx, monitorID, changes, to); err != nil {
		return nil, err
	}
	rows := make([]OverallHistoryRow, 0, len(changes))
	names := make(map[string]string)
	for _, change := range changes {
		rows = append(rows, OverallHistoryRow{
			From: change.From, Status: change.Status, Reason: change.Reason,
			Important: true, Failing: s.failingRegions(ctx, change.Failing, names),
		})
	}
	return &OverallHistoryResult{Rows: rows, Intervals: history.Intervals}, nil
}

// describeChanges fills in the reason and failing regions of the changes that
// came from stored status, which has neither. Changes are ordered by start.
func (s *MonitorRegionalService) describeChanges(ctx context.Context, monitorID int64, changes []domain.MonitorHealthInterval, now time.Time) error {
	// Reconstructed intervals always name the policy they were judged by.
	var windows []ports.TimeWindow
	for _, change := range changes {
		if change.Policy == "" {
			end := change.From.Add(time.Minute)
			if end.After(change.To) {
				end = change.To
			}
			windows = append(windows, ports.TimeWindow{From: change.From, To: end})
		}
	}
	var evidence []domain.MonitorHealthInterval
	for _, window := range evidenceWindows(windows) {
		part, err := s.health.reconstruct(ctx, monitorID, window.From, window.To, now)
		if err != nil {
			return err
		}
		evidence = append(evidence, part.Intervals...)
	}
	for i := range changes {
		change := &changes[i]
		if change.Policy != "" {
			continue
		}
		at, found := slices.BinarySearchFunc(evidence, change.From, func(interval domain.MonitorHealthInterval, start time.Time) int {
			switch {
			case !interval.To.After(start):
				return -1
			case interval.From.After(start):
				return 1
			}
			return 0
		})
		// A sample that arrived since the status was stored can change it. Show
		// the stored status without a reason rather than with another's reason.
		if found && evidence[at].Status == change.Status {
			change.Reason, change.Failing = evidence[at].Reason, evidence[at].Failing
		}
	}
	return nil
}
