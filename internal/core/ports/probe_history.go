package ports

import (
	"context"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

// ProbeHistoryProjector computes a window without database or provider I/O.
// It may be called again after a serialization retry.
type ProbeHistoryProjector interface {
	HistoryFreshness(domain.Monitor) (time.Duration, error)
	ProjectHistory(context.Context, domain.ProbeHistoryWork) (domain.ProbeHistoryProjection, error)
}

// ProbeHistoryWorkRepository owns bounded gap expansion and closed-window work.
// Evidence read, result writes and work consumption must share a transaction
// that serializes against source re-marking. Provider I/O is never permitted.
type ProbeHistoryWorkRepository interface {
	ProcessHistoryWork(context.Context, time.Time, int, ProbeHistoryProjector) (int, error)
}

// ProbeHistoryReadRepository supplies a coherent bounded historical window,
// including sequence-leading seeds that predate ordinary freshness lookback.
type ProbeHistoryReadRepository interface {
	ReadHistoryEvidence(context.Context, int64, time.Time, time.Time, ProbeHistoryProjector) (domain.OverallHistoryInput, error)
}

// TimeWindow is a half-open UTC window [From, To).
type TimeWindow struct{ From, To time.Time }

// StatusTimeline is a monitor's stored overall status over one window. Spans
// carry only From, To and Status. Spans and Missing are each ordered by start;
// together they cover the window without overlapping.
type StatusTimeline struct {
	Spans   []domain.MonitorHealthInterval
	Missing []TimeWindow
}

// StatusTimelineReader reads stored overall status without the evidence behind
// it. Parts that are absent, or queued for recomputation, are Missing: only the
// evidence can answer for them. The duration is how long one sample stays valid.
type StatusTimelineReader interface {
	ReadStatusTimeline(ctx context.Context, monitorID int64, from, to time.Time, freshFor time.Duration) (StatusTimeline, error)
}
