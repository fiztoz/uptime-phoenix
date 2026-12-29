package repository

import (
	"context"
	"strings"
	"time"

	"github.com/uptrace/bun"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

// latestBatchChunk bounds how many monitor ids go into one UNION ALL statement.
//
// SQLite's default SQLITE_MAX_VARIABLE_NUMBER is 32766 on modern builds but 999
// on older ones, and MariaDB's max_allowed_packet caps a very long query too.
// Chunking keeps one round trip per 500 monitors instead of one per monitor: at
// 10,000 monitors that is 20 round trips rather than 10,000, which is the whole
// point of this file. Raising it buys little; lowering it is always safe.
const latestBatchChunk = 500

// latestProbeWindow bounds the FIRST pass of LatestHeartbeatsForMonitors.
//
// heartbeats is PARTITION BY RANGE (UNIX_TIMESTAMP(time)) monthly on MariaDB.
// An arm with NO time predicate cannot prune, so each monitor's LIMIT 1 probes
// the index in every monthly partition — with hundreds of monitors and a year
// of partitions that is what made the initial monitor.list take seconds (the
// dashboard sat on skeletons). Adding a recent lower bound lets the engine
// prune to the one or two partitions actually holding recent beats.
//
// 48h is generous: an ACTIVE monitor beats far more often than that. Monitors
// whose newest beat is older (paused long ago, deep maintenance window,
// scheduler stall) simply miss the first pass and are resolved by the
// unbounded second pass — same answer as before, just not on the hot path.
const latestProbeWindow = 48 * time.Hour

// latestHeartbeatSelect is one GetLatest. ORDER BY/LIMIT live on the inner
// query so they bind per monitor. The derived table is aliased: MariaDB
// rejects the un-aliased form (Error 1064 near UNION ALL). Outer parentheses
// around each UNION arm are a SQLite syntax error (`near "("`), so the arm
// stays an unparenthesized SELECT-from-subquery.
const heartbeatSelectCols = "id, monitor_id, status, time, msg, ping, duration, important, down_count, probe_id, stream_id, source_seq, assignment_generation, received_at, config_revision"

const latestHeartbeatSelect = `SELECT ` + heartbeatSelectCols + ` FROM (SELECT ` + heartbeatSelectCols + ` FROM heartbeats WHERE monitor_id = ? ORDER BY time DESC, id DESC LIMIT 1) AS latest_hb`

// latestRecentHeartbeatSelect is the partition-prunable variant: same shape as
// latestHeartbeatSelect plus a lower time bound, so MariaDB only probes the
// partitions that can hold rows >= the bound. Placeholders: monitor_id, then
// the inclusive lower bound.
const latestRecentHeartbeatSelect = `SELECT ` + heartbeatSelectCols + ` FROM (SELECT ` + heartbeatSelectCols + ` FROM heartbeats WHERE monitor_id = ? AND time >= ? ORDER BY time DESC, id DESC LIMIT 1) AS latest_hb`

// latestImportantBeforeSelect is one leading Insights transition: the newest
// important heartbeat strictly before the window, LIMIT 1 per monitor, so the
// query never loads more than one historical row per monitor.
const latestImportantBeforeSelect = `SELECT ` + heartbeatSelectCols + ` FROM (SELECT ` + heartbeatSelectCols + ` FROM heartbeats WHERE monitor_id = ? AND important = TRUE AND time < ? ORDER BY time DESC, id DESC LIMIT 1) AS latest_imp`

// importantProbeWindow bounds the FIRST pass of LatestImportantBeforeForMonitors
// for the same reason as latestProbeWindow. The planner looks into every index
// that fits, in every monthly partition that can match, for each monitor. With
// cold caches that took far longer than the read itself. Status changes are
// rarer than beats, so the window is a month and not two days.
const importantProbeWindow = 31 * 24 * time.Hour

// latestRecentImportantBeforeSelect is latestImportantBeforeSelect with a lower
// bound. Placeholders: monitor_id, the exclusive before bound, then the
// inclusive lower bound.
const latestRecentImportantBeforeSelect = `SELECT ` + heartbeatSelectCols + ` FROM (SELECT ` + heartbeatSelectCols + ` FROM heartbeats WHERE monitor_id = ? AND important = TRUE AND time < ? AND time >= ? ORDER BY time DESC, id DESC LIMIT 1) AS latest_imp`

// latestHeartbeatsUnionSQL builds n GetLatest SELECTs glued with UNION ALL.
func latestHeartbeatsUnionSQL(n int) string {
	return unionArms(n, latestHeartbeatSelect)
}

// latestRecentHeartbeatsUnionSQL builds n time-bounded SELECTs glued with
// UNION ALL (two placeholders per arm).
func latestRecentHeartbeatsUnionSQL(n int) string {
	return unionArms(n, latestRecentHeartbeatSelect)
}

func unionArms(n int, arm string) string {
	if n <= 0 {
		return ""
	}
	const sep = " UNION ALL "
	var b strings.Builder
	b.Grow(len(arm)*n + len(sep)*(n-1))
	for i := 0; i < n; i++ {
		if i > 0 {
			b.WriteString(sep)
		}
		b.WriteString(arm)
	}
	return b.String()
}

// LatestHeartbeatsForMonitors returns the newest heartbeat for each of the given
// monitor ids, in O(len(ids)/latestBatchChunk) queries rather than O(len(ids)).
//
// Both the SQLite and the MariaDB adapter delegate here so the two engines
// cannot drift. That matters more than the deduplication: the `time DESC,
// id DESC` ordering below is LOAD-BEARING on MariaDB, where heartbeats.time has
// only second precision and same-second rows otherwise come back in engine
// order. Reproducing GetLatest's tie-break exactly is what keeps a monitor that
// just went DOWN from reading back as PENDING (see the GetLatest doc comments).
//
// Each arm is `ORDER BY time DESC, id DESC LIMIT 1`, the same plan GetLatest
// uses on idx_hb_monitor_time. A window function over the full history was
// correct but scanned every monthly partition.
//
// Two-phase lookup: the first pass adds `time >= now-latestProbeWindow` so
// MariaDB prunes to recent partitions (the unbounded form probes EVERY monthly
// partition per arm, which is what made the WS monitor.list snapshot take
// seconds on busy installs). Monitors whose newest beat is older than the
// window — paused, long maintenance window, stalled scheduler — are then
// resolved by a second, unbounded pass over exactly those ids. The result is
// identical to the unbounded query; only the common case got cheaper.
//
// Monitors with no heartbeats are absent from the map; that is not an error.
func LatestHeartbeatsForMonitors(
	ctx context.Context,
	db *bun.DB,
	monitorIDs []int64,
) (map[int64]*domain.Heartbeat, error) {
	out := make(map[int64]*domain.Heartbeat, len(monitorIDs))
	if len(monitorIDs) == 0 {
		return out, nil
	}

	// Deduplicate so a caller passing repeats cannot inflate the query.
	seen := make(map[int64]bool, len(monitorIDs))
	ids := make([]int64, 0, len(monitorIDs))
	for _, id := range monitorIDs {
		if id <= 0 || seen[id] {
			continue
		}
		seen[id] = true
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		return out, nil
	}

	recentBound := time.Now().UTC().Add(-latestProbeWindow)
	if err := scanLatestUnion(ctx, db, ids, out, latestRecentHeartbeatsUnionSQL,
		func(chunk []int64) []any {
			args := make([]any, 0, len(chunk)*2)
			for _, id := range chunk {
				args = append(args, id, recentBound)
			}
			return args
		}); err != nil {
		return nil, err
	}

	// Second pass: monitors the recent window did not cover. Preserves the id
	// order so the unbounded chunks are deterministic.
	missing := make([]int64, 0)
	for _, id := range ids {
		if _, ok := out[id]; !ok {
			missing = append(missing, id)
		}
	}
	if len(missing) == 0 {
		return out, nil
	}
	if err := scanLatestUnion(ctx, db, missing, out, latestHeartbeatsUnionSQL,
		func(chunk []int64) []any {
			args := make([]any, len(chunk))
			for i, id := range chunk {
				args[i] = id
			}
			return args
		}); err != nil {
		return nil, err
	}
	return out, nil
}

// scanLatestUnion runs a UNION-ALL-of-LIMIT-1 statement in latestBatchChunk
// slices, building per-chunk arguments via argsFor.
func scanLatestUnion(
	ctx context.Context,
	db *bun.DB,
	ids []int64,
	out map[int64]*domain.Heartbeat,
	buildSQL func(int) string,
	argsFor func(chunk []int64) []any,
) error {
	for start := 0; start < len(ids); start += latestBatchChunk {
		end := start + latestBatchChunk
		if end > len(ids) {
			end = len(ids)
		}
		chunk := ids[start:end]

		var models []HeartbeatModel
		if err := db.NewRaw(buildSQL(len(chunk)), argsFor(chunk)...).Scan(ctx, &models); err != nil {
			return err
		}
		for i := range models {
			m := models[i]
			out[m.MonitorID] = m.ToDomain()
		}
	}
	return nil
}

// latestImportantBeforeUnionSQL builds n leading-transition SELECTs glued with
// UNION ALL. Each arm has two placeholders: monitor_id, then the exclusive
// before bound.
func latestImportantBeforeUnionSQL(n int) string {
	return unionArms(n, latestImportantBeforeSelect)
}

// latestRecentImportantBeforeUnionSQL builds the time-bounded variant (three
// placeholders per arm).
func latestRecentImportantBeforeUnionSQL(n int) string {
	return unionArms(n, latestRecentImportantBeforeSelect)
}

// LatestImportantBeforeForMonitors returns the newest important heartbeat
// strictly before `before` for each monitor, in O(len(ids)/latestBatchChunk)
// queries.
//
// Both adapters delegate here. Each arm is LIMIT 1 on
// idx_hb_monitor_important_time, so the query never loads the full important
// history per monitor. Monitors with no important heartbeat before the bound
// are absent from the map.
//
// Like LatestHeartbeatsForMonitors it looks at recent partitions first, and
// further back only for the monitors without a change there. The newest row
// inside the window is the newest row overall, so the answer is the same.
func LatestImportantBeforeForMonitors(
	ctx context.Context,
	db *bun.DB,
	monitorIDs []int64,
	before time.Time,
) (map[int64]*domain.Heartbeat, error) {
	out := make(map[int64]*domain.Heartbeat, len(monitorIDs))
	if len(monitorIDs) == 0 {
		return out, nil
	}

	bound := before.UTC()

	seen := make(map[int64]bool, len(monitorIDs))
	ids := make([]int64, 0, len(monitorIDs))
	for _, id := range monitorIDs {
		if id <= 0 || seen[id] {
			continue
		}
		seen[id] = true
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		return out, nil
	}

	recent := bound.Add(-importantProbeWindow)
	if err := scanLatestUnion(ctx, db, ids, out, latestRecentImportantBeforeUnionSQL,
		func(chunk []int64) []any {
			args := make([]any, 0, len(chunk)*3)
			for _, id := range chunk {
				args = append(args, id, bound, recent)
			}
			return args
		}); err != nil {
		return nil, err
	}

	missing := make([]int64, 0)
	for _, id := range ids {
		if _, ok := out[id]; !ok {
			missing = append(missing, id)
		}
	}
	if err := scanLatestUnion(ctx, db, missing, out, latestImportantBeforeUnionSQL,
		func(chunk []int64) []any {
			args := make([]any, 0, len(chunk)*2)
			for _, id := range chunk {
				args = append(args, id, recent)
			}
			return args
		}); err != nil {
		return nil, err
	}
	return out, nil
}

// RecentImportantHeartbeats returns the newest `limit` status changes in
// [from, to], newest first. Both adapters delegate here. The equality on
// monitor_id and important makes the whole read one short range of
// idx_hb_monitor_important_time. A limit <= 0 means no cap.
func RecentImportantHeartbeats(ctx context.Context, db bun.IDB, monitorID int64, from, to time.Time, limit int) ([]*domain.Heartbeat, error) {
	var models []*HeartbeatModel
	query := db.NewSelect().Model(&models).
		Where("monitor_id = ? AND important = ?", monitorID, true).
		Where("time >= ? AND time <= ?", from.UTC(), to.UTC()).
		OrderExpr("time DESC, id DESC")
	if limit > 0 {
		query = query.Limit(int64(limit))
	}
	if err := query.Scan(ctx); err != nil {
		return nil, err
	}
	out := make([]*domain.Heartbeat, len(models))
	for i, m := range models {
		out[i] = m.ToDomain()
	}
	return out, nil
}

// LastConfirmedHeartbeat returns the newest change to UP or DOWN before a heartbeat.
// Every change of the status is important, so the index on important skips the rows of
// a long maintenance window. The id excludes the heartbeat itself: on MariaDB its stored
// time is cut to the second and can be older than its real one.
func LastConfirmedHeartbeat(ctx context.Context, db bun.IDB, monitorID, beforeID int64, notAfter time.Time) (*domain.Heartbeat, error) {
	m := new(HeartbeatModel)
	if err := db.NewSelect().Model(m).
		Where("monitor_id = ? AND important = ?", monitorID, true).
		Where("status IN (?, ?)", int(domain.StatusDown), int(domain.StatusUp)).
		Where("id < ? AND time <= ?", beforeID, notAfter.UTC()).
		OrderExpr("time DESC, id DESC").Limit(1).Scan(ctx); err != nil {
		return nil, err
	}
	return m.ToDomain(), nil
}
