package repository

import (
	"context"
	"time"

	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

// Round each comparison bound up to the column's precision so that an
// indexed comparison implements [from,to) even for sub-tick input.
func ceilChartTime(t time.Time, precision time.Duration) time.Time {
	t = t.UTC()
	floor := t.Truncate(precision)
	if floor.Equal(t) {
		return t
	}
	return floor.Add(precision)
}

// AbsoluteMeasuredChart reads all aggregates from one snapshot. The empty
// probe selects local heartbeat history. A named probe uses its own index.
func AbsoluteMeasuredChart(ctx context.Context, db *bun.DB, monitorID int64, probe string, from, to time.Time, width time.Duration, limit int) (ports.ChartWindow, error) {
	var result ports.ChartWindow
	err := db.RunInTx(ctx, historyTxOptions(db), func(ctx context.Context, tx bun.Tx) error {
		samples := tx.NewSelect().Column("id", "status", "ping")
		if probe == "" {
			precision := time.Microsecond
			if tx.Dialect().Name() == dialect.MySQL {
				precision = time.Second // heartbeats.time is a TIMESTAMP(0)
			}
			samples = samples.Table("heartbeats").Column("time").Where("monitor_id = ? AND time >= ? AND time < ?", monitorID, ceilChartTime(from, precision), ceilChartTime(to, precision))
		} else {
			samples = samples.Table("probe_observations").ColumnExpr("observed_at AS time").Where("monitor_id = ? AND probe_id = ? AND observed_at >= ? AND observed_at < ?", monitorID, probe, ceilChartTime(from, time.Microsecond), ceilChartTime(to, time.Microsecond))
		}
		if err := chartCoverage(ctx, tx, samples, "time", "time", &result); err != nil || result.FirstAt == nil {
			return err
		}
		key := MariaDBChartBucketKey(width)
		if tx.Dialect().Name() == dialect.SQLite {
			key = regionalSQLiteChartKey(width)
		}
		var err error
		result.Buckets, err = listChartBuckets(ctx, tx, samples, key, width)
		if err != nil {
			return err
		}
		result.Runs, err = listChartRuns(ctx, tx, samples, limit+1)
		return err
	})
	if err != nil {
		return ports.ChartWindow{}, err
	}
	if len(result.Buckets) > 0 && result.Buckets[0].Start.Before(from) {
		result.Buckets[0].Start = from.UTC()
	}
	limitChartRuns(&result, limit)
	return result, nil
}

func (r *RegionalCommitStore) AbsoluteRegionalChart(ctx context.Context, monitorID int64, probe string, from, to time.Time, width time.Duration, limit int) (ports.ChartWindow, error) {
	return AbsoluteMeasuredChart(ctx, r.db, monitorID, probe, from, to, width, limit)
}

func chartCoverage(ctx context.Context, tx bun.Tx, rows *bun.SelectQuery, start, end string, result *ports.ChartWindow) error {
	var bounds struct {
		FirstAt *time.Time
		LastAt  *time.Time
	}
	err := tx.NewSelect().TableExpr("(?) AS evidence", rows).
		ColumnExpr("MIN(?) AS first_at, MAX(?) AS last_at", bun.Ident(start), bun.Ident(end)).Scan(ctx, &bounds)
	result.FirstAt, result.LastAt = bounds.FirstAt, bounds.LastAt
	return err
}

func limitChartRuns(result *ports.ChartWindow, limit int) {
	if len(result.Runs) > limit {
		result.RunsTruncated = true
		result.Runs = result.Runs[len(result.Runs)-limit:]
	}
}

// AbsoluteOverallChart summarizes already projected policy intervals instead
// of loading all raw observations to reconstruct an arbitrarily old window.
func (r *RegionalCommitStore) AbsoluteOverallChart(ctx context.Context, monitorID int64, from, to time.Time, limit int) (ports.ChartWindow, error) {
	var result ports.ChartWindow
	err := r.db.RunInTx(ctx, historyTxOptions(r.db), func(ctx context.Context, tx bun.Tx) error {
		fromDB, toDB := from.UTC().Truncate(time.Microsecond), ceilChartTime(to, time.Microsecond)
		rows := tx.NewSelect().Table("monitor_health_history").Column("id", "status").
			ColumnExpr("CASE WHEN started_at < ? THEN ? ELSE started_at END AS first_at", fromDB, fromDB).
			ColumnExpr("CASE WHEN ended_at IS NULL OR ended_at > ? THEN ? ELSE ended_at END AS last_at", toDB, toDB).
			Where("monitor_id = ? AND started_at < ? AND (ended_at IS NULL OR ended_at > ?)", monitorID, toDB, fromDB)
		if err := chartCoverage(ctx, tx, rows, "first_at", "last_at", &result); err != nil || result.FirstAt == nil {
			return err
		}
		// Adjacent projected minutes of the same class form one run. A
		// break in coverage always starts a new run, even for the same status.
		const query = `WITH evidence AS (
			SELECT id, first_at, last_at, CASE WHEN status IN (?, ?) THEN ? WHEN status = ? THEN ? ELSE 0 END AS kind FROM (?) AS clipped
		), previous AS (
			SELECT *, LAG(kind) OVER (ORDER BY first_at,id) AS prior_kind, LAG(last_at) OVER (ORDER BY first_at,id) AS prior_end FROM evidence
		), islands AS (
			SELECT *, SUM(CASE WHEN kind = prior_kind AND first_at = prior_end THEN 0 ELSE 1 END) OVER (ORDER BY first_at,id) AS grp FROM previous
		)
		SELECT kind, MIN(first_at) AS start_time, MAX(last_at) AS end_time FROM islands
		WHERE kind <> 0 GROUP BY kind,grp ORDER BY MIN(first_at) DESC, grp DESC LIMIT ?`
		var runs []statusRunRow
		if err := tx.NewRaw(query, int(domain.StatusDown), int(domain.StatusPending), int(ports.StatusRunDowntime), int(domain.StatusUnknown), int(ports.StatusRunUnknown), rows, limit+1).Scan(ctx, &runs); err != nil {
			return err
		}
		for i := len(runs) - 1; i >= 0; i-- {
			result.Runs = append(result.Runs, ports.StatusRun{Kind: ports.StatusRunKind(runs[i].Kind), Start: runs[i].StartTime.UTC(), End: runs[i].EndTime.UTC()})
		}
		return nil
	})
	if err != nil {
		return ports.ChartWindow{}, err
	}
	// Comparisons use representable SQL bounds. Return exact RFC3339Nano
	// endpoints when an interval extends across a fractional boundary.
	if result.FirstAt != nil && result.FirstAt.Before(from) {
		bound := from.UTC()
		result.FirstAt = &bound
	}
	if result.LastAt != nil && result.LastAt.After(to) {
		bound := to.UTC()
		result.LastAt = &bound
	}
	for i := range result.Runs {
		if result.Runs[i].Start.Before(from) {
			result.Runs[i].Start = from.UTC()
		}
		if result.Runs[i].End.After(to) {
			result.Runs[i].End = to.UTC()
		}
	}
	limitChartRuns(&result, limit)
	return result, nil
}
