package services

import (
	"context"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

// MaxCatalogReadPage bounds a page of maintenance windows or status-page incidents.
const MaxCatalogReadPage = 100

// ReadIncidentPage applies the same administrator requirement as the installation-wide incidents API.
func (s *StatusPageService) ReadIncidentPage(ctx context.Context, access *AccessService, userID, beforeID int64, limit int) ([]*domain.Incident, error) {
	if access == nil {
		return nil, domain.ErrUnauthorized
	}
	allowed, err := access.IsAdmin(ctx, userID)
	if err != nil {
		return nil, err
	}
	if !allowed {
		return nil, domain.ErrUnauthorized
	}
	if beforeID < 0 || limit < 1 || limit > MaxCatalogReadPage {
		return nil, domain.ErrValidation
	}
	reader, ok := s.incidentRepo.(ports.IncidentPageReader)
	if !ok {
		return nil, domain.ErrInternal
	}
	return reader.IncidentPage(ctx, beforeID, limit)
}

// MaintenancePageFilter selects a bounded page. ActiveOnly and UpcomingHours are alternatives.
// The page cursor advances over visible windows even when a schedule filter excludes them.
type MaintenancePageFilter struct {
	AfterID       int64
	Limit         int
	ActiveOnly    bool
	UpcomingHours int
}

// ReadMaintenancePage checks current permissions before limiting and filtering visible windows.
func (s *MaintenanceService) ReadMaintenancePage(ctx context.Context, access *AccessService, userID int64, filter MaintenancePageFilter, now time.Time) ([]*domain.MaintenanceWindow, int64, error) {
	if access == nil {
		return nil, 0, domain.ErrUnauthorized
	}
	if filter.AfterID < 0 || filter.Limit < 1 || filter.Limit > MaxCatalogReadPage || filter.UpcomingHours < 0 || filter.UpcomingHours > 168 || (filter.ActiveOnly && filter.UpcomingHours > 0) {
		return nil, 0, domain.ErrValidation
	}
	all, ids, err := access.VisibleMonitorIDs(ctx, userID)
	if err != nil {
		return nil, 0, err
	}
	if !all {
		all, err = access.CanManageMaintenance(ctx, userID)
		if err != nil {
			return nil, 0, err
		}
	}
	reader, ok := s.repo.(ports.MaintenancePageReader)
	if !ok {
		return nil, 0, domain.ErrInternal
	}
	rows, err := reader.MaintenancePage(ctx, all, ids, filter.AfterID, filter.Limit+1)
	if err != nil {
		return nil, 0, err
	}
	var next int64
	if len(rows) > filter.Limit {
		rows = rows[:filter.Limit]
		next = rows[len(rows)-1].ID
	}
	out := make([]*domain.MaintenanceWindow, 0, len(rows))
	for _, mw := range rows {
		if s.matchesMaintenanceSchedule(mw, filter, now.UTC()) {
			out = append(out, mw)
		}
	}
	return out, next, nil
}

func (s *MaintenanceService) matchesMaintenanceSchedule(w *domain.MaintenanceWindow, filter MaintenancePageFilter, now time.Time) bool {
	if !filter.ActiveOnly && filter.UpcomingHours == 0 {
		return true
	}
	if !w.Active {
		return false
	}
	if filter.ActiveOnly {
		return s.windowActiveAt(w, now)
	}
	end := now.Add(time.Duration(filter.UpcomingHours) * time.Hour)
	switch w.Strategy {
	case "single":
		return w.StartDate.After(now) && !w.StartDate.After(end)
	case "cron":
		return s.cronEval != nil && s.cronEval.StartsWithin(w.CronExpr, now, end, locationForTimezone(w.Timezone))
	default:
		return false
	}
}
