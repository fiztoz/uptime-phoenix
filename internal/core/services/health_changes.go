package services

import (
	"context"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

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

// Changes returns delegated visible monitors changed since the requested UTC instant.
// It never includes hidden monitors and does not treat missing evidence as healthy.
// An unrestricted administrator uses the fleet summary until a bounded storage query exists.
func (s *InvestigationService) Changes(ctx context.Context, access *AccessService, userID int64, since string, now time.Time) (*HealthChanges, error) {
	start, end, err := investigationWindow(since, "", now.UTC())
	if err != nil || since == "" {
		return nil, domain.ErrValidation
	}
	if access == nil {
		return nil, domain.ErrValidation
	}
	all, ids, err := access.VisibleMonitorIDs(ctx, userID)
	if err != nil {
		return nil, err
	}
	if all {
		return nil, domain.ErrValidation
	}
	out := &HealthChanges{AsOf: end, Since: start, Changes: []HealthChange{}}
	if len(ids) > healthChangeLimit {
		ids = ids[:healthChangeLimit]
		out.Truncated = true
	}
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
	if all {
		out.Truncated = true
	}
	return out, nil
}
