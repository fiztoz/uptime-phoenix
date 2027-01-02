package repository

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/uptrace/bun"
)

// oldCheckBatch is how many rows one statement deletes, so that checks can be saved in
// between.
const oldCheckBatch = 1000

// DeleteOldChecks deletes what the checks of all monitors left before the day of the given
// time: the observations of every region, the hub's own included, and the statistics per
// minute. It returns how many rows. The statistics per hour and day, the health history and
// the incidents stay. Every replica may run this.
//
// Two things keep the remaining history right. The last observation of every stream before
// that day stays, because it tells the status at the start of the day. And a monitor whose
// older history still has to be calculated waits until that is done.
func (r *RegionalCommitStore) DeleteOldChecks(ctx context.Context, before time.Time) (int, error) {
	// Hours are added up from whole minutes, so delete whole days.
	before = before.UTC().Truncate(24 * time.Hour)
	var monitors []int64
	if err := r.db.NewSelect().Table("monitors").Column("id").Order("id").Scan(ctx, &monitors); err != nil {
		return 0, fmt.Errorf("delete old checks: %w", err)
	}
	deleted := 0
	var failed error
	for _, monitorID := range monitors {
		n, err := r.deleteOldChecksOf(ctx, monitorID, before)
		deleted += n
		if err != nil {
			failed = errors.Join(failed, fmt.Errorf("delete old checks of monitor %d: %w", monitorID, err))
		}
		if ctx.Err() != nil {
			break
		}
	}
	return deleted, failed
}

func (r *RegionalCommitStore) deleteOldChecksOf(ctx context.Context, monitorID int64, before time.Time) (int, error) {
	if waiting, err := r.hasOldHistoryWork(ctx, monitorID, before); err != nil || waiting {
		return 0, err
	}
	var probes []string
	if err := r.db.NewSelect().Table("monitor_probe_assignment_history").ColumnExpr("DISTINCT probe_id").
		Where("monitor_id = ?", monitorID).Order("probe_id").Scan(ctx, &probes); err != nil {
		return 0, err
	}
	var generations []int64
	if err := r.db.NewSelect().Table("monitor_probe_assignment_history").ColumnExpr("DISTINCT generation").
		Where("monitor_id = ?", monitorID).Order("generation").Scan(ctx, &generations); err != nil {
		return 0, err
	}
	last, err := readHistorySeeds(ctx, r.db, monitorID, probes, generations, before)
	if err != nil {
		return 0, err
	}
	deleted := 0
	for _, seed := range last {
		n, err := r.deleteInBatches(ctx, "probe_observations", func(q *bun.SelectQuery) *bun.SelectQuery {
			return q.Where("monitor_id = ? AND probe_id = ? AND assignment_generation = ? AND stream_id = ?", monitorID, seed.ProbeID, seed.AssignmentGeneration, seed.StreamID).
				Where("observed_at < ? AND id <> ?", before, seed.ID).Order("observed_at")
		})
		deleted += n
		if err != nil {
			return deleted, err
		}
	}
	n, err := r.deleteInBatches(ctx, "heartbeat_1m", func(q *bun.SelectQuery) *bun.SelectQuery {
		return q.Where("monitor_id = ? AND bucket < ?", monitorID, before).Order("bucket")
	})
	return deleted + n, err
}

// hasOldHistoryWork tells whether history from before the given time still has to be
// calculated. That needs the checks.
func (r *RegionalCommitStore) hasOldHistoryWork(ctx context.Context, monitorID int64, before time.Time) (bool, error) {
	for _, work := range []*bun.SelectQuery{
		r.db.NewSelect().Table("probe_dirty_buckets").Where("monitor_id = ? AND bucket < ?", monitorID, before),
		r.db.NewSelect().Table("probe_history_ranges").Where("monitor_id = ? AND cursor_at < ?", monitorID, before),
		r.db.NewSelect().Table("probe_telemetry_gaps").Where("recompute_pending = ? AND observed_from < ?", true, before).
			Where("probe_id IN (SELECT probe_id FROM monitor_probe_assignment_history WHERE monitor_id = ?)", monitorID),
	} {
		if found, err := work.Exists(ctx); err != nil || found {
			return found, err
		}
	}
	return false, nil
}

func (r *RegionalCommitStore) deleteInBatches(ctx context.Context, table string, old func(*bun.SelectQuery) *bun.SelectQuery) (int, error) {
	deleted := 0
	for {
		var ids []int64
		if err := old(r.db.NewSelect().Table(table).Column("id")).Limit(oldCheckBatch).Scan(ctx, &ids); err != nil || len(ids) == 0 {
			return deleted, err
		}
		result, err := r.db.NewDelete().Table(table).Where("id IN (?)", bun.List(ids)).Exec(ctx)
		if err != nil {
			return deleted, err
		}
		n, err := result.RowsAffected()
		deleted += int(n)
		if err != nil || len(ids) < oldCheckBatch {
			return deleted, err
		}
	}
}
