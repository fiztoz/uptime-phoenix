package mcp

import (
	"context"
	"strings"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/http/middleware"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

type listMonitorsArgs struct {
	Status  string `json:"status,omitempty" jsonschema:"up, down, pending, maintenance, unknown or paused"`
	Type    string `json:"type,omitempty"`
	Tag     string `json:"tag,omitempty"`
	GroupID *int64 `json:"group_id,omitempty"`
	Query   string `json:"query,omitempty"`
	Limit   int    `json:"limit,omitempty" jsonschema:"1 to 100, default 50"`
}
type monitorArgs struct {
	MonitorID int64 `json:"monitor_id"`
}
type comparisonArgs struct {
	MonitorIDs []int64 `json:"monitor_ids"`
	From       string  `json:"from,omitempty"`
	To         string  `json:"to,omitempty"`
}

type monitorWindowArgs struct {
	MonitorID int64  `json:"monitor_id"`
	From      string `json:"from,omitempty" jsonschema:"Inclusive RFC3339 start; defaults to 24 hours before to. Maximum span 30 days."`
	To        string `json:"to,omitempty" jsonschema:"Exclusive RFC3339 end; defaults to now. Cannot be in the future."`
}

type investigationArgs struct {
	monitorWindowArgs
	BeforeTime string `json:"before_time,omitempty" jsonschema:"Exclusive RFC3339 cursor time returned by the previous local page."`
	BeforeID   int64  `json:"before_id,omitempty" jsonschema:"Exclusive cursor ID returned with before_time."`
}

type heartbeatArgs struct {
	MonitorID int64  `json:"monitor_id"`
	Since     string `json:"since,omitempty" jsonschema:"RFC3339 timestamp up to 30 days ago, default 24 hours ago"`
	Limit     int    `json:"limit,omitempty" jsonschema:"1 to 500, default 50"`
}
type alertArgs struct {
	State     string `json:"state,omitempty" jsonschema:"open, firing, acked or resolved"`
	MonitorID *int64 `json:"monitor_id,omitempty"`
	Limit     int    `json:"limit,omitempty" jsonschema:"1 to 100, default 50"`
}
type summaryView struct {
	ID      int64  `json:"id"`
	Name    string `json:"name"`
	Type    string `json:"type"`
	GroupID *int64 `json:"group_id"`
	Status  string `json:"status"`
}
type statsView struct {
	CurrentPing    int      `json:"current_ping_ms"`
	AveragePing    float64  `json:"avg_ping_24h"`
	Day            *float64 `json:"uptime_24h"`
	Month          *float64 `json:"uptime_30d"`
	CertExpiryDate *string  `json:"cert_expiry_date"`
	CertDaysLeft   *int     `json:"cert_days_left"`
}

func statsResponse(st *services.MonitorStats) statsView {
	return statsView{st.CurrentPingMs, st.AvgPing24h, st.Uptime24h, st.Uptime30d, st.CertExpiryDate, st.CertDaysLeft}
}
func limitPage(n, max int) (int, error) {
	if n == 0 {
		return 50, nil
	}
	if n < 1 || n > max {
		return 0, errInvalid
	}
	return n, nil
}
func (r *Reads) checkMonitor(ctx context.Context, userID, id int64) error {
	if id <= 0 {
		return errInvalid
	}
	ok, err := r.Access.CanViewMonitor(ctx, userID, id)
	if err != nil {
		return err
	}
	if !ok {
		return errHidden
	}
	// Admin view rights cover the whole installation, so also prove the
	// monitor exists before an empty list could disclose a different result.
	_, err = r.Monitors.GetByID(ctx, id)
	return err
}

// regionalAllowed reports whether this credential may read regional health. An
// app needs its owner's consent and, like a key with that scope, an owner who is
// an administrator now.
func (r *Reads) regionalAllowed(ctx context.Context, p principal) bool {
	if p.Key != nil {
		return domain.APIKeyHasScope(p.Key.Scopes, domain.RegionalReadScope)
	}
	if !p.consented().Regional || r.Access == nil {
		return false
	}
	admin, err := r.Access.IsAdmin(services.WithLiveAccess(ctx), p.UserID)
	return err == nil && admin
}

func registerMonitors(ctx context.Context, s *sdk.Server, r *Reads, p principal) {
	if r.Regions != nil && r.regionalAllowed(ctx, p) {
		readTool(s, "phoenix_get_monitor_regions", "Read current regional status and evidence freshness for one visible monitor. Aliases are local to this monitor. A local-only monitor has no regional result.", func(ctx context.Context, a monitorArgs) (*services.MonitorRegions, error) {
			out, err := r.Regions.Current(ctx, p.UserID, a.MonitorID, time.Now())
			if p.OAuth == nil && !middleware.RecheckRegionalKey(ctx) || p.OAuth != nil && !r.regionalAllowed(ctx, p) {
				return nil, errDenied
			}
			return out, err
		})
	}
	if r.HealthSummary != nil {
		readTool(s, "phoenix_get_health_summary", "Count visible monitors by current health. Paused is separate from recorded status, and unknown is not up. This is not a page of monitor names.", func(ctx context.Context, _ struct{}) (*services.HealthSummary, error) {
			return r.HealthSummary.Summarize(ctx, p.UserID, time.Now())
		})
	}
	if r.Investigation != nil {
		readTool(s, "phoenix_get_health_changes", "List visible monitors with evidence since an RFC3339 instant. Hidden monitors are omitted. Examines at most 100 monitors; truncated means there are more.", func(ctx context.Context, a struct {
			Since string `json:"since"`
		}) (*services.HealthChanges, error) {
			return r.Investigation.Changes(ctx, r.Access, p.UserID, a.Since, time.Now())
		})
	}
	if r.Investigation != nil {
		readTool(s, "phoenix_investigate_monitor", "Read current pause, maintenance and alert context alongside up to 100 recent local samples or periods of one overall status, newest first. For what happened over more than an hour or two, read phoenix_get_incident_timeline first. Missing evidence is not downtime.", func(ctx context.Context, a investigationArgs) (*services.Investigation, error) {
			if a.BeforeTime != "" || a.BeforeID != 0 {
				return r.Investigation.InvestigateBefore(ctx, p.UserID, a.MonitorID, a.From, a.To, a.BeforeTime, a.BeforeID, time.Now())
			}
			return r.Investigation.Investigate(ctx, p.UserID, a.MonitorID, a.From, a.To, time.Now())
		})
		readTool(s, "phoenix_get_availability_report", "Read 24-hour and 30-day uptime for one visible monitor, with what it is based on: its checks, or the overall status when it is checked from several regions.", func(ctx context.Context, a monitorArgs) (*services.AvailabilityReport, error) {
			return r.Investigation.Availability(ctx, p.UserID, a.MonitorID, time.Now())
		})
		readTool(s, "phoenix_find_related_failures", "List visible monitors that were down at the same time as one monitor. This is time overlap, not a diagnosed cause. Truncated means that monitors or status changes were left out.", func(ctx context.Context, a investigationArgs) (*services.RelatedFailures, error) {
			return r.Investigation.Related(ctx, r.Access, p.UserID, a.MonitorID, a.From, a.To, time.Now())
		})
		readTool(s, "phoenix_get_incident_timeline", "Read up to 100 status changes, alerts and maintenance boundaries for one visible monitor in a window of up to 30 days, newest first, with its newest check. Titles and messages are omitted.", func(ctx context.Context, a monitorWindowArgs) (*services.MonitorTimeline, error) {
			return r.Investigation.Timeline(ctx, p.UserID, a.MonitorID, a.From, a.To, time.Now())
		})
		readTool(s, "phoenix_compare_monitors", "Compare two or three explicitly selected visible monitors. A hidden monitor fails the entire comparison.", func(ctx context.Context, a comparisonArgs) (*services.MonitorComparison, error) {
			return r.Investigation.Compare(ctx, p.UserID, a.MonitorIDs, a.From, a.To, time.Now())
		})
	}
	readTool(s, "phoenix_list_monitors", "List visible monitors and last recorded health. Filters apply before the limit.", func(ctx context.Context, a listMonitorsArgs) (any, error) {
		limit, err := limitPage(a.Limit, 100)
		if err != nil || len(a.Query) > 256 || len(a.Tag) > 255 || len(a.Type) > 64 || a.GroupID != nil && *a.GroupID <= 0 {
			return nil, errInvalid
		}
		all, ids, err := r.Access.VisibleMonitorIDs(ctx, p.UserID)
		if err != nil {
			return nil, err
		}
		f := ports.MonitorFilter{RestrictToIDs: !all, MonitorIDs: ids, GroupID: a.GroupID, Search: a.Query, TagName: a.Tag, Type: a.Type, Limit: limit}
		var status *domain.Status
		if a.Status == "paused" {
			active := false
			f.Active = &active
		} else if a.Status != "" {
			val, ok := map[string]domain.Status{"up": domain.StatusUp, "down": domain.StatusDown, "pending": domain.StatusPending, "maintenance": domain.StatusMaintenance, "unknown": domain.StatusUnknown}[a.Status]
			if !ok {
				return nil, errInvalid
			}
			status = &val
		}
		rows, err := r.Monitors.ListSummaries(ctx, f, status)
		if err != nil {
			return nil, err
		}
		out := make([]summaryView, 0, len(rows))
		for _, m := range rows {
			health := strings.ToLower(m.Status.String())
			if !m.Active {
				health = "paused"
			}
			out = append(out, summaryView{m.ID, m.Name, m.Type, m.GroupID, health})
		}
		return map[string]any{"monitors": out}, nil
	})
	readTool(s, "phoenix_get_monitor", "Get a visible monitor's settings, redacted configuration and standard statistics.", func(ctx context.Context, a monitorArgs) (any, error) {
		if a.MonitorID <= 0 {
			return nil, errInvalid
		}
		allowed, err := r.Access.CanViewMonitor(ctx, p.UserID, a.MonitorID)
		if err != nil {
			return nil, err
		}
		if !allowed {
			return nil, errHidden
		}
		m, err := r.Monitors.GetByID(ctx, a.MonitorID)
		if err != nil {
			return nil, err
		}
		stats, err := r.Stats.GetStats(ctx, m.ID)
		if err != nil {
			return nil, err
		}
		return map[string]any{"id": m.ID, "name": m.Name, "type": m.Type, "active": m.Active, "group_id": m.GroupID, "interval": m.Interval, "retry_interval": m.RetryInterval, "max_retries": m.MaxRetries, "timeout": m.Timeout, "config": domain.RedactSecretConfig(m.Config), "stats": statsResponse(stats)}, nil
	})
	readTool(s, "phoenix_monitor_stats", "Get current ping, 24-hour average ping, uptime percentages over 24 hours and 30 days, and certificate expiry.", func(ctx context.Context, a monitorArgs) (any, error) {
		if err := r.checkMonitor(ctx, p.UserID, a.MonitorID); err != nil {
			return nil, err
		}
		stats, err := r.Stats.GetStats(ctx, a.MonitorID)
		if err != nil {
			return nil, err
		}
		return statsResponse(stats), nil
	})
	readTool(s, "phoenix_monitor_heartbeats", "Get recent checks newest first. Multi-probe monitors return periods of one overall status with an end and no latency.", func(ctx context.Context, a heartbeatArgs) (any, error) {
		limit, err := limitPage(a.Limit, 500)
		if err != nil {
			return nil, err
		}
		now := time.Now().UTC()
		from := now.Add(-24 * time.Hour)
		if a.Since != "" {
			from, err = time.Parse(time.RFC3339Nano, a.Since)
			if err != nil || !from.Before(now) || now.Sub(from) > 30*24*time.Hour {
				return nil, errInvalid
			}
		}
		if err := r.checkMonitor(ctx, p.UserID, a.MonitorID); err != nil {
			return nil, err
		}
		type check struct {
			Time   time.Time  `json:"time"`
			Status string     `json:"status"`
			Ping   *int       `json:"ping_ms,omitempty"`
			End    *time.Time `json:"end,omitempty"`
		}
		out := make([]check, 0)
		intervals, overall, err := r.Regional.RecentOverallIntervals(ctx, p.UserID, a.MonitorID, from, now, limit)
		if err != nil {
			return nil, err
		}
		if overall {
			for _, iv := range intervals {
				end := iv.To.UTC()
				out = append(out, check{Time: iv.From.UTC(), End: &end, Status: strings.ToLower(iv.Status.String())})
			}
			return map[string]any{"scope": "overall", "checks": out}, nil
		}
		rows, err := r.Heartbeats.ListRecentByMonitor(ctx, a.MonitorID, from.UTC(), now, limit)
		if err != nil {
			return nil, err
		}
		for _, h := range rows {
			c := check{Time: h.Time.UTC(), Status: strings.ToLower(h.Status.String())}
			if h.Ping > 0 {
				c.Ping = &h.Ping
			}
			out = append(out, c)
		}
		return map[string]any{"scope": "local", "checks": out}, nil
	})
	readTool(s, "phoenix_list_alerts", "List visible alerts by lifecycle state and monitor.", func(ctx context.Context, a alertArgs) (any, error) {
		limit, err := limitPage(a.Limit, 100)
		if err != nil {
			return nil, err
		}
		f := ports.AlertFilter{MonitorID: a.MonitorID, Limit: limit}
		switch a.State {
		case "":
		case "open":
			f.OpenOnly = true
		case "firing", "acked", "resolved":
			f.Statuses = []string{a.State}
		default:
			return nil, errInvalid
		}
		if a.MonitorID != nil {
			if err := r.checkMonitor(ctx, p.UserID, *a.MonitorID); err != nil {
				return nil, err
			}
		} else {
			all, ids, err := r.Access.VisibleMonitorIDs(ctx, p.UserID)
			if err != nil {
				return nil, err
			}
			f.RestrictToMonitorIDs = !all
			f.MonitorIDs = ids
		}
		rows, err := r.Alerts.List(ctx, f)
		if err != nil {
			return nil, err
		}
		type alert struct {
			ID         int64      `json:"id"`
			MonitorID  int64      `json:"monitor_id"`
			Status     string     `json:"status"`
			FiredAt    time.Time  `json:"fired_at"`
			AckedAt    *time.Time `json:"acked_at,omitempty"`
			ResolvedAt *time.Time `json:"resolved_at,omitempty"`
		}
		out := make([]alert, 0, len(rows))
		for _, a := range rows {
			out = append(out, alert{a.ID, a.MonitorID, a.Status, a.FiredAt.UTC(), a.AckedAt, a.ResolvedAt})
		}
		return map[string]any{"alerts": out}, nil
	})
}
