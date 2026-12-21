package handlers

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

// automationReviewPath is where the owner reviews a plan in the Phoenix UI.
const automationReviewPath = "/automation/operations/"

// maxAutomationPlanBody bounds a REST plan request: the command limit plus
// room for the request ID and folder.
const maxAutomationPlanBody = domain.AutomationCommandMaxBytes + 1024

// AutomationRESTHandlers let a key made through owner self-enrollment prepare
// plans over REST, the twin of the phoenix_prepare_create_monitor MCP tool
// (L01). A plan changes nothing until the owner approves it in Phoenix with a
// passkey. Only an API key with the mcp:automation scope is accepted; a
// signed-in session, a plain mcp key and a REST write key are refused. While
// MCP_AUTOMATION_ENABLED is off every route answers a typed 404.
type AutomationRESTHandlers struct {
	enabled   bool
	proposals *services.AutomationProposals
}

// NewAutomationRESTHandlers wires the REST prepare routes.
func NewAutomationRESTHandlers(enabled bool, proposals *services.AutomationProposals) *AutomationRESTHandlers {
	return &AutomationRESTHandlers{enabled: enabled, proposals: proposals}
}

// AutomationRESTPlanResponse is what a key sees of its own plan. It never
// carries the owner's session, a challenge or an assertion.
type AutomationRESTPlanResponse struct {
	OperationID string          `json:"operation_id"`
	State       string          `json:"state"`
	Replay      bool            `json:"replay,omitempty"`
	GroupID     int64           `json:"group_id"`
	Changes     json.RawMessage `json:"changes"`
	ExpiresAt   time.Time       `json:"expires_at"`
	ReviewPath  string          `json:"review_path"`
	MonitorID   int64           `json:"monitor_id,omitempty"`
}

func restPlanResponse(op domain.AutomationOperation, replay bool) AutomationRESTPlanResponse {
	out := AutomationRESTPlanResponse{
		OperationID: op.OperationID, State: string(op.State), Replay: replay,
		Changes: json.RawMessage(op.Command), ExpiresAt: op.ExpiresAt.UTC(),
		ReviewPath: automationReviewPath + op.OperationID,
	}
	if op.Target.GroupID != nil {
		out.GroupID = *op.Target.GroupID
	}
	if !json.Valid(out.Changes) {
		out.Changes = json.RawMessage("{}")
	}
	if op.State == domain.OperationApplied {
		var receipt struct {
			MonitorID int64 `json:"monitor_id"`
		}
		if json.Unmarshal([]byte(op.Receipt), &receipt) == nil {
			out.MonitorID = receipt.MonitorID
		}
	}
	return out
}

// automationKey returns the caller when it is an API key with the automation
// scope, or writes the refusal.
func (h *AutomationRESTHandlers) automationKey(c echo.Context) (int64, domain.APIKeyPrincipal, bool, error) {
	if h == nil || h.proposals == nil || !h.enabled {
		return 0, domain.APIKeyPrincipal{}, false, automationDisabled(c)
	}
	userID, ok := userIDFromContext(c)
	if !ok {
		return 0, domain.APIKeyPrincipal{}, false, unauthenticated(c)
	}
	key, ok := c.Get(ContextAPIKeyKey).(domain.APIKeyPrincipal)
	if !ok || !slices.Contains(key.Scopes, domain.MCPAutomationScope) {
		return 0, domain.APIKeyPrincipal{}, false,
			c.JSON(http.StatusForbidden, errorBody("only a key made through automation enrollment can prepare plans"))
	}
	return userID, key, true, nil
}

func mapAutomationRESTError(c echo.Context, err error) error {
	var denied *domain.ProposalDenied
	switch {
	case errors.As(err, &denied):
		return c.JSON(http.StatusForbidden, errorBody("permission denied: "+denied.Reason))
	case errors.Is(err, domain.ErrAutomationPlanLimit):
		return c.JSON(http.StatusTooManyRequests, errorBody("this key has too many plans waiting or prepared in the last hour; ask the owner to approve or cancel some, then try again"))
	case errors.Is(err, domain.ErrUnauthorized):
		return c.JSON(http.StatusForbidden, errorBody("permission denied"))
	case errors.Is(err, ports.ErrConflict), errors.Is(err, domain.ErrConflict):
		return c.JSON(http.StatusConflict, errorBody("request_id was already used for a different plan; use a new request_id"))
	case errors.Is(err, domain.ErrValidation):
		return c.JSON(http.StatusBadRequest, errorBody(err.Error()))
	case errors.Is(err, ports.ErrNotFound), errors.Is(err, domain.ErrNotFound):
		return c.JSON(http.StatusNotFound, errorBody("not found"))
	default:
		return c.JSON(http.StatusInternalServerError, errorBody("automation unavailable"))
	}
}

// PrepareMonitor handles POST /api/automation/v1/plans/monitors. The body is
// request_id, group_id and the same monitor fields as the MCP tool. It answers
// 201 with a new plan, or 200 with replay true for a repeated request.
func (h *AutomationRESTHandlers) PrepareMonitor(c echo.Context) error {
	userID, key, ok, err := h.automationKey(c)
	if !ok {
		return err
	}
	body, err := io.ReadAll(io.LimitReader(c.Request().Body, maxAutomationPlanBody+1))
	if err != nil || len(body) > maxAutomationPlanBody {
		return badRequest(c, "request body is missing or too large")
	}
	var raw map[string]any
	if err := json.Unmarshal(body, &raw); err != nil || raw == nil {
		return badRequest(c, "request body must be a JSON object")
	}
	requestID, _ := raw["request_id"].(string)
	group, _ := raw["group_id"].(float64)
	delete(raw, "request_id")
	delete(raw, "group_id")
	if requestID == "" || group <= 0 || group != float64(int64(group)) {
		return badRequest(c, "request_id and a whole-number group_id are required")
	}
	op, replay, err := h.proposals.PrepareCreate(c.Request().Context(), userID, key, domain.TransportREST, requestID, int64(group), raw)
	if err != nil {
		return mapAutomationRESTError(c, err)
	}
	status := http.StatusCreated
	if replay {
		status = http.StatusOK
	}
	return c.JSON(status, restPlanResponse(op, replay))
}

// GetPlan handles GET /api/automation/v1/plans/:id for the key's own plan.
func (h *AutomationRESTHandlers) GetPlan(c echo.Context) error {
	userID, key, ok, err := h.automationKey(c)
	if !ok {
		return err
	}
	op, err := h.proposals.PlanForKey(c.Request().Context(), userID, key.ID, c.Param("id"))
	if err != nil {
		return mapAutomationRESTError(c, err)
	}
	return c.JSON(http.StatusOK, restPlanResponse(op, false))
}
