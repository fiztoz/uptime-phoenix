package services

import (
	"context"
	"fmt"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

// HealthSummary counts visible monitors by current state. Paused is independent
// of the last recorded status, matching the monitor list. Unknown is not up.
type HealthSummary struct {
	AsOf        time.Time `json:"as_of"`
	Total       int64     `json:"total"`
	Paused      int64     `json:"paused"`
	Up          int64     `json:"up"`
	Down        int64     `json:"down"`
	Pending     int64     `json:"pending"`
	Maintenance int64     `json:"maintenance"`
	Unknown     int64     `json:"unknown"`
}

// HealthSummaryService reuses the visibility-filtered summary query.
type HealthSummaryService struct {
	access    *AccessService
	summaries ports.MonitorSummaryReader
}

// NewHealthSummaryService creates a fleet read over the existing summary reader.
func NewHealthSummaryService(access *AccessService, summaries ports.MonitorSummaryReader) *HealthSummaryService {
	return &HealthSummaryService{access: access, summaries: summaries}
}

// Summarize returns the caller's current fleet. It ignores page limits and
// does not start checks or reveal hidden monitor names.
func (s *HealthSummaryService) Summarize(ctx context.Context, userID int64, now time.Time) (*HealthSummary, error) {
	if userID < 1 || s.access == nil || s.summaries == nil {
		return nil, domain.ErrValidation
	}
	ctx = WithLiveAccess(ctx)
	all, ids, err := s.access.VisibleMonitorIDs(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("resolving visible monitors: %w", err)
	}
	filter := ports.MonitorFilter{RestrictToIDs: !all}
	if !all {
		filter.MonitorIDs = ids
		if len(ids) == 0 {
			return &HealthSummary{AsOf: now.UTC()}, nil
		}
	}
	out := &HealthSummary{AsOf: now.UTC()}
	out.Total, err = s.summaries.CountSummaries(ctx, filter, nil)
	if err != nil {
		return nil, fmt.Errorf("counting visible monitors: %w", err)
	}
	paused := false
	pausedFilter := filter
	pausedFilter.Active = &paused
	out.Paused, err = s.summaries.CountSummaries(ctx, pausedFilter, nil)
	if err != nil {
		return nil, fmt.Errorf("counting paused monitors: %w", err)
	}
	for status, field := range map[domain.Status]*int64{
		domain.StatusUp: &out.Up, domain.StatusDown: &out.Down, domain.StatusPending: &out.Pending,
		domain.StatusMaintenance: &out.Maintenance, domain.StatusUnknown: &out.Unknown,
	} {
		*field, err = s.summaries.CountSummaries(ctx, filter, &status)
		if err != nil {
			return nil, fmt.Errorf("counting monitor status: %w", err)
		}
	}
	if out.Up+out.Down+out.Pending+out.Maintenance+out.Unknown+out.Paused != out.Total {
		return nil, fmt.Errorf("health summary counts do not cover the visible fleet")
	}
	return out, nil
}
