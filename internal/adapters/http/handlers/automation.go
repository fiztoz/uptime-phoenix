package handlers

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

// AutomationHandlers are the signed-in owner's routes for MCP write access
// (L01): make an enrolled key, review a plan a key prepared, cancel it, and
// approve it with a passkey. The routes are always registered. While
// MCP_AUTOMATION_ENABLED is off, enrolling and approving answer a typed 404;
// reading, canceling and revoking stay available so an owner can always end
// what exists.
type AutomationHandlers struct {
	enabled     bool
	enrollments *services.AutomationEnrollments
	reviews     *services.AutomationReviews
}

// NewAutomationHandlers wires the routes. Nil services answer unavailable.
func NewAutomationHandlers(enabled bool, enrollments *services.AutomationEnrollments, reviews *services.AutomationReviews) *AutomationHandlers {
	return &AutomationHandlers{enabled: enabled, enrollments: enrollments, reviews: reviews}
}

// AutomationPlanResponse is one plan as its owner reviews it.
type AutomationPlanResponse struct {
	OperationID   string          `json:"operation_id"`
	State         string          `json:"state"`
	Action        string          `json:"action"`
	KeyID         int64           `json:"key_id"`
	GroupID       *int64          `json:"group_id,omitempty"`
	Changes       json.RawMessage `json:"changes"`
	CreatedAt     time.Time       `json:"created_at"`
	ExpiresAt     time.Time       `json:"expires_at"`
	SettledAt     *time.Time      `json:"settled_at,omitempty"`
	InvalidReason string          `json:"invalid_reason,omitempty"`
	MonitorID     int64           `json:"monitor_id,omitempty"`
	// CanApprove is false when the server cannot apply plans right now.
	CanApprove bool `json:"can_approve"`
}

// AutomationEnrollmentResponse is one enrolled key in settings.
type AutomationEnrollmentResponse struct {
	ID            int64      `json:"id"`
	KeyID         int64      `json:"key_id"`
	KeyName       string     `json:"key_name"`
	Actions       []string   `json:"actions"`
	GroupIDs      []int64    `json:"group_ids"`
	CreatedAt     time.Time  `json:"created_at"`
	ExpiresAt     time.Time  `json:"expires_at"`
	RevokedAt     *time.Time `json:"revoked_at,omitempty"`
	KeyLastUsedAt *time.Time `json:"key_last_used_at,omitempty"`
}

// AutomationEnrollmentListResponse also says whether enrolling is switched on.
type AutomationEnrollmentListResponse struct {
	Enabled     bool                           `json:"enabled"`
	MaxDays     int                            `json:"max_days"`
	MaxGroups   int                            `json:"max_groups"`
	Enrollments []AutomationEnrollmentResponse `json:"enrollments"`
}

// AutomationPasskeyBeginResponse carries the browser's passkey options.
type AutomationPasskeyBeginResponse struct {
	PublicKey json.RawMessage `json:"publicKey"`
	ExpiresAt time.Time       `json:"expires_at"`
}

// AutomationApproveRequest is the passkey answer for one plan.
type AutomationApproveRequest struct {
	Credential json.RawMessage `json:"credential"`
}

// AutomationApproveResponse is the receipt of an applied plan.
type AutomationApproveResponse struct {
	OperationID string    `json:"operation_id"`
	MonitorID   int64     `json:"monitor_id"`
	AppliedAt   time.Time `json:"applied_at"`
}

// AutomationEnrollRequest is the owner's choice plus the passkey answer.
type AutomationEnrollRequest struct {
	Name       string          `json:"name"`
	GroupIDs   []int64         `json:"group_ids"`
	Days       int             `json:"days"`
	Credential json.RawMessage `json:"credential"`
}

// AutomationEnrollResponse returns the new key in plain text, once.
type AutomationEnrollResponse struct {
	Key        string                       `json:"key"`
	Enrollment AutomationEnrollmentResponse `json:"enrollment"`
}

func automationDisabled(c echo.Context) error {
	return c.JSON(http.StatusNotFound, errorBody("MCP automation is not enabled on this server"))
}

// mapAutomationError explains refusals the owner can act on and hides the rest.
func mapAutomationError(c echo.Context, err error) error {
	var denied *domain.ProposalDenied
	switch {
	case errors.As(err, &denied):
		return c.JSON(http.StatusForbidden, errorBody(denied.Reason))
	case errors.Is(err, ports.ErrConflict), errors.Is(err, domain.ErrConflict):
		return c.JSON(http.StatusConflict, errorBody("this plan has already ended; ask for a new one"))
	case errors.Is(err, ports.ErrNotFound):
		return c.JSON(http.StatusNotFound, errorBody("not found"))
	case errors.Is(err, services.ErrWebAuthnChallenge):
		// Not 401: the session is fine, only this passkey answer failed, and a
		// 401 would sign the owner out and lose what they were doing.
		return c.JSON(http.StatusBadRequest, errorBody("the passkey check failed or took too long; try again"))
	default:
		return mapAuthError(c, err)
	}
}

func (h *AutomationHandlers) owner(c echo.Context) (int64, bool) {
	if h == nil || h.reviews == nil || h.enrollments == nil {
		return 0, false
	}
	return userIDFromContext(c)
}

func planResponse(op domain.AutomationOperation, canApprove bool) AutomationPlanResponse {
	out := AutomationPlanResponse{
		OperationID: op.OperationID, State: string(op.State), Action: string(op.Action), KeyID: op.KeyID,
		GroupID: op.Target.GroupID, Changes: json.RawMessage(op.Command), CreatedAt: op.CreatedAt.UTC(),
		ExpiresAt: op.ExpiresAt.UTC(), SettledAt: op.SettledAt, InvalidReason: op.InvalidReason,
		CanApprove: canApprove && op.State == domain.OperationPending,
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

func enrollmentResponse(s domain.AutomationEnrollmentSummary) AutomationEnrollmentResponse {
	e := s.Enrollment
	actions := make([]string, len(e.Actions))
	for i, a := range e.Actions {
		actions[i] = string(a)
	}
	groups := e.GroupIDs
	if groups == nil {
		groups = []int64{}
	}
	return AutomationEnrollmentResponse{
		ID: e.ID, KeyID: e.KeyID, KeyName: s.KeyName, Actions: actions, GroupIDs: groups,
		CreatedAt: s.CreatedAt, ExpiresAt: e.ExpiresAt.UTC(), RevokedAt: e.RevokedAt, KeyLastUsedAt: s.KeyLastUsedAt,
	}
}

// GetPlan handles GET /api/automation/operations/:id.
func (h *AutomationHandlers) GetPlan(c echo.Context) error {
	userID, ok := h.owner(c)
	if !ok {
		return unauthenticated(c)
	}
	op, err := h.reviews.Plan(c.Request().Context(), userID, c.Param("id"))
	if err != nil {
		return mapAutomationError(c, err)
	}
	return c.JSON(http.StatusOK, planResponse(op, h.enabled))
}

// CancelPlan handles POST /api/automation/operations/:id/cancel.
func (h *AutomationHandlers) CancelPlan(c echo.Context) error {
	userID, ok := h.owner(c)
	if !ok {
		return unauthenticated(c)
	}
	ctx := c.Request().Context()
	if err := h.reviews.Cancel(ctx, userID, c.Param("id")); err != nil {
		return mapAutomationError(c, err)
	}
	op, err := h.reviews.Plan(ctx, userID, c.Param("id"))
	if err != nil {
		return mapAutomationError(c, err)
	}
	return c.JSON(http.StatusOK, planResponse(op, h.enabled))
}

// BeginApproval handles POST /api/automation/operations/:id/approve/begin.
func (h *AutomationHandlers) BeginApproval(c echo.Context) error {
	userID, ok := h.owner(c)
	if !ok {
		return unauthenticated(c)
	}
	if !h.enabled {
		return automationDisabled(c)
	}
	options, expires, err := h.reviews.BeginApproval(c.Request().Context(), userID, bearerToken(c.Request()), c.Param("id"))
	if err != nil {
		return mapAutomationError(c, err)
	}
	publicKey, err := browserPublicKeyOptions(options)
	if err != nil {
		return c.JSON(http.StatusInternalServerError, errorBody("could not start passkey verification"))
	}
	return c.JSON(http.StatusOK, AutomationPasskeyBeginResponse{PublicKey: publicKey, ExpiresAt: expires.UTC()})
}

// FinishApproval handles POST /api/automation/operations/:id/approve/finish.
// It verifies the passkey answer and applies the plan in one commit.
func (h *AutomationHandlers) FinishApproval(c echo.Context) error {
	userID, ok := h.owner(c)
	if !ok {
		return unauthenticated(c)
	}
	if !h.enabled {
		return automationDisabled(c)
	}
	var req AutomationApproveRequest
	if err := c.Bind(&req); err != nil || len(req.Credential) == 0 {
		return badRequest(c, "credential is required")
	}
	receipt, err := h.reviews.Approve(c.Request().Context(), userID, bearerToken(c.Request()), c.Param("id"), req.Credential)
	if err != nil {
		return mapAutomationError(c, err)
	}
	return c.JSON(http.StatusOK, AutomationApproveResponse{
		OperationID: receipt.OperationID, MonitorID: receipt.MonitorID, AppliedAt: receipt.AppliedAt.UTC(),
	})
}

// ListEnrollments handles GET /api/automation/enrollments.
func (h *AutomationHandlers) ListEnrollments(c echo.Context) error {
	userID, ok := h.owner(c)
	if !ok {
		return unauthenticated(c)
	}
	list, err := h.enrollments.ListEnrollments(c.Request().Context(), userID)
	if err != nil {
		return mapAutomationError(c, err)
	}
	out := AutomationEnrollmentListResponse{
		Enabled: h.enabled, MaxDays: services.MaxAutomationEnrollmentDays, MaxGroups: services.MaxAutomationEnrollmentGroups,
		Enrollments: make([]AutomationEnrollmentResponse, 0, len(list)),
	}
	for _, s := range list {
		out.Enrollments = append(out.Enrollments, enrollmentResponse(s))
	}
	return c.JSON(http.StatusOK, out)
}

// BeginEnrollment handles POST /api/automation/enrollments/begin. The body
// names the key, folders and days; the passkey answer is bound to them.
func (h *AutomationHandlers) BeginEnrollment(c echo.Context) error {
	userID, ok := h.owner(c)
	if !ok {
		return unauthenticated(c)
	}
	if !h.enabled {
		return automationDisabled(c)
	}
	var req AutomationEnrollRequest
	if err := c.Bind(&req); err != nil {
		return badRequest(c, "invalid request body")
	}
	options, expires, err := h.enrollments.BeginEnrollment(c.Request().Context(), userID, bearerToken(c.Request()),
		services.AutomationEnrollmentRequest{Name: req.Name, GroupIDs: req.GroupIDs, Days: req.Days})
	if err != nil {
		return mapAutomationError(c, err)
	}
	publicKey, err := browserPublicKeyOptions(options)
	if err != nil {
		return c.JSON(http.StatusInternalServerError, errorBody("could not start passkey verification"))
	}
	return c.JSON(http.StatusOK, AutomationPasskeyBeginResponse{PublicKey: publicKey, ExpiresAt: expires.UTC()})
}

// FinishEnrollment handles POST /api/automation/enrollments/finish. The
// response is the only time the key is shown.
func (h *AutomationHandlers) FinishEnrollment(c echo.Context) error {
	userID, ok := h.owner(c)
	if !ok {
		return unauthenticated(c)
	}
	if !h.enabled {
		return automationDisabled(c)
	}
	var req AutomationEnrollRequest
	if err := c.Bind(&req); err != nil || len(req.Credential) == 0 {
		return badRequest(c, "credential is required")
	}
	plaintext, summary, err := h.enrollments.FinishEnrollment(c.Request().Context(), userID, bearerToken(c.Request()),
		services.AutomationEnrollmentRequest{Name: req.Name, GroupIDs: req.GroupIDs, Days: req.Days}, req.Credential)
	if err != nil {
		return mapAutomationError(c, err)
	}
	c.Response().Header().Set("Cache-Control", "no-store")
	return c.JSON(http.StatusCreated, AutomationEnrollResponse{Key: plaintext, Enrollment: enrollmentResponse(summary)})
}

// RevokeEnrollment handles DELETE /api/automation/enrollments/:id. Ending an
// enrollment needs no passkey and works while automation is switched off.
func (h *AutomationHandlers) RevokeEnrollment(c echo.Context) error {
	userID, ok := h.owner(c)
	if !ok {
		return unauthenticated(c)
	}
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || id <= 0 {
		return badRequest(c, "invalid enrollment id")
	}
	if err := h.enrollments.RevokeEnrollment(c.Request().Context(), userID, id); err != nil {
		return mapAutomationError(c, err)
	}
	return c.NoContent(http.StatusNoContent)
}
