package repository

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

type monitorHealthStateModel struct {
	bun.BaseModel     `bun:"table:monitor_health_state,alias:hs"`
	MonitorID         int64     `bun:"monitor_id,pk"`
	HealthPolicy      string    `bun:"health_policy"`
	ProjectionVersion int64     `bun:"projection_version"`
	Status            int       `bun:"status"`
	Reason            string    `bun:"reason"`
	AssignedCount     int       `bun:"assigned_count"`
	UpCount           int       `bun:"up_count"`
	DownCount         int       `bun:"down_count"`
	PendingCount      int       `bun:"pending_count"`
	UnknownCount      int       `bun:"unknown_count"`
	MaintenanceCount  int       `bun:"maintenance_count"`
	PausedCount       int       `bun:"paused_count"`
	LastTransitionAt  time.Time `bun:"last_transition_at"`
	AsOf              time.Time `bun:"as_of"`
	UpdatedAt         time.Time `bun:"updated_at"`
}

type monitorHealthHistoryModel struct {
	bun.BaseModel     `bun:"table:monitor_health_history,alias:hh"`
	ID                int64      `bun:"id,pk,autoincrement"`
	MonitorID         int64      `bun:"monitor_id"`
	StartedAt         time.Time  `bun:"started_at"`
	EndedAt           *time.Time `bun:"ended_at"`
	Status            int        `bun:"status"`
	Reason            string     `bun:"reason"`
	Cause             string     `bun:"cause"`
	PolicyRevision    int64      `bun:"policy_revision"`
	HealthPolicy      string     `bun:"health_policy"`
	ProjectionVersion int64      `bun:"projection_version"`
	AssignedCount     int        `bun:"assigned_count"`
	UpCount           int        `bun:"up_count"`
	DownCount         int        `bun:"down_count"`
	PendingCount      int        `bun:"pending_count"`
	UnknownCount      int        `bun:"unknown_count"`
	MaintenanceCount  int        `bun:"maintenance_count"`
	PausedCount       int        `bun:"paused_count"`
}

type probeDirtyBucketModel struct {
	Revision      string `bun:"revision"`
	bun.BaseModel `bun:"table:probe_dirty_buckets,alias:dirty"`
	MonitorID     int64     `bun:"monitor_id,pk"`
	ProbeID       string    `bun:"probe_id,pk"`
	Resolution    string    `bun:"resolution,pk"`
	Bucket        time.Time `bun:"bucket,pk"`
}

var (
	_ ports.MonitorHealthProjectionRepository = (*RegionalCommitStore)(nil)
	_ ports.OverallStatusReader               = (*RegionalCommitStore)(nil)
)

func (m monitorHealthStateModel) state() domain.MonitorHealthState {
	return domain.MonitorHealthState{
		MonitorID: m.MonitorID, Policy: domain.HealthPolicy(m.HealthPolicy),
		ProjectionVersion: m.ProjectionVersion, Status: domain.Status(m.Status), Reason: m.Reason,
		Counts: domain.ProbeHealthCounts{
			Assigned: m.AssignedCount, Up: m.UpCount, Down: m.DownCount, Pending: m.PendingCount,
			Unknown: m.UnknownCount, Maintenance: m.MaintenanceCount, Paused: m.PausedCount,
		},
		LastTransitionAt: m.LastTransitionAt.UTC(), AsOf: m.AsOf.UTC(),
	}
}

func healthStateModel(state domain.MonitorHealthState, now time.Time) monitorHealthStateModel {
	return monitorHealthStateModel{
		MonitorID: state.MonitorID, HealthPolicy: string(state.Policy),
		ProjectionVersion: state.ProjectionVersion, Status: int(state.Status), Reason: state.Reason,
		AssignedCount: state.Counts.Assigned, UpCount: state.Counts.Up, DownCount: state.Counts.Down,
		PendingCount: state.Counts.Pending, UnknownCount: state.Counts.Unknown,
		MaintenanceCount: state.Counts.Maintenance, PausedCount: state.Counts.Paused,
		LastTransitionAt: state.LastTransitionAt.UTC(), AsOf: state.AsOf.UTC(), UpdatedAt: now,
	}
}

func (m monitorHealthHistoryModel) interval() domain.MonitorHealthInterval {
	out := domain.MonitorHealthInterval{
		From: m.StartedAt.UTC(), Status: domain.Status(m.Status), Reason: m.Reason, Cause: m.Cause,
		Policy: domain.HealthPolicy(m.HealthPolicy), PolicyRevision: m.PolicyRevision,
		Counts: domain.ProbeHealthCounts{
			Assigned: m.AssignedCount, Up: m.UpCount, Down: m.DownCount, Pending: m.PendingCount,
			Unknown: m.UnknownCount, Maintenance: m.MaintenanceCount, Paused: m.PausedCount,
		},
	}
	if m.EndedAt != nil {
		out.To = m.EndedAt.UTC()
	}
	return out
}

func healthHistoryModel(monitorID, version int64, interval domain.MonitorHealthInterval) monitorHealthHistoryModel {
	row := monitorHealthHistoryModel{
		MonitorID: monitorID, StartedAt: interval.From.UTC(), Status: int(interval.Status),
		Reason: interval.Reason, Cause: interval.Cause, PolicyRevision: interval.PolicyRevision,
		HealthPolicy: string(interval.Policy), ProjectionVersion: version,
		AssignedCount: interval.Counts.Assigned, UpCount: interval.Counts.Up, DownCount: interval.Counts.Down,
		PendingCount: interval.Counts.Pending, UnknownCount: interval.Counts.Unknown,
		MaintenanceCount: interval.Counts.Maintenance, PausedCount: interval.Counts.Paused,
	}
	if !interval.To.IsZero() {
		t := interval.To.UTC()
		row.EndedAt = &t
	}
	return row
}

func (m probeDirtyBucketModel) bucket() domain.DirtyBucket {
	return domain.DirtyBucket{Revision: m.Revision, MonitorID: m.MonitorID, ProbeID: m.ProbeID, Resolution: m.Resolution, Bucket: m.Bucket.UTC()}
}

// PutHealthState replaces the materialized current overall snapshot.
func (r *RegionalCommitStore) PutHealthState(ctx context.Context, state *domain.MonitorHealthState) error {
	if state == nil || state.MonitorID <= 0 || state.ProjectionVersion < 1 ||
		(state.Policy != domain.HealthPolicyAnyDown && state.Policy != domain.HealthPolicyAllDown) {
		return fmt.Errorf("health state: %w", domain.ErrValidation)
	}
	now := time.Now().UTC()
	row := healthStateModel(*state, now)
	existing := new(monitorHealthStateModel)
	err := r.db.NewSelect().Model(existing).Where("monitor_id = ?", state.MonitorID).Scan(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		_, err = r.db.NewInsert().Model(&row).Exec(ctx)
		return err
	}
	if err != nil {
		return fmt.Errorf("get health state: %w", err)
	}
	_, err = r.db.NewUpdate().Model(&row).Where("monitor_id = ?", state.MonitorID).Exec(ctx)
	return err
}

// ListProjectionVersions returns stored overall versions for the requested monitors.
func (r *RegionalCommitStore) ListProjectionVersions(ctx context.Context, monitorIDs []int64) (map[int64]int64, error) {
	out := make(map[int64]int64)
	for _, chunk := range chunkMonitorIDs(monitorIDs) {
		var rows []monitorHealthStateModel
		if err := r.db.NewSelect().Model(&rows).
			Column("monitor_id", "projection_version").
			Where("monitor_id IN (?)", bun.List(chunk)).
			Scan(ctx); err != nil {
			return nil, fmt.Errorf("list projection versions: %w", err)
		}
		for _, row := range rows {
			out[row.MonitorID] = row.ProjectionVersion
		}
	}
	return out, nil
}

// OverallStatuses implements ports.OverallStatusReader.
func (r *RegionalCommitStore) OverallStatuses(ctx context.Context, monitorIDs []int64) (map[int64]domain.Status, error) {
	out := make(map[int64]domain.Status)
	for _, chunk := range chunkMonitorIDs(monitorIDs) {
		var rows []struct {
			MonitorID int64         `bun:"monitor_id"`
			Status    domain.Status `bun:"status"`
		}
		if err := r.db.NewSelect().TableExpr("monitor_probe_assignments AS a").Distinct().
			ColumnExpr("a.monitor_id, COALESCE(h.status, ?) AS status", domain.StatusUnknown).
			Join("LEFT JOIN monitor_health_state AS h ON h.monitor_id = a.monitor_id").
			Where("a.monitor_id IN (?) AND a.active AND a.probe_id <> ?", bun.List(chunk), domain.LocalProbeID).
			Scan(ctx, &rows); err != nil {
			return nil, fmt.Errorf("list overall statuses: %w", err)
		}
		for _, row := range rows {
			out[row.MonitorID] = row.Status
		}
	}
	return out, nil
}

// GetHealthState returns the materialized current overall snapshot.
func (r *RegionalCommitStore) GetHealthState(ctx context.Context, monitorID int64) (*domain.MonitorHealthState, error) {
	m := new(monitorHealthStateModel)
	if err := r.db.NewSelect().Model(m).Where("monitor_id = ?", monitorID).Scan(ctx); err != nil {
		return nil, fmt.Errorf("get health state: %w", probeRegistryError(err))
	}
	state := m.state()
	return &state, nil
}

// ReplaceHealthHistory atomically replaces overall intervals overlapping [from, to).
func (r *RegionalCommitStore) ReplaceHealthHistory(ctx context.Context, monitorID int64, from, to time.Time, intervals []domain.MonitorHealthInterval) error {
	from, to = from.UTC(), to.UTC()
	if monitorID <= 0 || !from.Before(to) {
		return fmt.Errorf("health history window: %w", domain.ErrValidation)
	}
	return r.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		clipped := make([]domain.MonitorHealthInterval, 0, len(intervals))
		for _, interval := range intervals {
			if interval.From.Before(from) {
				interval.From = from
			}
			if interval.To.IsZero() || interval.To.After(to) {
				interval.To = to
			}
			if interval.From.Before(interval.To) {
				if interval.Cause == "" {
					interval.Cause = domain.HealthHistoryCauseAdministrative
				}
				clipped = append(clipped, interval)
			}
		}
		return replaceHistoryWindowTx(ctx, tx, monitorID, from, to, clipped)
	})
}

// ListHealthHistory returns overall intervals overlapping [from, to), clipped to the window.
func (r *RegionalCommitStore) ListHealthHistory(ctx context.Context, monitorID int64, from, to time.Time) ([]domain.MonitorHealthInterval, error) {
	from, to = from.UTC(), to.UTC()
	var rows []monitorHealthHistoryModel
	query, err := overlappingHistory(ctx, r.db, r.db.NewSelect().Model(&rows), monitorID, from, to)
	if err != nil {
		return nil, fmt.Errorf("list health history: %w", err)
	}
	if err := query.Order("started_at ASC", "id ASC").Scan(ctx); err != nil {
		return nil, fmt.Errorf("list health history: %w", err)
	}
	out := make([]domain.MonitorHealthInterval, 0, len(rows))
	for _, row := range rows {
		interval := row.interval()
		if interval.From.Before(from) {
			interval.From = from
		}
		if interval.To.IsZero() || interval.To.After(to) {
			interval.To = to
		}
		if interval.From.Before(interval.To) {
			out = append(out, interval)
		}
	}
	return out, nil
}

// ListHealthHistoryForMonitors returns the overall status over [from, to) for
// every requested monitor, ordered by start. Touching intervals with the same
// status are one interval that carries only From, To and Status. The first may
// start before the window.
func (r *RegionalCommitStore) ListHealthHistoryForMonitors(ctx context.Context, monitorIDs []int64, from, to time.Time) (map[int64][]domain.MonitorHealthInterval, error) {
	from, to = from.UTC(), to.UTC()
	out := make(map[int64][]domain.MonitorHealthInterval)
	if !from.Before(to) {
		return out, nil
	}
	for _, chunk := range chunkMonitorIDs(monitorIDs) {
		spans, err := readStatusSpans(ctx, r.db, chunk, from, to)
		if err != nil {
			return nil, fmt.Errorf("list health history: %w", err)
		}
		maps.Copy(out, spans)
	}
	return out, nil
}

func chunkMonitorIDs(ids []int64) [][]int64 {
	const size = 500
	seen := make(map[int64]struct{}, len(ids))
	clean := make([]int64, 0, len(ids))
	for _, id := range ids {
		if id <= 0 {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		clean = append(clean, id)
	}
	if len(clean) == 0 {
		return nil
	}
	out := make([][]int64, 0, (len(clean)+size-1)/size)
	for len(clean) > 0 {
		n := size
		if n > len(clean) {
			n = len(clean)
		}
		out = append(out, clean[:n])
		clean = clean[n:]
	}
	return out
}

// MarkDirty records work with a fresh identity whenever source evidence changes.
// A random revision prevents ABA when a consumed key is reinserted.
func (r *RegionalCommitStore) MarkDirty(ctx context.Context, buckets []domain.DirtyBucket) error {
	return r.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return markDirtyTx(ctx, tx, buckets)
	})
}

// ListDirty returns durable dirty buckets for one resolution, oldest bucket first.
func (r *RegionalCommitStore) ListDirty(ctx context.Context, resolution string, limit int) ([]domain.DirtyBucket, error) {
	if resolution == "" {
		return nil, fmt.Errorf("dirty resolution: %w", domain.ErrValidation)
	}
	var rows []probeDirtyBucketModel
	q := r.db.NewSelect().Model(&rows).
		Where("resolution = ?", resolution).
		Order("bucket ASC", "monitor_id ASC", "probe_id ASC")
	if limit > 0 {
		q = q.Limit(int64(limit))
	}
	if err := q.Scan(ctx); err != nil {
		return nil, fmt.Errorf("list dirty buckets: %w", err)
	}
	out := make([]domain.DirtyBucket, 0, len(rows))
	for _, row := range rows {
		out = append(out, row.bucket())
	}
	return out, nil
}

// ClearDirty removes processed dirty-bucket markers.
func (r *RegionalCommitStore) ClearDirty(ctx context.Context, buckets []domain.DirtyBucket) error {
	for _, bucket := range buckets {
		if bucket.Revision == "" {
			return domain.ErrValidation
		}
		if _, err := r.db.NewDelete().Model((*probeDirtyBucketModel)(nil)).
			Where("monitor_id = ? AND probe_id = ? AND resolution = ? AND bucket = ?",
				bucket.MonitorID, bucket.ProbeID, bucket.Resolution, bucket.Bucket.UTC()).
			Where("revision = ?", bucket.Revision).
			Exec(ctx); err != nil {
			return fmt.Errorf("clear dirty bucket: %w", err)
		}
	}
	return nil
}

// markDirtyTx marks every bucket in one statement. Each key is written once,
// in primary-key order, so concurrent writers lock shared buckets (overall
// buckets belong to the local registration) in the same order.
func markDirtyTx(ctx context.Context, tx bun.Tx, buckets []domain.DirtyBucket) error {
	rows := make([]probeDirtyBucketModel, 0, len(buckets))
	seen := make(map[probeDirtyBucketModel]bool, len(buckets))
	for _, bucket := range buckets {
		if bucket.MonitorID <= 0 || bucket.ProbeID == "" || bucket.Resolution == "" || bucket.Bucket.IsZero() {
			return fmt.Errorf("dirty bucket: %w", domain.ErrValidation)
		}
		if bucket.Resolution == domain.DirtyResolutionOverall {
			bucket.ProbeID = domain.LocalProbeID
		}
		key := probeDirtyBucketModel{MonitorID: bucket.MonitorID, ProbeID: bucket.ProbeID, Resolution: bucket.Resolution, Bucket: bucket.Bucket.UTC()}
		if seen[key] {
			continue
		}
		seen[key] = true
		token, err := uuid.NewRandom()
		if err != nil {
			return err
		}
		key.Revision = token.String()
		rows = append(rows, key)
	}
	if len(rows) == 0 {
		return nil
	}
	slices.SortFunc(rows, func(a, b probeDirtyBucketModel) int {
		return cmp.Or(cmp.Compare(a.MonitorID, b.MonitorID), strings.Compare(a.ProbeID, b.ProbeID), strings.Compare(a.Resolution, b.Resolution), a.Bucket.Compare(b.Bucket))
	})
	query := tx.NewInsert().Model(&rows)
	if tx.Dialect().Name() == dialect.MySQL {
		query = query.On("DUPLICATE KEY UPDATE").Set("revision = VALUES(revision)")
	} else {
		query = query.On("CONFLICT(monitor_id,probe_id,resolution,bucket) DO UPDATE").Set("revision = EXCLUDED.revision")
	}
	_, err := query.Exec(ctx)
	return err
}
