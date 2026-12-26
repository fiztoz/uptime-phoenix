package repository

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/uptrace/bun"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

// unusedConfigBatch limits how long a cleanup keeps others from writing. The hub's own
// configuration has up to three more rows for each monitor.
const unusedConfigBatch = 10

// DeleteUnused deletes stored configurations that were replaced before the given time and
// that nobody needs anymore, and returns how many. It keeps:
//   - the active configuration and every newer one,
//   - all configurations since the oldest unfinished alert was queued, because they show
//     whether its channel has changed,
//   - the configurations of open problems and of the hub's watch over the connection,
//   - all configurations that a probe may still send results for. A probe sends its results
//     in order, so its newest one shows how far it is. If that one is old, for example
//     because the probe is lost, the given time is moved back as far.
//
// Every replica may run this.
func (r *ProbeConfigStore) DeleteUnused(ctx context.Context, before time.Time) (int, error) {
	before = outboxTime(before)
	var active []probeActiveConfigModel
	if err := r.db.NewSelect().Model(&active).Scan(ctx); err != nil {
		return 0, fmt.Errorf("delete unused configurations: %w", err)
	}
	deleted := 0
	for _, config := range active {
		n, err := r.deleteUnused(ctx, config.ProbeID, before)
		deleted += n
		if err != nil {
			return deleted, fmt.Errorf("delete unused configurations: %w", err)
		}
	}
	return deleted, nil
}

func (r *ProbeConfigStore) deleteUnused(ctx context.Context, probeID string, before time.Time) (int, error) {
	needed, err := r.oldestNeeded(ctx, probeID, before)
	if err != nil || needed <= 1 {
		return 0, err
	}
	var open []int64
	if err := r.db.NewSelect().Table("probe_incidents").ColumnExpr("DISTINCT config_revision").
		Where("probe_id = ? AND status <> ?", probeID, domain.AlertStatusResolved).Scan(ctx, &open); err != nil {
		return 0, err
	}
	keep := append([]int64{0}, open...) // The list must not be empty.
	deleted := 0
	for {
		var revisions []int64
		if err := r.db.NewSelect().Model((*probeConfigModel)(nil)).Column("revision").
			Where("probe_id = ? AND revision < ? AND revision NOT IN (?)", probeID, needed, bun.List(keep)).
			Where("NOT EXISTS (SELECT 1 FROM probe_watchdog_state AS w WHERE w.probe_id = config.probe_id AND w.config_revision = config.revision)").
			OrderExpr("revision ASC").Limit(unusedConfigBatch).Scan(ctx, &revisions); err != nil {
			return deleted, err
		}
		if len(revisions) == 0 {
			return deleted, nil
		}
		// New work never refers to a revision this old, so nothing can happen in between.
		if err := runAuthorityTx(ctx, r.db, nil, func(ctx context.Context, tx bun.Tx) error {
			for _, table := range []string{"probe_delivery_preparation_requests", "probe_local_delivery_preparations", "probe_local_regional_applications", "probe_remote_regional_applications"} {
				if _, err := tx.NewDelete().Table(table).Where("probe_id = ? AND config_revision IN (?)", probeID, bun.List(revisions)).Exec(ctx); err != nil {
					return err
				}
			}
			for _, table := range []string{"probe_config_applied_receipts", "probe_config_snapshots"} {
				if _, err := tx.NewDelete().Table(table).Where("probe_id = ? AND revision IN (?)", probeID, bun.List(revisions)).Exec(ctx); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return deleted, err
		}
		deleted += len(revisions)
	}
}

// oldestNeeded returns the revision from which on every configuration must stay, or 0 if
// all of them must.
func (r *ProbeConfigStore) oldestNeeded(ctx context.Context, probeID string, before time.Time) (int64, error) {
	if probeID != domain.LocalProbeID {
		var newest probeObservationModel
		err := r.db.NewSelect().Model(&newest).Column("observed_at").
			Where("obs.stream_id = (SELECT c.stream_id FROM probe_connections AS c WHERE c.probe_id = ?)", probeID).
			OrderExpr("obs.seq DESC").Limit(1).Scan(ctx)
		if errors.Is(err, sql.ErrNoRows) {
			return 0, nil
		}
		if err != nil {
			return 0, err
		}
		if behind := time.Since(newest.ObservedAt); behind > 0 {
			before = outboxTime(before.Add(-behind))
		}
	}
	// The newest configuration that was already in use at that time. Older ones weren't.
	var needed sql.NullInt64
	if err := r.db.NewSelect().Model((*probeConfigAppliedReceiptModel)(nil)).ColumnExpr("MAX(revision)").
		Where("probe_id = ? AND created_at < ?", probeID, before).Scan(ctx, &needed); err != nil || !needed.Valid {
		return 0, err
	}
	// An alert of an assignment that has ended stays in the queue, but it is never sent.
	var queued struct{ Config, Notification sql.NullInt64 }
	if err := r.db.NewSelect().TableExpr("probe_delivery_intents AS intent").ColumnExpr("MIN(intent.config_revision) AS config, MIN(intent.notification_version) AS notification").
		Where("intent.probe_id = ? AND intent.status IN (?)", probeID, bun.List([]string{domain.DeliveryStatusPending, domain.DeliveryStatusLeased, domain.DeliveryStatusRetrying})).
		Where(`intent.event_kind = ? OR EXISTS (SELECT 1 FROM monitor_probe_assignments AS a
 WHERE a.monitor_id = intent.monitor_id AND a.probe_id = intent.probe_id AND a.generation = intent.assignment_generation AND a.active = ?)`, domain.DeliveryEventProbeConnection, true).Scan(ctx, &queued); err != nil {
		return 0, err
	}
	for _, revision := range []sql.NullInt64{queued.Config, queued.Notification} {
		if revision.Valid {
			needed.Int64 = min(needed.Int64, revision.Int64)
		}
	}
	return needed.Int64, nil
}
