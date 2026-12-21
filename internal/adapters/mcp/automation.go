package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

// AutomationReviewPath is where the owner reviews and approves a plan in the
// Phoenix UI. The operation ID is appended.
const AutomationReviewPath = "/automation/operations/"

type prepareCreateArgs struct {
	RequestID           string   `json:"request_id" jsonschema:"Your idempotency key, 1 to 128 visible ASCII characters. The same request within 24 hours returns the same plan."`
	GroupID             int64    `json:"group_id" jsonschema:"Folder (monitor group) to create the monitor in. It must be a folder this key is enrolled for."`
	Name                string   `json:"name" jsonschema:"Monitor name, at most 150 characters."`
	URL                 string   `json:"url" jsonschema:"Absolute http or https URL. User names, passwords, query strings and fragments are refused."`
	Method              string   `json:"method,omitempty" jsonschema:"GET or HEAD. Default GET."`
	Description         string   `json:"description,omitempty" jsonschema:"Optional description, at most 1000 characters."`
	Interval            *int     `json:"interval,omitempty" jsonschema:"Seconds between checks, 1 to 86400. Default 60."`
	Timeout             *float64 `json:"timeout,omitempty" jsonschema:"Seconds before a check fails; less than interval. Default the smaller of 30 and 80% of interval."`
	MaxRetries          *int     `json:"max_retries,omitempty" jsonschema:"Retries before DOWN, 0 to 10. Default 0."`
	RetryInterval       *int     `json:"retry_interval,omitempty" jsonschema:"Seconds between retries. Default 0."`
	AcceptedStatusCodes []string `json:"accepted_status_codes,omitempty" jsonschema:"Up to 10 codes or ranges such as 200 or 200-299. Default 200-299."`
}

// fields turns the typed arguments into the JSON-shaped map the domain
// normalizer reads, so MCP and any later REST caller share one validator.
func (a prepareCreateArgs) fields() map[string]any {
	raw := map[string]any{"name": a.Name, "url": a.URL}
	if a.Method != "" {
		raw["method"] = a.Method
	}
	if a.Description != "" {
		raw["description"] = a.Description
	}
	for key, v := range map[string]*int{"interval": a.Interval, "max_retries": a.MaxRetries, "retry_interval": a.RetryInterval} {
		if v != nil {
			raw[key] = float64(*v)
		}
	}
	if a.Timeout != nil {
		raw["timeout"] = *a.Timeout
	}
	if len(a.AcceptedStatusCodes) > 0 {
		codes := make([]any, len(a.AcceptedStatusCodes))
		for i, c := range a.AcceptedStatusCodes {
			codes[i] = c
		}
		raw["accepted_status_codes"] = codes
	}
	return raw
}

type planStatusArgs struct {
	OperationID string `json:"operation_id" jsonschema:"The operation_id returned when the plan was prepared."`
}

// planView is what a key sees of its own plan. It never carries the owner's
// session, a challenge or an assertion.
type planView struct {
	OperationID string         `json:"operation_id"`
	State       string         `json:"state"`
	Replay      bool           `json:"replay,omitempty"`
	GroupID     int64          `json:"group_id"`
	Changes     map[string]any `json:"changes"`
	ExpiresAt   string         `json:"expires_at"`
	ReviewPath  string         `json:"review_path"`
	MonitorID   int64          `json:"monitor_id,omitempty"`
	Note        string         `json:"note"`
}

func newPlanView(op domain.AutomationOperation, replay bool) planView {
	v := planView{
		OperationID: op.OperationID, State: string(op.State), Replay: replay,
		ExpiresAt: op.ExpiresAt.UTC().Format(time.RFC3339), ReviewPath: AutomationReviewPath + op.OperationID,
	}
	if op.Target.GroupID != nil {
		v.GroupID = *op.Target.GroupID
	}
	_ = json.Unmarshal([]byte(op.Command), &v.Changes)
	switch op.State {
	case domain.OperationPending:
		v.Note = "Nothing has changed yet. The key's owner must open review_path in Phoenix and approve with a passkey before expires_at; the monitor is then created paused."
	case domain.OperationApplied:
		var receipt struct {
			MonitorID int64 `json:"monitor_id"`
		}
		if json.Unmarshal([]byte(op.Receipt), &receipt) == nil {
			v.MonitorID = receipt.MonitorID
		}
		v.Note = "The owner approved this plan. The monitor was created paused."
	default:
		v.Note = "This plan ended without any change. Prepare a new plan with a new request_id if it is still needed."
	}
	return v
}

// keyEnrolled reports whether the presented key was ever enrolled. A lookup
// failure counts as enrolled, so the older direct admin tools stay hidden
// rather than appearing on an error.
func (r *Reads) keyEnrolled(ctx context.Context, p principal) bool {
	if p.Key == nil || r.Automation == nil {
		return false
	}
	enrolled, err := r.Automation.Enrolled(ctx, p.Key.ID)
	return err != nil || enrolled
}

// canPropose gates registration of the proposal tools: automation switched
// on, an API key with the full mcp scope, and an enrollment for that key. The
// service rechecks the enrollment and the owner's live rights on every call.
func (r *Reads) canPropose(ctx context.Context, p principal) bool {
	if r == nil || !r.AutomationEnabled || r.Automation == nil || p.UserID <= 0 || p.OAuth != nil ||
		p.Key == nil || !slices.Contains(p.Key.Scopes, domain.MCPAutomationScope) {
		return false
	}
	enrolled, err := r.Automation.Enrolled(ctx, p.Key.ID)
	return err == nil && enrolled
}

// mapProposalError tells the key why a plan was refused when the reason is
// about its own enrollment, and hides everything else like the read tools.
func mapProposalError(err error) error {
	var denied *domain.ProposalDenied
	switch {
	case errors.As(err, &denied):
		return errors.New("permission denied: " + denied.Reason)
	case errors.Is(err, domain.ErrUnauthorized):
		return errDenied
	case errors.Is(err, domain.ErrAutomationPlanLimit):
		return errors.New("this key has too many plans waiting or prepared in the last hour; ask the owner to approve or cancel some, then try again")
	case errors.Is(err, ports.ErrConflict), errors.Is(err, domain.ErrConflict):
		return errors.New("request_id was already used for a different plan; use a new request_id")
	case errors.Is(err, domain.ErrValidation):
		return err
	case errors.Is(err, ports.ErrNotFound), errors.Is(err, domain.ErrNotFound):
		return errHidden
	default:
		return errors.New("automation unavailable")
	}
}

func registerAutomation(s *sdk.Server, r *Reads, p principal) {
	notDestructive, closed := new(false), new(false)
	sdk.AddTool(s, &sdk.Tool{
		Name: "phoenix_prepare_create_monitor",
		Description: "Prepare a plan to create one paused HTTP monitor in an enrolled folder. This changes nothing: " +
			"the key's owner must approve the plan in Phoenix with a passkey within 5 minutes. Returns the plan and its review_path.",
		Annotations: &sdk.ToolAnnotations{IdempotentHint: true, DestructiveHint: notDestructive, OpenWorldHint: closed},
	}, func(ctx context.Context, _ *sdk.CallToolRequest, a prepareCreateArgs) (*sdk.CallToolResult, any, error) {
		ctx = services.WithLiveAccess(ctx)
		audit := []any{"user_id", p.UserID, "key_id", p.keyID(), "tool", "phoenix_prepare_create_monitor", "group_id", a.GroupID}
		if !r.canPropose(ctx, p) {
			slog.WarnContext(ctx, "MCP automation proposal", append(audit, "outcome", "denied")...)
			return nil, nil, errDenied
		}
		op, replay, err := r.Automation.PrepareCreate(ctx, p.UserID, *p.Key, domain.TransportMCP, a.RequestID, a.GroupID, a.fields())
		if err != nil {
			slog.WarnContext(ctx, "MCP automation proposal", append(audit, "outcome", "refused")...)
			return nil, nil, mapProposalError(err)
		}
		slog.InfoContext(ctx, "MCP automation proposal", append(audit, "operation_id", op.OperationID, "replay", replay, "outcome", "prepared")...)
		return nil, newPlanView(op, replay), nil
	})
	readTool(s, "phoenix_get_plan",
		"Read the state of a plan this key prepared: pending_confirmation, applied (with monitor_id), or a state that ended it without any change.",
		func(ctx context.Context, a planStatusArgs) (planView, error) {
			if !r.canPropose(ctx, p) {
				return planView{}, errDenied
			}
			op, err := r.Automation.PlanForKey(ctx, p.UserID, p.Key.ID, a.OperationID)
			if err != nil {
				return planView{}, err
			}
			return newPlanView(op, false), nil
		})
}
