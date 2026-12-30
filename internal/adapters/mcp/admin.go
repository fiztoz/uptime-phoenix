package mcp

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

// A maintenance window opened from a tool call is bounded in both directions:
// a bad prompt must not be able to silence alerts indefinitely, and must not be
// able to backdate a window over an outage that already paged.
const (
	maxMaintenanceWindow   = 24 * time.Hour
	maxMaintenanceHorizon  = 30 * 24 * time.Hour
	maintenanceClockSlack  = time.Minute
	maxMaintenanceMonitors = 100
	maxMaintenanceTitle    = 200
	maxMaintenanceDetail   = 2000
)

// errConflict reports a mutation that cannot apply to the resource's current
// state (for example acknowledging an already resolved alert).
var errConflict = errors.New("action conflicts with current state")

type ackAlertArgs struct {
	AlertID int64 `json:"alert_id" jsonschema:"Alert to acknowledge."`
}
type monitorStateArgs struct {
	MonitorID int64 `json:"monitor_id" jsonschema:"Monitor to pause or resume."`
}
type createMaintenanceArgs struct {
	Title       string  `json:"title" jsonschema:"Short reason shown on status pages, 1 to 200 characters."`
	Description string  `json:"description,omitempty" jsonschema:"Optional detail, at most 2000 characters."`
	Start       string  `json:"start,omitempty" jsonschema:"RFC3339 start instant, default now. Cannot be in the past."`
	End         string  `json:"end" jsonschema:"RFC3339 end instant. Required, and at most 24 hours after start."`
	MonitorIDs  []int64 `json:"monitor_ids,omitempty" jsonschema:"Monitors whose alerts are suppressed, at most 100. Empty suppresses nothing."`
}
type setExtensionAccessArgs struct {
	UserID      int64  `json:"user_id" jsonschema:"Account whose grant changes."`
	ExtensionID string `json:"extension_id" jsonschema:"Deployed extension catalog ID."`
	Level       string `json:"level" jsonschema:"view, read, write, or none to revoke the exact grant."`
}

type alertActionView struct {
	ID        int64      `json:"id"`
	MonitorID int64      `json:"monitor_id"`
	Status    string     `json:"status"`
	AckedAt   *time.Time `json:"acked_at,omitempty"`
	AckedBy   *int64     `json:"acked_by,omitempty"`
}
type monitorStateView struct {
	ID     int64  `json:"id"`
	Name   string `json:"name"`
	Active bool   `json:"active"`
}
type maintenanceCreatedView struct {
	ID         int64   `json:"id"`
	Title      string  `json:"title"`
	Start      string  `json:"start"`
	End        string  `json:"end"`
	MonitorIDs []int64 `json:"monitor_ids"`
}
type extensionGrantSummary struct {
	ExtensionID string                `json:"extension_id"`
	Level       domain.ExtensionLevel `json:"level"`
}
type extensionAccessResult struct {
	UserID        int64                   `json:"user_id"`
	ExtensionID   string                  `json:"extension_id"`
	Level         string                  `json:"level"`
	WildcardLevel string                  `json:"wildcard_level"`
	Grants        []extensionGrantSummary `json:"grants"`
}

func (p principal) keyID() int64 {
	if p.Key == nil {
		return 0
	}
	return p.Key.ID
}

// mcpWritable reports whether the presented credential carries the full MCP
// scope. The read-only variant (mcp:read) never authorizes a mutation.
func mcpWritable(p principal) bool {
	return p.Key != nil && slices.Contains(p.Key.Scopes, "mcp")
}

// canAdminister resolves the current owner from storage, not from the token that
// was presented, so a demoted administrator loses the mutation tools on the very
// next request. Mutations additionally require an API key holding the full mcp
// scope that was never enrolled for automation, or a connected app whose owner
// allowed changes: a session cookie, a mcp:read key, an enrolled key or a
// read-only app never exposes them.
func (r *Reads) canAdminister(ctx context.Context, p principal) bool {
	if r == nil || r.Access == nil || p.UserID <= 0 || (!mcpWritable(p) && !p.consented().Write) {
		return false
	}
	admin, err := r.Access.IsAdmin(services.WithLiveAccess(ctx), p.UserID)
	// A key enrolled for automation, even revoked or expired, never gets
	// direct mutations: its writes go through a plan its owner approves.
	return err == nil && admin && !r.keyEnrolled(ctx, p)
}

// adminTool registers one mutation. Registration already proves a live admin
// key or app, but the handler re-checks the owner on every call: tools/list and
// tools/call are separate requests, and the audit line must name the actor that
// actually performed the change.
func adminTool[T any](s *sdk.Server, r *Reads, p principal, tool *sdk.Tool, target func(T) []any, run func(context.Context, T) (any, error)) {
	sdk.AddTool(s, tool, func(ctx context.Context, _ *sdk.CallToolRequest, args T) (*sdk.CallToolResult, any, error) {
		ctx = services.WithLiveAccess(ctx)
		if !r.canAdminister(ctx, p) {
			return nil, nil, errDenied
		}
		audit := append([]any{"user_id", p.UserID, "key_id", p.keyID(), "tool", tool.Name}, target(args)...)
		if p.OAuth != nil {
			// The response is held back when the app was disconnected meanwhile,
			// but a change cannot be. Check again before making it.
			if err := p.OAuth.Recheck(ctx); err != nil {
				return nil, nil, errDenied
			}
			audit = append(audit, "grant_id", p.OAuth.GrantID, "client_id", p.OAuth.ClientID)
		}
		value, err := run(ctx, args)
		if err != nil {
			slog.WarnContext(ctx, "MCP admin action", append(audit, "outcome", "error")...)
			return nil, nil, mapAdminError(err)
		}
		if window, ok := value.(maintenanceCreatedView); ok {
			audit = append(audit, "maintenance_id", window.ID)
		}
		slog.InfoContext(ctx, "MCP admin action", append(audit, "outcome", "ok")...)
		return nil, value, nil
	})
}

// mapAdminError keeps storage errors, domain internals and other callers'
// resource identities off the wire, exactly like the read tools.
func mapAdminError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, errDenied), errors.Is(err, domain.ErrUnauthorized):
		return errDenied
	case errors.Is(err, errConflict), errors.Is(err, domain.ErrConflict):
		return errConflict
	case errors.Is(err, errInvalid), errors.Is(err, domain.ErrValidation):
		return errInvalid
	case errors.Is(err, errHidden), errors.Is(err, ports.ErrNotFound), errors.Is(err, domain.ErrNotFound):
		return errHidden
	default:
		return errors.New("admin action unavailable")
	}
}

func registerAdmin(s *sdk.Server, r *Reads, p principal) {
	readOnly := new(false)
	openWorld := new(false)

	adminTool(s, r, p, &sdk.Tool{
		Name:        "phoenix_ack_alert",
		Description: "Acknowledge a firing alert as the calling administrator. Repeating the call is a no-op; a resolved alert is refused.",
		Annotations: &sdk.ToolAnnotations{IdempotentHint: true, DestructiveHint: readOnly, OpenWorldHint: openWorld},
	}, func(a ackAlertArgs) []any { return []any{"alert_id", a.AlertID} }, func(ctx context.Context, a ackAlertArgs) (any, error) {
		if r.Alerts == nil || r.Access == nil || r.Monitors == nil {
			return nil, domain.ErrInternal
		}
		if a.AlertID <= 0 {
			return nil, errInvalid
		}
		alert, err := r.Alerts.GetByID(ctx, a.AlertID)
		if err != nil {
			return nil, err
		}
		if err := r.checkMonitor(ctx, p.UserID, alert.MonitorID); err != nil {
			return nil, err
		}
		actor := p.UserID
		acked, err := r.Alerts.Acknowledge(ctx, a.AlertID, &actor)
		if err != nil {
			return nil, err
		}
		return alertActionView{ID: acked.ID, MonitorID: acked.MonitorID, Status: acked.Status, AckedAt: utcOrNil(acked.AckedAt), AckedBy: acked.AckedByUserID}, nil
	})

	pause := func(active bool) func(context.Context, monitorStateArgs) (any, error) {
		return func(ctx context.Context, a monitorStateArgs) (any, error) {
			return r.setMonitorActive(ctx, p, a.MonitorID, active)
		}
	}
	stateTarget := func(a monitorStateArgs) []any { return []any{"monitor_id", a.MonitorID} }
	adminTool(s, r, p, &sdk.Tool{
		Name:        "phoenix_pause_monitor",
		Description: "Pause a monitor. Paused means no scheduled checks run; it is not DOWN and raises no alert.",
		Annotations: &sdk.ToolAnnotations{IdempotentHint: true, DestructiveHint: readOnly, OpenWorldHint: openWorld},
	}, stateTarget, pause(false))
	adminTool(s, r, p, &sdk.Tool{
		Name:        "phoenix_resume_monitor",
		Description: "Resume a paused monitor so scheduled checks run again.",
		Annotations: &sdk.ToolAnnotations{IdempotentHint: true, DestructiveHint: readOnly, OpenWorldHint: openWorld},
	}, stateTarget, pause(true))

	adminTool(s, r, p, &sdk.Tool{
		Name: "phoenix_create_maintenance",
		Description: "Create one single-strategy maintenance window that suppresses alerts while checks continue. " +
			"An explicit end time is required, the window cannot exceed 24 hours, cannot start in the past, and cannot be scheduled more than 30 days ahead.",
		Annotations: &sdk.ToolAnnotations{IdempotentHint: false, DestructiveHint: readOnly, OpenWorldHint: openWorld},
	}, func(a createMaintenanceArgs) []any {
		return []any{"monitor_count", len(a.MonitorIDs)}
	}, func(ctx context.Context, a createMaintenanceArgs) (any, error) {
		return r.createMaintenance(ctx, p, a)
	})

	if p.OAuth != nil {
		// The consent page never offers changing what other accounts may do.
		return
	}
	adminTool(s, r, p, &sdk.Tool{
		Name: "phoenix_set_extension_access",
		Description: "Set one account's exact grant level for one deployed extension, leaving every other grant untouched. " +
			"Use none to revoke the exact grant. A wildcard grant that still covers the extension is reported, not removed. " +
			"This changes authorization, so it is not additive: it is marked destructive.",
		Annotations: &sdk.ToolAnnotations{IdempotentHint: true, DestructiveHint: new(true), OpenWorldHint: openWorld},
	}, func(a setExtensionAccessArgs) []any {
		return []any{"target_user_id", a.UserID}
	}, func(ctx context.Context, a setExtensionAccessArgs) (any, error) {
		return r.setExtensionAccess(ctx, p, a)
	})
}

// setMonitorActive applies only the pause/resume transition. Every other
// monitor field keeps its stored value; MonitorService.Update publishes the
// scheduler event that actually stops or restarts checks.
func (r *Reads) setMonitorActive(ctx context.Context, p principal, id int64, active bool) (any, error) {
	if r.Monitors == nil || r.Access == nil {
		return nil, domain.ErrInternal
	}
	if id <= 0 {
		return nil, errInvalid
	}
	if err := r.checkMonitor(ctx, p.UserID, id); err != nil {
		return nil, err
	}
	allowed, err := r.Access.CanEditMonitor(ctx, p.UserID, id)
	if err != nil {
		return nil, err
	}
	if !allowed {
		return nil, errDenied
	}
	m, err := r.Monitors.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if active {
		// Reactivating a privileged monitor type is a stronger action than
		// pausing it, so mirror the REST gate before the transition.
		allowed, err := r.Access.CanUseMonitorType(ctx, p.UserID, m.Type)
		if err != nil {
			return nil, err
		}
		if !allowed {
			return nil, errDenied
		}
	}
	if m.Active != active {
		m.Active = active
		if err := r.Monitors.Update(ctx, m); err != nil {
			return nil, err
		}
	}
	return monitorStateView{ID: m.ID, Name: m.Name, Active: m.Active}, nil
}

func (r *Reads) createMaintenance(ctx context.Context, p principal, a createMaintenanceArgs) (any, error) {
	if r.Maintenance == nil || r.Monitors == nil || r.Access == nil {
		return nil, domain.ErrInternal
	}
	title := strings.TrimSpace(a.Title)
	if title == "" || utf8.RuneCountInString(title) > maxMaintenanceTitle || utf8.RuneCountInString(a.Description) > maxMaintenanceDetail {
		return nil, errInvalid
	}
	now := time.Now().UTC()
	start := now
	if strings.TrimSpace(a.Start) != "" {
		parsed, err := time.Parse(time.RFC3339Nano, a.Start)
		if err != nil {
			return nil, errInvalid
		}
		start = parsed.UTC()
	}
	if strings.TrimSpace(a.End) == "" {
		return nil, errInvalid
	}
	end, err := time.Parse(time.RFC3339Nano, a.End)
	if err != nil {
		return nil, errInvalid
	}
	end = end.UTC()
	// The explicit end must define a positive, bounded window, and the window
	// must lie in the future so it cannot retroactively mute an open outage.
	if !end.After(start) || !end.After(now) || end.Sub(start) > maxMaintenanceWindow {
		return nil, errInvalid
	}
	if start.Before(now.Add(-maintenanceClockSlack)) || end.After(now.Add(maxMaintenanceHorizon)) {
		return nil, errInvalid
	}
	if len(a.MonitorIDs) > maxMaintenanceMonitors {
		return nil, errInvalid
	}
	ids := make([]int64, 0, len(a.MonitorIDs))
	seen := make(map[int64]struct{}, len(a.MonitorIDs))
	for _, id := range a.MonitorIDs {
		if id <= 0 {
			return nil, errInvalid
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		// Validate the whole monitor set before writing anything, so an unknown
		// ID cannot leave a window behind that covers the wrong monitors.
		if err := r.checkMonitor(ctx, p.UserID, id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	mw := &domain.MaintenanceWindow{
		UserID:      p.UserID,
		Title:       title,
		Description: a.Description,
		Strategy:    "single",
		StartDate:   start,
		EndDate:     end,
		Timezone:    "UTC",
		Active:      true,
	}
	if err := r.Maintenance.Create(ctx, mw); err != nil {
		return nil, err
	}
	if err := r.Maintenance.SetMonitors(ctx, mw.ID, ids); err != nil {
		// Reporting success with no links would be the "stub that returns
		// success" failure: the window would suppress nothing. Drop the shell
		// so the caller can retry cleanly.
		if delErr := r.Maintenance.Delete(ctx, mw.ID); delErr != nil {
			slog.ErrorContext(ctx, "MCP admin maintenance rollback failed", "maintenance_id", mw.ID, "error", delErr)
		}
		return nil, err
	}
	r.Maintenance.NotifyScheduled(ctx, mw, ids)
	return maintenanceCreatedView{ID: mw.ID, Title: mw.Title, Start: start.Format(time.RFC3339), End: end.Format(time.RFC3339), MonitorIDs: ids}, nil
}

func (r *Reads) setExtensionAccess(ctx context.Context, p principal, a setExtensionAccessArgs) (any, error) {
	if r.Access == nil || r.CatalogReads.Extensions == nil {
		return nil, domain.ErrInternal
	}
	if a.UserID <= 0 || !domain.ValidExtensionID(a.ExtensionID) {
		return nil, errInvalid
	}
	level := domain.ExtensionLevel(strings.ToLower(strings.TrimSpace(a.Level)))
	revoke := level == "none"
	if !revoke && !level.AtLeast(domain.ExtensionView) {
		return nil, errInvalid
	}
	// Only deployed extensions are addressable, so a typo cannot persist a
	// grant that silently confers nothing.
	entries, err := r.CatalogReads.Extensions.VisibleCatalog(ctx, p.UserID)
	if err != nil {
		return nil, err
	}
	deployed := false
	for _, entry := range entries {
		if entry.ID == a.ExtensionID {
			deployed = true
			break
		}
	}
	if !deployed {
		return nil, errHidden
	}
	// One atomic exact mutation: it re-checks live admin authority, records this
	// administrator as granted_by on the changed row and its audit entry, and
	// leaves every other grant and its original attribution untouched.
	apply := level
	if revoke {
		apply = ""
	}
	grants, err := r.Access.SetExtensionAccess(ctx, p.UserID, a.UserID, a.ExtensionID, apply)
	if err != nil {
		return nil, err
	}
	result := extensionAccessResult{
		UserID:        a.UserID,
		ExtensionID:   a.ExtensionID,
		Level:         string(level),
		WildcardLevel: "none",
		Grants:        make([]extensionGrantSummary, 0, len(grants)),
	}
	if revoke {
		result.Level = "none"
	}
	for _, g := range grants {
		if g.ExtensionID == "*" {
			result.WildcardLevel = string(g.Level)
		}
		result.Grants = append(result.Grants, extensionGrantSummary{ExtensionID: g.ExtensionID, Level: g.Level})
	}
	return result, nil
}

func utcOrNil(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	utc := t.UTC()
	return &utc
}
