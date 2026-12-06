package repository

import (
	"context"

	"github.com/uptrace/bun"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

// ReadIncidentPage reads a stable descending ID page without fetching unbounded incident bodies.
func ReadIncidentPage(ctx context.Context, db *bun.DB, beforeID int64, limit int) ([]*domain.Incident, error) {
	var rows []IncidentModel
	q := db.NewSelect().Model(&rows).Column("id", "status_page_id", "title", "active", "created_at").Order("id DESC").Limit(int64(limit))
	if beforeID > 0 {
		q = q.Where("id < ?", beforeID)
	}
	if err := q.Scan(ctx); err != nil {
		return nil, err
	}
	out := make([]*domain.Incident, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.ToDomain())
	}
	return out, nil
}

// ReadMaintenancePage checks visibility in SQL before applying a bounded ID page.
func ReadMaintenancePage(ctx context.Context, db *bun.DB, all bool, monitorIDs []int64, afterID int64, limit int) ([]*domain.MaintenanceWindow, error) {
	if !all && len(monitorIDs) == 0 {
		return []*domain.MaintenanceWindow{}, nil
	}
	var rows []MaintenanceWindowModel
	q := db.NewSelect().Model(&rows).Column("id", "title", "active", "strategy", "start_date", "end_date", "cron_expr", "duration", "timezone").Where("id > ?", afterID).Order("id ASC").Limit(int64(limit))
	if !all {
		q = q.Where("id IN (SELECT maintenance_window_id FROM maintenance_window_monitors WHERE monitor_id IN (?))", bun.List(monitorIDs))
	}
	if err := q.Scan(ctx); err != nil {
		return nil, err
	}
	out := make([]*domain.MaintenanceWindow, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.ToDomain())
	}
	return out, nil
}
