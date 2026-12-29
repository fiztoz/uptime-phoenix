package services

import (
	"context"
	"fmt"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

// healthChangeLimit is the most monitors one fleet read examines.
const healthChangeLimit = 100

// HealthChange is one visible monitor's evidence since the requested instant.
type HealthChange struct {
	MonitorID        int64  `json:"monitor_id"`
	Scope            string `json:"scope"`
	Paused           bool   `json:"paused"`
	Observations     int    `json:"observations"`
	CoverageComplete bool   `json:"coverage_complete"`
	Truncated        bool   `json:"truncated"`
}

// HealthChanges lists visible monitors with evidence in a bounded window.
type HealthChanges struct {
	AsOf      time.Time      `json:"as_of"`
	Since     time.Time      `json:"since"`
	Changes   []HealthChange `json:"changes"`
	Truncated bool           `json:"truncated"`
}

// Changes returns visible monitors with evidence since the requested UTC instant.
// It never includes hidden monitors and does not treat missing evidence as healthy.
// It examines at most 100 monitors and says when there are more.
func (s *InvestigationService) Changes(ctx context.Context, access *AccessService, userID int64, since string, now time.Time) (*HealthChanges, error) {
	start, end, err := investigationWindow(since, "", now.UTC())
	if err != nil || since == "" {
		return nil, domain.ErrValidation
	}
	if access == nil {
		return nil, domain.ErrValidation
	}
	ids, more, err := s.scanMonitorIDs(ctx, access, userID)
	if err != nil {
		return nil, err
	}
	out := &HealthChanges{AsOf: end, Since: start, Changes: []HealthChange{}, Truncated: more}
	for _, id := range ids {
		item, err := s.Investigate(ctx, userID, id, start.Format(time.RFC3339), end.Format(time.RFC3339), end)
		if err != nil {
			return nil, err
		}
		if len(item.Observations) == 0 && item.Coverage.Complete {
			continue
		}
		out.Changes = append(out.Changes, HealthChange{MonitorID: id, Scope: item.Scope, Paused: item.Current.Paused, Observations: len(item.Observations), CoverageComplete: item.Coverage.Complete, Truncated: item.Truncated})
	}
	return out, nil
}

// scanMonitorIDs returns the visible monitors that a fleet read examines, at
// most healthChangeLimit, and whether there are more. An account that sees
// every monitor gets the first ones in display order.
func (s *InvestigationService) scanMonitorIDs(ctx context.Context, access *AccessService, userID int64) ([]int64, bool, error) {
	all, ids, err := access.VisibleMonitorIDs(ctx, userID)
	if err != nil {
		return nil, false, err
	}
	if all {
		monitors, err := s.health.monitors.List(ctx, ports.MonitorFilter{Limit: healthChangeLimit + 1})
		if err != nil {
			return nil, false, fmt.Errorf("list monitors to examine: %w", err)
		}
		ids = make([]int64, 0, len(monitors))
		for _, monitor := range monitors {
			ids = append(ids, monitor.ID)
		}
	}
	if len(ids) > healthChangeLimit {
		return ids[:healthChangeLimit], true, nil
	}
	return ids, false, nil
}
