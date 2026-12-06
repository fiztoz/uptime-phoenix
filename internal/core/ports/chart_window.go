package ports

import (
	"context"
	"time"
)

// ChartWindow contains the retained evidence in an absolute, half-open UTC
// window. Coverage includes healthy and zero-latency samples. Empty bounds
// indicate that storage had no evidence in the requested interval.
type ChartWindow struct {
	Buckets         []LatencyBucket
	Runs            []StatusRun
	FirstAt, LastAt *time.Time
	RunsTruncated   bool
}

type AbsoluteHeartbeatChartReader interface {
	AbsoluteHeartbeatChart(context.Context, int64, time.Time, time.Time, time.Duration, int) (ChartWindow, error)
}

type AbsoluteRegionalChartReader interface {
	AbsoluteRegionalChart(context.Context, int64, string, time.Time, time.Time, time.Duration, int) (ChartWindow, error)
}

type AbsoluteOverallChartReader interface {
	AbsoluteOverallChart(context.Context, int64, time.Time, time.Time, int) (ChartWindow, error)
}
