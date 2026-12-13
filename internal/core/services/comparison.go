package services

import (
	"context"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

const comparisonLimit = 3

// MonitorComparisonItem is one visible monitor's safe investigation summary.
type MonitorComparisonItem struct {
	MonitorID         int64  `json:"monitor_id"`
	Scope             string `json:"scope"`
	Paused            bool   `json:"paused"`
	MaintenanceActive *bool  `json:"maintenance_active"`
	OpenAlert         *bool  `json:"open_alert"`
	Observations      int    `json:"observations"`
	CoverageComplete  bool   `json:"coverage_complete"`
	Truncated         bool   `json:"truncated"`
}

// MonitorComparison compares two or three explicitly selected visible monitors.
type MonitorComparison struct {
	AsOf   time.Time `json:"as_of"`
	Window struct {
		From time.Time `json:"from"`
		To   time.Time `json:"to"`
	} `json:"window"`
	Monitors []MonitorComparisonItem `json:"monitors"`
}

// Compare returns one item per requested ID in request order. Any hidden or
// missing monitor fails the entire request so partial membership is not disclosed.
func (s *InvestigationService) Compare(ctx context.Context, userID int64, ids []int64, from, to string, now time.Time) (*MonitorComparison, error) {
	if len(ids) < 2 || len(ids) > comparisonLimit {
		return nil, domain.ErrValidation
	}
	seen := make(map[int64]struct{}, len(ids))
	for _, id := range ids {
		if id < 1 {
			return nil, domain.ErrValidation
		}
		if _, ok := seen[id]; ok {
			return nil, domain.ErrValidation
		}
		seen[id] = struct{}{}
	}
	out := &MonitorComparison{AsOf: now.UTC(), Monitors: make([]MonitorComparisonItem, 0, len(ids))}
	for _, id := range ids {
		item, err := s.Investigate(ctx, userID, id, from, to, now)
		if err != nil {
			return nil, err
		}
		if out.Window.From.IsZero() {
			out.Window.From, out.Window.To = item.Window.From, item.Window.To
		}
		out.Monitors = append(out.Monitors, MonitorComparisonItem{
			MonitorID: item.MonitorID, Scope: item.Scope, Paused: item.Current.Paused,
			MaintenanceActive: item.Current.MaintenanceActive, OpenAlert: item.Current.OpenAlert,
			Observations: len(item.Observations), CoverageComplete: item.Coverage.Complete, Truncated: item.Truncated,
		})
	}
	return out, nil
}
