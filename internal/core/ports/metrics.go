package ports

import (
	"context"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

// InsightsObserver records bounded stage timings and cache outcomes. Methods
// must be safe for concurrent calls; labels never include users or monitor IDs.
type InsightsObserver interface {
	ObserveInsightsStage(stage string, elapsed time.Duration)
	IncInsightsCache(outcome string)
}

// MonitorSample is the current state of one active monitor.
type MonitorSample struct {
	ID         int64
	Name, Type string
	Status     domain.Status
	LatencyMs  int  // 0 when the last check measured none
	CertDays   *int // nil when no certificate is known
}

// MonitorSampleReader returns one sample for each active monitor.
type MonitorSampleReader interface {
	MonitorSamples(ctx context.Context) ([]MonitorSample, error)
}

// CertificateDaysReader returns the days until the certificate of each monitor
// expires, as its last check saw them. Monitors without one are absent. A
// monitor checked from several regions reports the smallest value.
type CertificateDaysReader interface {
	CertificateDays(ctx context.Context, monitorIDs []int64) (map[int64]int, error)
}

// MetricsExporter defines the interface for exporting application metrics.
type MetricsExporter interface {
	// SetMonitorReader gives the source of the per-monitor metrics. It is read
	// on every scrape.
	SetMonitorReader(reader MonitorSampleReader)
	IncHeartbeat(monitorID int64, status string)
	IncNotificationSent(provider, status string)
	SetWSConnectionsActive(count float64)
	Handler() (any, error)
	Shutdown(ctx context.Context) error
}
