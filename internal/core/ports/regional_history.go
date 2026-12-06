package ports

import (
	"context"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

// RegionalObservationReader supplies ordered history and chart aggregates for
// one monitor/probe pair. Both reads use the inclusive UTC observation window
// and persisted evidence only.
type RegionalObservationReader interface {
	ListObservations(ctx context.Context, monitorID int64, probeID string, from, to time.Time) ([]domain.RegionalObservation, error)
	// AggregateRegionalChart returns at most one latency row per bucket and
	// the newest limit status runs, in chronological order.
	AggregateRegionalChart(ctx context.Context, monitorID int64, probeID string, from, to time.Time, bucket time.Duration, limit int) ([]LatencyBucket, []StatusRun, error)
}

// AssignmentHistoryReader reports which probes were assigned to a monitor over
// a window. It exists so history reads can prove a monitor/probe relationship
// for probes that were unassigned after their observations were recorded.
type AssignmentHistoryReader interface {
	ListHistory(ctx context.Context, monitorID int64, from, to time.Time) ([]domain.AssignmentInterval, error)
}
