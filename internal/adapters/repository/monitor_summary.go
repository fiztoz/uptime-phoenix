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

// ListMonitorSummaries applies all filters before the result limit; no limit
// returns every match. A multi-probe monitor uses its policy projection. Only a
// local monitor falls back to its newest local check.
func ListMonitorSummaries(ctx context.Context, db *bun.DB, f ports.MonitorFilter, status *domain.Status) ([]ports.MonitorSummary, error) {
	if f.RestrictToIDs && len(f.MonitorIDs) == 0 {
		return []ports.MonitorSummary{}, nil
	}
	if status != nil {
		f.Active = new(true)
	}
	q := db.NewSelect().TableExpr("monitors AS m").Column("m.id", "m.name", "m.type", "m.group_id", "m.active").Order("m.name ASC", "m.id ASC")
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
	if status == nil && f.Limit > 0 {
		q = q.Limit(int64(f.Limit))
	}
	var rows []ports.MonitorSummary
	if err := q.Scan(ctx, &rows); err != nil {
		return nil, err
	}
	if err := fillSummaryStatus(ctx, db, rows); err != nil {
		return nil, err
	}
	if status == nil {
		return rows, nil
	}
	rows = slices.DeleteFunc(rows, func(m ports.MonitorSummary) bool { return m.Status != *status })
	if f.Limit > 0 && len(rows) > f.Limit {
		rows = rows[:f.Limit]
	}
	return rows, nil
}

// fillSummaryStatus reads the current status of many monitors at once. Finding
// the newest check inside the monitor query made MariaDB sort the whole history
// of every monitor.
func fillSummaryStatus(ctx context.Context, db *bun.DB, rows []ports.MonitorSummary) error {
	ids := make([]int64, 0, len(rows))
	for _, m := range rows {
		ids = append(ids, m.ID)
	}
	overall, err := (&RegionalCommitStore{db: db}).OverallStatuses(ctx, ids)
	if err != nil {
		return err
	}
	local := slices.DeleteFunc(ids, func(id int64) bool { _, ok := overall[id]; return ok })
	latest, err := LatestHeartbeatsForMonitors(ctx, db, local)
	if err != nil {
		return fmt.Errorf("list newest checks: %w", err)
	}
	for i := range rows {
		rows[i].Status = domain.StatusUnknown
		if status, ok := overall[rows[i].ID]; ok {
			rows[i].Status = status
		} else if beat := latest[rows[i].ID]; beat != nil {
			rows[i].Status = beat.Status
		}
	}
	return nil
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
