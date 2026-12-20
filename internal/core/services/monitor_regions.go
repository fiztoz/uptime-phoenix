package services

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

const maxRegionSummaries = 100

// MonitorRegions is current evidence, not an inventory or a historical uptime ratio.
// Counts and overall status cover the full assignment set, even when truncated.
type MonitorRegions struct {
	MonitorID     int64           `json:"monitor_id"`
	AsOf          time.Time       `json:"as_of"`
	Scope         string          `json:"scope"`
	OverallStatus *string         `json:"overall_status"`
	FreshCount    int             `json:"fresh_count"`
	TotalCount    int             `json:"total_count"`
	Truncated     bool            `json:"truncated"`
	Regions       []RegionSummary `json:"regions"`
}

// RegionSummary deliberately excludes probe identifiers, labels, timestamps and diagnostics.
type RegionSummary struct {
	Region    string `json:"region"`
	Status    string `json:"status"`
	Freshness string `json:"freshness"`
}

// MonitorRegionsService exposes only a monitor-scoped pseudonym for each assignment.
type MonitorRegionsService struct {
	health   *MonitorHealthService
	aliasKey []byte
}

// NewMonitorRegionsService derives a dedicated alias key shared by API replicas.
// Rotating the installation secret deliberately changes all aliases.
func NewMonitorRegionsService(health *MonitorHealthService, installationSecret string) *MonitorRegionsService {
	if health == nil || installationSecret == "" {
		return nil
	}
	mac := hmac.New(sha256.New, []byte(installationSecret))
	mac.Write([]byte("uptime-phoenix/automation/region-alias/v1"))
	return &MonitorRegionsService{health: health, aliasKey: mac.Sum(nil)}
}

func (s *MonitorRegionsService) alias(monitorID int64, probeID string) string {
	mac := hmac.New(sha256.New, s.aliasKey)
	mac.Write([]byte(strconv.FormatInt(monitorID, 10) + "\x00" + probeID))
	return "region-" + hex.EncodeToString(mac.Sum(nil)[:12])
}

// Current projects the same assignment generation, freshness rules and policy as
// the dashboard without fetching any registry labels or connection metadata.
func (s *MonitorRegionsService) Current(ctx context.Context, userID, monitorID int64, now time.Time) (*MonitorRegions, error) {
	if monitorID <= 0 {
		return nil, domain.ErrValidation
	}
	ctx = WithLiveAccess(ctx)
	if err := s.health.denyIfHidden(ctx, userID, monitorID); err != nil {
		return nil, err
	}
	monitor, set, err := s.health.loadMonitorAssignments(ctx, monitorID)
	if err != nil {
		return nil, err
	}
	if now.IsZero() {
		now = time.Now()
	}
	out := &MonitorRegions{MonitorID: monitorID, AsOf: now.UTC(), Scope: "local", Regions: []RegionSummary{}}
	if assignmentUsesOverall(set) {
		current, err := s.health.evaluateAssignments(ctx, monitorID, monitor, set, out.AsOf)
		if err != nil {
			return nil, err
		}
		out.Scope = "overall"
		status := strings.ToLower(current.Health.Status.String())
		if current.Health.Counts.Paused == len(current.Regions) {
			status = "paused"
		}
		out.OverallStatus = &status
		for _, evidence := range current.Regions {
			state, reason, err := RegionalDisplayHealth(current.AsOf, evidence)
			if err != nil {
				return nil, err
			}
			r := RegionSummary{Region: s.alias(monitorID, evidence.ProbeID), Status: strings.ToLower(state.String())}
			switch reason {
			case "":
				r.Freshness = "fresh"
				out.FreshCount++
			case "paused":
				r.Status, r.Freshness = "paused", "paused"
			case "missing_evidence":
				r.Freshness = "missing"
			case "stale_evidence":
				r.Freshness = "stale"
			default:
				r.Freshness = "incomplete"
			}
			out.Regions = append(out.Regions, r)
		}
		// Registry order could otherwise correlate the same probes across monitors.
		slices.SortFunc(out.Regions, func(a, b RegionSummary) int { return strings.Compare(a.Region, b.Region) })
		out.TotalCount = len(out.Regions)
		out.Truncated = out.TotalCount > maxRegionSummaries
		out.Regions = out.Regions[:min(out.TotalCount, maxRegionSummaries)]
	}
	if err := s.health.denyIfHidden(ctx, userID, monitorID); err != nil {
		return nil, err
	}
	return out, nil
}
