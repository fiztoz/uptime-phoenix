package services

import (
	"context"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

const MaxAbsoluteChartWindow = 30 * 24 * time.Hour

func validAbsoluteChart(from, to time.Time) bool {
	return !from.IsZero() && from.Before(to) && to.Sub(from) <= MaxAbsoluteChartWindow
}

func absoluteChartData(window ports.ChartWindow, err error) (ChartData, error) {
	if err != nil {
		return ChartData{}, err
	}
	data := chartWithRuns(chartLatencyBuckets(window.Buckets), window.Runs)
	data.Coverage = &ChartCoverage{FirstAt: window.FirstAt, LastAt: window.LastAt, RunsTruncated: window.RunsTruncated}
	return data, nil
}

func (s *HeartbeatService) AbsoluteChart(ctx context.Context, monitorID int64, from, to time.Time, width time.Duration, limit int) (ChartData, error) {
	if !validAbsoluteChart(from, to) || width < time.Second || width%time.Second != 0 || limit <= 0 {
		return ChartData{}, domain.ErrValidation
	}
	reader, ok := s.heartbeats.(ports.AbsoluteHeartbeatChartReader)
	if !ok {
		return ChartData{}, domain.ErrInternal
	}
	return absoluteChartData(reader.AbsoluteHeartbeatChart(ctx, monitorID, from.UTC(), to.UTC(), width, limit))
}

func (s *MonitorRegionalService) AbsoluteRegionalChart(ctx context.Context, userID, monitorID int64, probeID string, from, to time.Time, width time.Duration, limit int) (ChartData, error) {
	if !validAbsoluteChart(from, to) || width < time.Second || width%time.Second != 0 || limit <= 0 {
		return ChartData{}, domain.ErrValidation
	}
	from, to = from.UTC(), to.UTC()
	if err := s.authorizeHistory(ctx, userID, monitorID, probeID, from, to); err != nil {
		return ChartData{}, err
	}
	reader, ok := s.obs.(ports.AbsoluteRegionalChartReader)
	if !ok {
		return ChartData{}, domain.ErrInternal
	}
	return absoluteChartData(reader.AbsoluteRegionalChart(ctx, monitorID, probeID, from, to, width, limit))
}

// AbsoluteOverallChart returns nil for a local-only monitor. For policy
// health, its coverage reflects the retained projection's actual intervals.
func (s *MonitorRegionalService) AbsoluteOverallChart(ctx context.Context, userID, monitorID int64, from, to time.Time, limit int) (*ChartData, error) {
	if !validAbsoluteChart(from, to) || limit <= 0 {
		return nil, domain.ErrValidation
	}
	if s == nil || s.health == nil {
		return nil, domain.ErrInternal
	}
	_, localOnly, err := s.historyScope(ctx, userID, monitorID)
	if err != nil {
		return nil, err
	}
	// A probe removed today may have contributed policy evidence in this
	// historical window. Keep that history separate from local measured pings.
	if localOnly && s.assignHist != nil {
		intervals, err := s.assignHist.ListHistory(ctx, monitorID, from.UTC(), to.UTC())
		if err != nil {
			return nil, err
		}
		for _, interval := range intervals {
			if interval.ProbeID != domain.LocalProbeID && interval.From.Before(to) && (interval.To.IsZero() || from.Before(interval.To)) {
				localOnly = false
				break
			}
		}
	}
	if localOnly {
		return nil, nil
	}
	reader, ok := s.health.projections.(ports.AbsoluteOverallChartReader)
	if !ok {
		return nil, domain.ErrInternal
	}
	data, err := absoluteChartData(reader.AbsoluteOverallChart(ctx, monitorID, from.UTC(), to.UTC(), limit))
	if err != nil {
		return nil, err
	}
	return &data, nil
}
