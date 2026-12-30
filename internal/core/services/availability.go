package services

import (
	"context"
	"fmt"
	"time"
)

type uptimeReader interface {
	GetStats(context.Context, int64) (*MonitorStats, error)
}

// AvailabilityReport exposes existing uptime without treating missing data as health.
type AvailabilityReport struct {
	MonitorID int64     `json:"monitor_id"`
	AsOf      time.Time `json:"as_of"`
	Scope     string    `json:"scope"`
	Basis     string    `json:"basis"`
	Uptime24h *float64  `json:"uptime_24h"`
	Uptime30d *float64  `json:"uptime_30d"`
	Coverage  struct {
		Complete bool     `json:"complete"`
		Gaps     []string `json:"gaps"`
	} `json:"coverage"`
}

// SetStats attaches the existing sample-uptime reader. It is optional.
func (s *InvestigationService) SetStats(stats uptimeReader) {
	s.stats = stats
}

// Availability returns the 24-hour and 30-day uptime of a visible monitor: the share
// of its checks, or of the time its overall status was up when several regions check it.
func (s *InvestigationService) Availability(ctx context.Context, userID, id int64, now time.Time) (*AvailabilityReport, error) {
	evidence, err := s.Investigate(ctx, userID, id, "", "", now)
	if err != nil {
		return nil, err
	}
	out := &AvailabilityReport{MonitorID: id, AsOf: evidence.AsOf, Scope: evidence.Scope, Basis: "unavailable"}
	out.Coverage.Gaps = []string{}
	if evidence.Scope != "local" {
		// The number the monitor page shows. Never the samples of one region.
		out.Basis = "overall_status_time"
		for days, uptime := range map[int]**float64{1: &out.Uptime24h, 30: &out.Uptime30d} {
			percent, _, err := s.health.OverallUptime(ctx, id, out.AsOf.AddDate(0, 0, -days), out.AsOf)
			if err != nil {
				return nil, fmt.Errorf("reading overall uptime: %w", err)
			}
			*uptime = percent
		}
	} else {
		if s.stats == nil {
			out.Coverage.Gaps = append(out.Coverage.Gaps, "sample_uptime_unavailable")
			return out, nil
		}
		stats, err := s.stats.GetStats(ctx, id)
		if err != nil {
			return nil, err
		}
		out.Basis = "sample_checks"
		out.Uptime24h, out.Uptime30d = stats.Uptime24h, stats.Uptime30d
	}
	if out.Uptime24h == nil {
		out.Coverage.Gaps = append(out.Coverage.Gaps, "no_24h_observations")
	}
	if out.Uptime30d == nil {
		out.Coverage.Gaps = append(out.Coverage.Gaps, "no_30d_observations")
	}
	out.Coverage.Complete = len(out.Coverage.Gaps) == 0
	return out, nil
}
