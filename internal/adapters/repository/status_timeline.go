package repository

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/uptrace/bun"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

var _ ports.StatusTimelineReader = (*RegionalCommitStore)(nil)

// lastHistoryStart returns when the last interval that starts by at starts.
// Intervals of one monitor never overlap, so no earlier one can reach past at.
// Every read of a window needs this lower bound: no index leads with ended_at,
// so without it the read covers the monitor's whole history.
func lastHistoryStart(ctx context.Context, db bun.IDB, monitorID int64, at time.Time) (time.Time, bool, error) {
	var start time.Time
	err := db.NewSelect().Model((*monitorHealthHistoryModel)(nil)).Column("started_at").
		Where("monitor_id = ? AND started_at <= ?", monitorID, at.UTC()).
		Order("started_at DESC", "id DESC").Limit(1).Scan(ctx, &start)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, false, nil
	}
	return start.UTC(), err == nil, err
}

// overlappingHistory limits q to the monitor's intervals that overlap [from, to).
func overlappingHistory(ctx context.Context, db bun.IDB, q *bun.SelectQuery, monitorID int64, from, to time.Time) (*bun.SelectQuery, error) {
	q = q.Where("monitor_id = ? AND started_at < ? AND (ended_at IS NULL OR ended_at > ?)", monitorID, to.UTC(), from.UTC())
	first, ok, err := lastHistoryStart(ctx, db, monitorID, from)
	if err != nil {
		return nil, err
	}
	if ok {
		q = q.Where("started_at >= ?", first)
	}
	return q, nil
}

// readStatusSpans returns the stored status over [from, to) for each monitor.
// Touching intervals with the same status come back as one span, so a stable
// month is one span and not 43,200 rows. Spans carry only From, To and Status,
// which one index covers, and are not clipped to the window.
func readStatusSpans(ctx context.Context, db bun.IDB, monitorIDs []int64, from, to time.Time) (map[int64][]domain.MonitorHealthInterval, error) {
	out := make(map[int64][]domain.MonitorHealthInterval)
	// Only the last interval that starts before the window can reach into it.
	// MariaDB finds it with one seek per monitor in this form, but read every
	// earlier entry when MAX was in a subquery that depended on the monitor.
	leading := db.NewSelect().Table("monitor_health_history").Column("monitor_id", "started_at", "ended_at", "status").
		Join("JOIN (?) AS last_before ON last_before.id = monitor_health_history.monitor_id AND last_before.at = monitor_health_history.started_at",
			db.NewSelect().Table("monitor_health_history").ColumnExpr("monitor_id AS id, MAX(started_at) AS at").
				Where("monitor_id IN (?) AND started_at < ?", bun.List(monitorIDs), from).Group("monitor_id")).
		Where("ended_at IS NULL OR ended_at > ?", from)
	inside := db.NewSelect().Table("monitor_health_history").Column("monitor_id", "started_at", "ended_at", "status").
		Where("monitor_id IN (?) AND started_at >= ? AND started_at < ?", bun.List(monitorIDs), from, to).
		Order("monitor_id ASC", "started_at ASC")
	for _, q := range []*bun.SelectQuery{leading, inside} {
		if err := appendStatusSpans(ctx, q, out); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// appendStatusSpans merges while it reads: a month of all monitors is millions
// of rows, but only as many spans as there were status changes.
func appendStatusSpans(ctx context.Context, q *bun.SelectQuery, out map[int64][]domain.MonitorHealthInterval) (err error) {
	rows, err := q.Rows(ctx)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	for rows.Next() {
		var monitorID int64
		var start, end bun.NullTime
		var status int
		if err := rows.Scan(&monitorID, &start, &end, &status); err != nil {
			return err
		}
		span := domain.MonitorHealthInterval{From: start.UTC(), Status: domain.Status(status)}
		if !end.IsZero() {
			span.To = end.UTC()
		}
		spans := out[monitorID]
		if n := len(spans); n > 0 && spans[n-1].Status == span.Status && spans[n-1].To.Equal(span.From) {
			spans[n-1].To = span.To
			continue
		}
		out[monitorID] = append(spans, span)
	}
	return rows.Err()
}

// ReadStatusTimeline returns the stored status over [from, to), and the parts of
// the window where the stored rows are absent or waiting to be recomputed.
func (r *RegionalCommitStore) ReadStatusTimeline(ctx context.Context, monitorID int64, from, to time.Time, freshFor time.Duration) (ports.StatusTimeline, error) {
	from, to = from.UTC(), to.UTC()
	if monitorID <= 0 || from.IsZero() || !from.Before(to) || freshFor < 0 {
		return ports.StatusTimeline{}, domain.ErrValidation
	}
	var spans []domain.MonitorHealthInterval
	var stale []ports.TimeWindow
	// Rows and queue must come from one snapshot: a minute that is recomputed
	// between the two reads would otherwise count as settled with its old status.
	err := r.db.RunInTx(ctx, historyTxOptions(r.db), func(ctx context.Context, tx bun.Tx) error {
		byMonitor, err := readStatusSpans(ctx, tx, []int64{monitorID}, from, to)
		if err != nil {
			return err
		}
		spans = byMonitor[monitorID]
		stale, err = readStaleHistory(ctx, tx, monitorID, from, to, freshFor)
		return err
	})
	if err != nil {
		return ports.StatusTimeline{}, fmt.Errorf("read status timeline: %w", err)
	}
	return settledTimeline(spans, stale, from, to), nil
}

// readStaleHistory returns the windows whose stored status may still change,
// ordered by start.
func readStaleHistory(ctx context.Context, tx bun.Tx, monitorID int64, from, to time.Time, freshFor time.Duration) ([]ports.TimeWindow, error) {
	// A sample stays valid for freshFor, and a queued minute queues the next one
	// only when it is processed. So each also covers the minutes after it.
	reach := freshFor + time.Minute
	var buckets []time.Time
	if err := tx.NewSelect().Table("probe_dirty_buckets").ColumnExpr("DISTINCT bucket").
		Where("monitor_id = ? AND resolution IN (?)", monitorID, bun.List([]string{domain.DirtyResolutionOverall, domain.DirtyResolution1m})).
		Where("bucket > ? AND bucket < ?", from.Add(-reach), to).Scan(ctx, &buckets); err != nil {
		return nil, err
	}
	stale := make([]ports.TimeWindow, 0, len(buckets))
	for _, bucket := range buckets {
		stale = append(stale, ports.TimeWindow{From: bucket.UTC(), To: bucket.UTC().Add(reach)})
	}
	var ranges []probeHistoryRangeModel
	if err := tx.NewSelect().Model(&ranges).Where("monitor_id = ? AND cursor_at < ?", monitorID, to).Scan(ctx); err != nil {
		return nil, err
	}
	for _, row := range ranges {
		stale = append(stale, ports.TimeWindow{From: row.CursorAt.UTC(), To: row.ObservedThrough.UTC().Add(reach)})
	}
	// Which of its monitors a pending gap has already reached is not worth
	// decoding here: the whole gap counts until it is done.
	var gaps []replayGapModel
	if err := tx.NewSelect().Model(&gaps).Where("recompute_pending = ? AND observed_from < ?", true, to).
		Where("probe_id IN (SELECT probe_id FROM monitor_probe_assignment_history WHERE monitor_id = ?)", monitorID).Scan(ctx); err != nil {
		return nil, err
	}
	for _, gap := range gaps {
		stale = append(stale, ports.TimeWindow{From: gap.ObservedFrom.UTC().Truncate(time.Minute), To: gap.ObservedThrough.UTC().Add(reach)})
	}
	slices.SortFunc(stale, func(a, b ports.TimeWindow) int { return a.From.Compare(b.From) })
	return stale, nil
}

// settledTimeline cuts the stale windows out of spans. What no remaining span
// covers is missing. Both inputs are ordered by start.
func settledTimeline(spans []domain.MonitorHealthInterval, stale []ports.TimeWindow, from, to time.Time) ports.StatusTimeline {
	var out ports.StatusTimeline
	covered := from
	keep := func(status domain.Status, start, end time.Time) {
		if !start.Before(end) {
			return
		}
		if covered.Before(start) {
			out.Missing = append(out.Missing, ports.TimeWindow{From: covered, To: start})
		}
		out.Spans = append(out.Spans, domain.MonitorHealthInterval{From: start, To: end, Status: status})
		covered = end
	}
	// Stale windows overlap each other, so join them first.
	joined := make([]ports.TimeWindow, 0, len(stale))
	for _, window := range stale {
		if n := len(joined); n > 0 && !window.From.After(joined[n-1].To) {
			if window.To.After(joined[n-1].To) {
				joined[n-1].To = window.To
			}
			continue
		}
		joined = append(joined, window)
	}
	next := 0
	for _, span := range spans {
		start, end := span.From, span.To
		if start.Before(covered) {
			start = covered
		}
		if end.IsZero() || end.After(to) {
			end = to
		}
		for next < len(joined) && !joined[next].To.After(start) {
			next++
		}
		for i := next; i < len(joined) && joined[i].From.Before(end); i++ {
			keep(span.Status, start, joined[i].From)
			if joined[i].To.After(start) {
				start = joined[i].To
			}
		}
		keep(span.Status, start, end)
	}
	if covered.Before(to) {
		out.Missing = append(out.Missing, ports.TimeWindow{From: covered, To: to})
	}
	return out
}
