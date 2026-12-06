package mariadb

import (
	"context"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

// IncidentPage returns installation incidents in descending ID order.
func (r *IncidentRepo) IncidentPage(ctx context.Context, beforeID int64, limit int) ([]*domain.Incident, error) {
	return repository.ReadIncidentPage(ctx, r.db, beforeID, limit)
}

// MaintenancePage pages windows whose links intersect the specified monitor visibility.
func (r *MaintenanceRepo) MaintenancePage(ctx context.Context, all bool, ids []int64, afterID int64, limit int) ([]*domain.MaintenanceWindow, error) {
	return repository.ReadMaintenancePage(ctx, r.db, all, ids, afterID, limit)
}
