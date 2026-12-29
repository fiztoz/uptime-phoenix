package ports

import (
	"context"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

// MonitorSummary is a minimal list row with the last recorded health state.
type MonitorSummary struct {
	ID         int64
	Name, Type string
	GroupID    *int64
	Active     bool
	Status     domain.Status
}
type MonitorSummaryReader interface {
	ListSummaries(context.Context, MonitorFilter, *domain.Status) ([]MonitorSummary, error)
	// CountSummaries uses the same visibility, policy status and filters as
	// ListSummaries, but ignores Limit and returns every matching row.
	CountSummaries(context.Context, MonitorFilter, *domain.Status) (int64, error)
}
type HeartbeatCounts struct {
	Total, Up, Maintenance, PingCount, PingSum int64
}
type HeartbeatCountReader interface {
	HeartbeatCounts(context.Context, int64, time.Time, time.Time) (HeartbeatCounts, error)
}

// RecentPolicyHistoryReader reads the newest periods of one overall status,
// newest first. The last argument limits periods, not stored rows. Periods
// carry only From, To and Status.
type RecentPolicyHistoryReader interface {
	RecentPolicyHistory(context.Context, int64, time.Time, time.Time, int) ([]domain.MonitorHealthInterval, error)
}
