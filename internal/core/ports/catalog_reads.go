package ports

import (
	"context"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

// IncidentPageReader reads a bounded page of installation-wide incidents.
type IncidentPageReader interface {
	IncidentPage(ctx context.Context, beforeID int64, limit int) ([]*domain.Incident, error)
}

// MaintenancePageReader pages visible windows before schedule filtering. An empty scoped monitor set returns no windows.
type MaintenancePageReader interface {
	MaintenancePage(ctx context.Context, all bool, monitorIDs []int64, afterID int64, limit int) ([]*domain.MaintenanceWindow, error)
}
