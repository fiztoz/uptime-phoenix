package repository

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/uptrace/bun"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

func monitorSummaryQuery(db *bun.DB, f ports.MonitorFilter) *bun.SelectQuery {
	q := db.NewSelect().TableExpr("monitors AS m").Column("m.id", "m.name", "m.type", "m.group_id", "m.active").
		ColumnExpr(`CASE WHEN EXISTS(SELECT 1 FROM monitor_probe_assignments a WHERE a.monitor_id=m.id AND a.active AND a.probe_id<>?)
            THEN COALESCE((SELECT h.status FROM monitor_health_state h WHERE h.monitor_id=m.id), ?)
            ELSE COALESCE((SELECT b.status FROM heartbeats b WHERE b.monitor_id=m.id ORDER BY b.time DESC,b.id DESC LIMIT 1), ?) END AS status`, domain.LocalProbeID, domain.StatusUnknown, domain.StatusUnknown)
	if f.RestrictToIDs {
		q = q.Where("m.id IN (?)", bun.List(f.MonitorIDs))
	}
	if f.Search != "" {
		q = q.Where("m.name LIKE ?", "%"+f.Search+"%")
	}
	if f.Type != "" {
		q = q.Where("m.type = ?", f.Type)
	}
	if f.GroupID != nil {
		q = q.Where("m.group_id = ?", *f.GroupID)
	}
	if f.TagName != "" {
		q = q.Where("EXISTS(SELECT 1 FROM monitor_tags mt JOIN tags t ON t.id=mt.tag_id WHERE mt.monitor_id=m.id AND t.name=?)", f.TagName)
	}
	if f.Active != nil {
		q = q.Where("m.active = ?", *f.Active)
	}
	return q
}

func filteredMonitorSummaries(db *bun.DB, f ports.MonitorFilter, status *domain.Status) *bun.SelectQuery {
	out := db.NewSelect().TableExpr("(?) AS summary", monitorSummaryQuery(db, f))
	if status != nil {
		out = out.Where("active AND status=?", *status)
	}
	return out
}

// ListMonitorSummaries applies all filters before the result limit. A
// multi-probe monitor uses its policy projection. Only a local monitor
// falls back to its newest local check.
func ListMonitorSummaries(ctx context.Context, db *bun.DB, f ports.MonitorFilter, status *domain.Status) ([]ports.MonitorSummary, error) {
	if f.RestrictToIDs && len(f.MonitorIDs) == 0 {
		return []ports.MonitorSummary{}, nil
	}
	var rows []ports.MonitorSummary
	err := filteredMonitorSummaries(db, f, status).Order("name ASC", "id ASC").Limit(int64(f.Limit)).Scan(ctx, &rows)
	return rows, err
}

// CountMonitorSummaries applies the same filters without the page limit.
func CountMonitorSummaries(ctx context.Context, db *bun.DB, f ports.MonitorFilter, status *domain.Status) (int64, error) {
	if f.RestrictToIDs && len(f.MonitorIDs) == 0 {
		return 0, nil
	}
	return filteredMonitorSummaries(db, f, status).Count(ctx)
}

// CountHeartbeats supplies the same counts as the service's raw fallback,
// without materializing a monitor's entire 30-day observation history.
func CountHeartbeats(ctx context.Context, db *bun.DB, id int64, from, to time.Time) (ports.HeartbeatCounts, error) {
	var c ports.HeartbeatCounts
	err := db.NewSelect().Table("heartbeats").
		ColumnExpr(`COUNT(*) AS total, COUNT(CASE WHEN status=? THEN 1 END) AS up, COUNT(CASE WHEN status=? THEN 1 END) AS maintenance,
        COUNT(CASE WHEN ping>0 THEN 1 END) AS ping_count, COALESCE(SUM(CASE WHEN ping>0 THEN ping ELSE 0 END),0) AS ping_sum`, domain.StatusUp, domain.StatusMaintenance).
		Where("monitor_id=? AND time>=? AND time<=?", id, from.UTC(), to.UTC()).Scan(ctx, &c)
	return c, err
}

// RecentPolicyHistory returns the newest limit periods of one overall status
// that overlap [from, to), newest first and clipped to the window. History is
// stored minute by minute, so a limit on rows covered under two hours.
func (r *RegionalCommitStore) RecentPolicyHistory(ctx context.Context, id int64, from, to time.Time, limit int) ([]domain.MonitorHealthInterval, error) {
	from, to = from.UTC(), to.UTC()
	var spans []domain.MonitorHealthInterval
	// A minute that is replaced between the two reads would leave a hole.
	err := r.db.RunInTx(ctx, historyTxOptions(r.db), func(ctx context.Context, tx bun.Tx) error {
		byMonitor, err := readStatusSpans(ctx, tx, []int64{id}, from, to)
		spans = byMonitor[id]
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("read recent status: %w", err)
	}
	spans = spans[max(0, len(spans)-limit):]
	slices.Reverse(spans)
	for i := range spans {
		if spans[i].From.Before(from) {
			spans[i].From = from
		}
		if spans[i].To.IsZero() || spans[i].To.After(to) {
			spans[i].To = to
		}
	}
	return spans, nil
}
