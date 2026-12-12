package services

import (
	"context"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

// ListSummaries reads a limited, already visibility-filtered monitor page.
// Apply the status filter in storage so a page cannot hide later matches.
func (s *MonitorService) ListSummaries(ctx context.Context, f ports.MonitorFilter, status *domain.Status) ([]ports.MonitorSummary, error) {
	if f.Limit < 1 || f.Limit > 100 {
		return nil, domain.ErrValidation
	}
	reader, ok := s.repo.(ports.MonitorSummaryReader)
	if !ok {
		return nil, domain.ErrInternal
	}
	return reader.ListSummaries(ctx, f, status)
}

// RecentOverallIntervals reads bounded, projected policy evidence for the
// unqualified history stream. Local-only monitors use measured checks.
func (s *MonitorRegionalService) RecentOverallIntervals(ctx context.Context, userID, id int64, from, to time.Time, limit int) ([]domain.MonitorHealthInterval, bool, error) {
	if limit < 1 || limit > 500 || !from.Before(to) {
		return nil, false, domain.ErrValidation
	}
	if err := s.health.denyIfHidden(ctx, userID, id); err != nil {
		return nil, false, err
	}
	_, set, err := s.health.loadMonitorAssignments(ctx, id)
	if err != nil {
		return nil, false, err
	}
	return s.health.recentPolicyIntervals(ctx, id, set, from.UTC(), to.UTC(), limit)
}

// recentPolicyIntervals selects the evidence stream using the same assignment
// snapshot as the caller. Missing policy evidence never falls back to local rows.
func (s *MonitorHealthService) recentPolicyIntervals(ctx context.Context, id int64, set *domain.MonitorProbeAssignments, from, to time.Time, limit int) ([]domain.MonitorHealthInterval, bool, error) {
	for _, member := range set.Assignments {
		if member.ProbeID == domain.LocalProbeID {
			continue
		}
		reader, ok := s.projections.(ports.RecentPolicyHistoryReader)
		if !ok {
			return nil, false, domain.ErrInternal
		}
		rows, err := reader.RecentPolicyHistory(ctx, id, from.UTC(), to.UTC(), limit)
		return rows, true, err
	}
	return nil, false, nil
}
