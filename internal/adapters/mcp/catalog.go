package mcp

import (
	"context"
	"errors"
	"strings"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/http/handlers"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

// CatalogReads supplies identity, public catalog metadata and operational read services.
type CatalogReads struct {
	Auth        *services.AuthService
	Incidents   *services.StatusPageService
	Maintenance *services.MaintenanceService
	Extensions  interface {
		VisibleCatalog(context.Context, int64) ([]handlers.ExtensionView, error)
	}
}

type incidentArgs struct {
	BeforeID int64 `json:"before_id,omitempty" jsonschema:"Return older items than this ID."`
	Limit    int   `json:"limit,omitempty" jsonschema:"Page size from 1 to 100; default 25."`
}
type maintenanceArgs struct {
	AfterID       int64 `json:"after_id,omitempty" jsonschema:"Continue from the previous next_after_id."`
	Limit         int   `json:"limit,omitempty" jsonschema:"Number of visible schedules examined, 1 to 100; default 25."`
	ActiveOnly    bool  `json:"active_only,omitempty" jsonschema:"Only windows in effect at the current time."`
	UpcomingHours int   `json:"upcoming_hours,omitempty" jsonschema:"Show windows starting within the next 1 to 168 hours. Use separately from active_only."`
}

type incidentItem struct {
	ID           int64     `json:"id"`
	StatusPageID int64     `json:"status_page_id"`
	Title        string    `json:"title"`
	Active       bool      `json:"active"`
	CreatedAt    time.Time `json:"created_at"`
}
type maintenanceItem struct {
	ID              int64      `json:"id"`
	Title           string     `json:"title"`
	Enabled         bool       `json:"enabled"`
	Strategy        string     `json:"strategy"`
	Start           *time.Time `json:"start,omitempty"`
	End             *time.Time `json:"end,omitempty"`
	Cron            string     `json:"cron,omitempty"`
	DurationMinutes int        `json:"duration_minutes,omitempty"`
	Timezone        string     `json:"timezone,omitempty"`
}
type whoAmI struct {
	UserID          int64                            `json:"user_id"`
	Username        string                           `json:"username"`
	Admin           bool                             `json:"is_admin"`
	Kind            string                           `json:"kind"`
	ClientID        string                           `json:"client_id,omitempty"`
	Scopes          []string                         `json:"scopes"`
	OwnerLevels     map[string]domain.ExtensionLevel `json:"extension_grants"`
	EffectiveLevels map[string]domain.ExtensionLevel `json:"effective_gateway_levels"`
}

func gatewayLevel(owner domain.ExtensionLevel, p principal, id string) domain.ExtensionLevel {
	// The consent page never offers extensions.
	if p.OAuth != nil || !owner.AtLeast(domain.ExtensionRead) {
		return ""
	}
	if p.Key == nil {
		return owner
	}
	cap := domain.APIKeyExtensionLevel(p.Key.Scopes, id)
	if !cap.AtLeast(domain.ExtensionRead) {
		return ""
	}
	if owner.AtLeast(cap) {
		return cap
	}
	return owner
}

func registerCatalog(ctx context.Context, s *sdk.Server, r *Reads, p principal) {
	readTool(s, "phoenix_whoami", "Show this account, credential scopes, owner grants and effective extension gateway access.", func(ctx context.Context, _ struct{}) (any, error) {
		if r.Auth == nil || r.Access == nil {
			return nil, domain.ErrInternal
		}
		user, err := r.Auth.GetUser(ctx, p.UserID)
		if err != nil {
			return nil, err
		}
		if user == nil || !user.Active {
			return nil, errDenied
		}
		out := whoAmI{UserID: user.ID, Username: user.Username, Admin: user.IsAdmin, Kind: "session", Scopes: []string{}, OwnerLevels: map[string]domain.ExtensionLevel{}, EffectiveLevels: map[string]domain.ExtensionLevel{}}
		if p.OAuth != nil {
			// The app's consent, not the owner's extension grants, bounds it.
			out.Kind, out.ClientID, out.Scopes = "oauth", p.OAuth.ClientID, strings.Split(p.OAuth.Scope, " ")
			return out, nil
		}
		levels, err := r.Access.ExtensionLevels(ctx, p.UserID)
		if err != nil {
			return nil, err
		}
		out.OwnerLevels = levels
		if p.Key != nil {
			out.Kind = "api_key"
			out.Scopes = append(out.Scopes, p.Key.Scopes...)
		}
		for id, level := range levels {
			if effective := gatewayLevel(level, p, id); effective != "" {
				out.EffectiveLevels[id] = effective
			}
		}
		return out, nil
	})
	// Consent never covers extensions, so an app does not see the catalog. The
	// admin-only incident list comes with regional health.
	if p.OAuth == nil {
		readTool(s, "phoenix_list_extensions", "List deployed extensions readable with this credential, including published gateway MCP URLs.", func(ctx context.Context, _ struct{}) (any, error) {
			if r.Extensions == nil {
				return nil, domain.ErrInternal
			}
			entries, err := r.Extensions.VisibleCatalog(ctx, p.UserID)
			if err != nil {
				return nil, err
			}
			out := make([]handlers.ExtensionView, 0, len(entries))
			for _, item := range entries {
				if level := gatewayLevel(item.Level, p, item.ID); level != "" {
					item.Level = level
					out = append(out, item)
				}
			}
			return map[string]any{"extensions": out}, nil
		})
	}
	if p.OAuth == nil || r.regionalAllowed(ctx, p) {
		readTool(s, "phoenix_list_incidents", "List recent installation-wide status-page incidents. Requires an administrator.", func(ctx context.Context, q incidentArgs) (any, error) {
			if r.Incidents == nil {
				return nil, domain.ErrInternal
			}
			if q.Limit == 0 {
				q.Limit = 25
			}
			rows, err := r.Incidents.ReadIncidentPage(ctx, r.Access, p.UserID, q.BeforeID, q.Limit)
			if errors.Is(err, domain.ErrUnauthorized) {
				return nil, errDenied
			}
			if err != nil {
				return nil, err
			}
			items := make([]incidentItem, 0, len(rows))
			for _, v := range rows {
				items = append(items, incidentItem{ID: v.ID, StatusPageID: v.StatusPageID, Title: v.Title, Active: v.Active, CreatedAt: v.CreatedAt.UTC()})
			}
			return map[string]any{"incidents": items}, nil
		})
	}
	readTool(s, "phoenix_list_maintenance", "List visible maintenance schedules. A page can be empty after filtering; use next_after_id to continue.", func(ctx context.Context, q maintenanceArgs) (any, error) {
		if r.Maintenance == nil {
			return nil, domain.ErrInternal
		}
		if q.Limit == 0 {
			q.Limit = 25
		}
		rows, next, err := r.Maintenance.ReadMaintenancePage(ctx, r.Access, p.UserID, services.MaintenancePageFilter{AfterID: q.AfterID, Limit: q.Limit, ActiveOnly: q.ActiveOnly, UpcomingHours: q.UpcomingHours}, time.Now().UTC())
		if err != nil {
			return nil, err
		}
		items := make([]maintenanceItem, 0, len(rows))
		for _, w := range rows {
			item := maintenanceItem{ID: w.ID, Title: w.Title, Enabled: w.Active, Strategy: w.Strategy}
			if w.Strategy == "single" {
				start, end := w.StartDate.UTC(), w.EndDate.UTC()
				item.Start = &start
				item.End = &end
			}
			if w.Strategy == "cron" {
				item.Cron = w.CronExpr
				item.DurationMinutes = w.Duration
				item.Timezone = w.Timezone
			}
			items = append(items, item)
		}
		return map[string]any{"maintenance": items, "next_after_id": next}, nil
	})
}
