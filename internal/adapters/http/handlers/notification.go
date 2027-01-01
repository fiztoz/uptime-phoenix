package handlers

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"

	"github.com/labstack/echo/v4"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

// errNotificationNotFound is the client-facing message used whenever a
// notification does not exist or the caller may not see it. Reusing one message
// avoids leaking whether the id exists (same pattern as errMaintenanceNotFound).
const errNotificationNotFound = "notification not found"

// NotificationHandlers groups the notification CRUD endpoints and
// monitor-assignment endpoints behind a single receiver.
//
// RBAC. Notifications are install-wide objects, not per-owner ones:
//
//   - Admins and users holding can_manage_notifications may create, update,
//     delete and test ANY notification, whoever created it. A capability holder who
//     could not touch the notifications the admin created would hold a useless
//     grant, so ownership is deliberately NOT a gate on this resource.
//   - Everyone else gets a read-only view restricted to the notifications attached
//     to monitors they can see.
//
// The capability gate on the mutating routes is applied by
// middleware.RequireCapability in the router; the checks in these handlers are the
// second layer. The read paths do their own scoping, because middleware can reject
// a request but cannot narrow a result set.
type NotificationHandlers struct {
	svc    *services.NotificationService
	access *services.AccessService
}

// NewNotificationHandlers creates handlers bound to the supplied services.
func NewNotificationHandlers(svc *services.NotificationService, access *services.AccessService) *NotificationHandlers {
	return &NotificationHandlers{svc: svc, access: access}
}

// canManage reports whether the caller may mutate notifications (admin, or holder
// of can_manage_notifications). It writes no response: a mutation turns a false
// into a 403, while a read path turns it into a narrower result set.
func (h *NotificationHandlers) canManage(c echo.Context, userID int64) (bool, error) {
	if h.access == nil {
		return false, nil // fail closed
	}
	return h.access.CanManageNotifications(c.Request().Context(), userID)
}

// requireManageNotifications is the in-handler half of the capability gate. On
// denial it writes the 403 and returns errAccessDenied, which callers MUST
// propagate (see monitor_access.go for why returning nil there was a real bug).
func (h *NotificationHandlers) requireManageNotifications(c echo.Context) (int64, error) {
	userID, ok := userIDFromContext(c)
	if !ok {
		_ = unauthenticated(c)
		return 0, errAccessDenied
	}
	allowed, err := h.canManage(c, userID)
	if err != nil || !allowed {
		_ = c.JSON(http.StatusForbidden, errorBody("insufficient permissions"))
		return 0, errAccessDenied
	}
	return userID, nil
}

// --- Request / response DTOs ---------------------------------------------

// CreateNotificationRequest is the body of POST /api/notifications.
type CreateNotificationRequest struct {
	Name          string         `json:"name"`
	Type          string         `json:"type"`
	Active        *bool          `json:"active"`
	IsDefault     bool           `json:"is_default"`
	IncludeAckURL *bool          `json:"include_ack_url"`
	TemplateID    *int64         `json:"template_id"`
	Config        map[string]any `json:"config"`
}

// UpdateNotificationRequest is the body of PUT /api/notifications/:id.
type UpdateNotificationRequest struct {
	Name          string         `json:"name"`
	Active        *bool          `json:"active"`
	IsDefault     *bool          `json:"is_default"`
	IncludeAckURL *bool          `json:"include_ack_url"`
	TemplateID    *int64         `json:"template_id"`
	Config        map[string]any `json:"config"`
}

// NotificationView is the wire shape of domain.Notification.
type NotificationView struct {
	ID            int64          `json:"id"`
	UserID        int64          `json:"user_id"`
	Name          string         `json:"name"`
	Type          string         `json:"type"`
	Active        bool           `json:"active"`
	IsDefault     bool           `json:"is_default"`
	IncludeAckURL bool           `json:"include_ack_url"`
	TemplateID    *int64         `json:"template_id"`
	Config        map[string]any `json:"config"`
	CreatedAt     string         `json:"created_at"`
	UpdatedAt     string         `json:"updated_at"`
}

// MonitorNotificationView is the wire shape of a monitor↔notification link: the
// notification plus the link-specific include_target flag.
type MonitorNotificationView struct {
	*NotificationView
	IncludeTarget bool `json:"include_target"`
}

// NotificationMonitorAssignmentView is one monitor attached to a notification.
type NotificationMonitorAssignmentView struct {
	ID            int64  `json:"id"`
	Name          string `json:"name"`
	IncludeTarget bool   `json:"include_target"`
}

// NotificationGroupAssignmentView is one folder attached to a notification.
type NotificationGroupAssignmentView struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

// NotificationAssignmentsView is the wire shape of
// GET /api/notifications/:id/assignments — only direct attachments. Probes are
// the ones whose own alert list contains the notification. Probe
// administration is admin-only, so other callers get an empty list.
type NotificationAssignmentsView struct {
	Monitors []NotificationMonitorAssignmentView `json:"monitors"`
	Groups   []NotificationGroupAssignmentView   `json:"groups"`
	Probes   []NotificationProbeAssignmentView   `json:"probes"`
}

// NotificationProbeAssignmentView names one probe that alerts this channel.
type NotificationProbeAssignmentView struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

func toNotificationAssignmentsView(v *services.NotificationAssignmentView) NotificationAssignmentsView {
	if v == nil {
		return NotificationAssignmentsView{
			Monitors: []NotificationMonitorAssignmentView{},
			Groups:   []NotificationGroupAssignmentView{},
			Probes:   []NotificationProbeAssignmentView{},
		}
	}
	out := NotificationAssignmentsView{
		Monitors: make([]NotificationMonitorAssignmentView, 0, len(v.Monitors)),
		Groups:   make([]NotificationGroupAssignmentView, 0, len(v.Groups)),
		Probes:   make([]NotificationProbeAssignmentView, 0, len(v.Probes)),
	}
	for _, p := range v.Probes {
		out.Probes = append(out.Probes, NotificationProbeAssignmentView{ID: p.ProbeID, Name: p.Name})
	}
	for _, m := range v.Monitors {
		out.Monitors = append(out.Monitors, NotificationMonitorAssignmentView{
			ID:            m.ID,
			Name:          m.Name,
			IncludeTarget: m.IncludeTarget,
		})
	}
	for _, g := range v.Groups {
		out.Groups = append(out.Groups, NotificationGroupAssignmentView{
			ID:   g.ID,
			Name: g.Name,
		})
	}
	return out
}

// toNotificationView projects a notification. Credential config values
// (delivery URLs, tokens, passwords) are write-only for every caller and come
// back as domain.SecretConfigPlaceholder (issue #89).
func toNotificationView(n *domain.Notification) *NotificationView {
	if n == nil {
		return nil
	}
	return &NotificationView{
		ID:            n.ID,
		UserID:        n.UserID,
		Name:          n.Name,
		Type:          n.Type,
		Active:        n.Active,
		IsDefault:     n.IsDefault,
		IncludeAckURL: n.IncludeAckURL,
		TemplateID:    n.TemplateID,
		Config:        domain.RedactNotificationConfig(n.Config),
		CreatedAt:     n.CreatedAt.UTC().Format("2006-01-02T15:04:05Z"),
		UpdatedAt:     n.UpdatedAt.UTC().Format("2006-01-02T15:04:05Z"),
	}
}

// --- Notification CRUD ---------------------------------------------------

// Create handles POST /api/notifications. Requires can_manage_notifications
// (admins hold it implicitly).
func (h *NotificationHandlers) Create(c echo.Context) error {
	userID, err := h.requireManageNotifications(c)
	if err != nil {
		return err
	}

	var req CreateNotificationRequest
	if err := c.Bind(&req); err != nil {
		return badRequest(c, "invalid request body")
	}
	if req.Name == "" {
		return badRequest(c, "name is required")
	}
	if err := domain.ValidateConfigName(req.Name); err != nil {
		return badRequest(c, err.Error())
	}
	if req.Type == "" {
		return badRequest(c, "type is required")
	}
	if domain.ConfigHasSecretPlaceholder(req.Config) {
		return badRequest(c, "invalid config: "+domain.SecretConfigPlaceholder+" is a masked value; send the real secret")
	}

	active := true
	if req.Active != nil {
		active = *req.Active
	}
	includeAckURL := domain.DefaultIncludeAckURL
	if req.IncludeAckURL != nil {
		includeAckURL = *req.IncludeAckURL
	}

	n := &domain.Notification{
		UserID:        userID,
		Name:          req.Name,
		Type:          req.Type,
		Active:        active,
		IsDefault:     req.IsDefault,
		IncludeAckURL: includeAckURL,
		TemplateID:    req.TemplateID,
		Config:        req.Config,
	}

	if err := h.svc.Create(c.Request().Context(), n); err != nil {
		return mapNotifError(c, err)
	}

	return c.JSON(http.StatusCreated, toNotificationView(n))
}

// List handles GET /api/notifications.
//
// Two different result sets, by capability:
//   - admin / can_manage_notifications → every notification in the install, because
//     that is exactly the set they are allowed to edit;
//   - everyone else → read-only, restricted to notifications attached to monitors
//     they can see. A user with no monitor grants gets [].
func (h *NotificationHandlers) List(c echo.Context) error {
	userID, ok := userIDFromContext(c)
	if !ok {
		return unauthenticated(c)
	}
	if h.access == nil {
		return c.JSON(http.StatusForbidden, errorBody("access control unavailable"))
	}

	manage, err := h.canManage(c, userID)
	if err != nil {
		return mapNotifError(c, err)
	}

	var notifications []*domain.Notification
	if manage {
		notifications, err = h.svc.ListAll(c.Request().Context())
	} else {
		all, visibleIDs, vErr := h.access.VisibleMonitorIDs(c.Request().Context(), userID)
		if vErr != nil {
			return mapNotifError(c, vErr)
		}
		if all {
			// all=true is admin or can_view_all_monitors. A view-all non-manager
			// does not hold can_manage, so this branch is reachable — widen to
			// the full list rather than silently showing nothing.
			notifications, err = h.svc.ListAll(c.Request().Context())
		} else {
			notifications, err = h.svc.ListForMonitors(c.Request().Context(), visibleIDs)
		}
	}
	if err != nil {
		return mapNotifError(c, err)
	}

	views := make([]*NotificationView, len(notifications))
	for i, n := range notifications {
		views[i] = toNotificationView(n)
	}
	return c.JSON(http.StatusOK, views)
}

// ListForMonitor handles GET /api/monitors/:monitorId/notifications.
// Returns the notifications assigned to a specific monitor, each carrying the
// link-specific include_target flag (used by monitor detail page).
func (h *NotificationHandlers) ListForMonitor(c echo.Context) error {
	monitorID, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		return badRequest(c, "invalid monitor id")
	}
	if err := requireMonitorViewAccess(c, h.access, monitorID); err != nil {
		return err
	}

	notifications, err := h.svc.GetByMonitorID(c.Request().Context(), monitorID)
	if err != nil {
		return mapNotifError(c, err)
	}
	links, err := h.svc.ListByMonitor(c.Request().Context(), monitorID)
	if err != nil {
		return mapNotifError(c, err)
	}
	includeByID := make(map[int64]bool, len(links))
	for _, l := range links {
		includeByID[l.NotificationID] = l.IncludeTarget
	}

	views := make([]*MonitorNotificationView, 0, len(notifications))
	for _, n := range notifications {
		includeTarget := domain.DefaultIncludeTarget
		if v, ok := includeByID[n.ID]; ok {
			includeTarget = v
		}
		views = append(views, &MonitorNotificationView{
			NotificationView: toNotificationView(n),
			IncludeTarget:    includeTarget,
		})
	}
	return c.JSON(http.StatusOK, views)
}

// canViewNotification reports whether the caller may READ one notification: they
// can manage notifications, or the notification is attached to a monitor they can
// see. Used to keep GET /:id consistent with the scoped List.
func (h *NotificationHandlers) canViewNotification(c echo.Context, userID, notifID int64) (bool, error) {
	manage, err := h.canManage(c, userID)
	if err != nil {
		return false, err
	}
	if manage {
		return true, nil
	}
	if h.access == nil {
		return false, nil
	}
	all, visibleIDs, err := h.access.VisibleMonitorIDs(c.Request().Context(), userID)
	if err != nil {
		return false, err
	}
	if all {
		return true, nil
	}
	links, err := h.svc.ListByNotification(c.Request().Context(), notifID)
	if err != nil {
		return false, err
	}
	visible := make(map[int64]bool, len(visibleIDs))
	for _, id := range visibleIDs {
		visible[id] = true
	}
	for _, l := range links {
		if visible[l.MonitorID] {
			return true, nil
		}
	}
	return false, nil
}

// GetByID handles GET /api/notifications/:id. 404 (not 403) when the caller may
// not see it, so we never confirm that a notification they cannot reach exists.
func (h *NotificationHandlers) GetByID(c echo.Context) error {
	userID, ok := userIDFromContext(c)
	if !ok {
		return unauthenticated(c)
	}

	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		return badRequest(c, "invalid notification id")
	}

	allowed, err := h.canViewNotification(c, userID, id)
	if err != nil {
		return mapNotifError(c, err)
	}
	if !allowed {
		return c.JSON(http.StatusNotFound, errorBody(errNotificationNotFound))
	}

	n, err := h.svc.GetByID(c.Request().Context(), id)
	if err != nil {
		return mapNotifError(c, err)
	}

	return c.JSON(http.StatusOK, toNotificationView(n))
}

// ListAssignments handles GET /api/notifications/:id/assignments.
//
// Read gate matches GetByID: the caller must be allowed to see the
// notification (404 otherwise). The returned monitors and folders are then
// filtered through AccessService so a capability holder never learns the
// names of monitors they cannot view — attaching already requires view
// access, and listing must not leak around that gate.
func (h *NotificationHandlers) ListAssignments(c echo.Context) error {
	userID, ok := userIDFromContext(c)
	if !ok {
		return unauthenticated(c)
	}

	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		return badRequest(c, "invalid notification id")
	}

	allowed, err := h.canViewNotification(c, userID, id)
	if err != nil {
		return mapNotifError(c, err)
	}
	if !allowed {
		return c.JSON(http.StatusNotFound, errorBody(errNotificationNotFound))
	}

	view, err := h.svc.ListAssignments(c.Request().Context(), id)
	if err != nil {
		return mapNotifError(c, err)
	}

	out := toNotificationAssignmentsView(view)
	if h.access != nil {
		admin, aErr := h.access.IsAdmin(c.Request().Context(), userID)
		if aErr != nil {
			return mapNotifError(c, aErr)
		}
		if !admin {
			out.Probes = []NotificationProbeAssignmentView{}
		}

		allMon, visMon, vErr := h.access.VisibleMonitorIDs(c.Request().Context(), userID)
		if vErr != nil {
			return mapNotifError(c, vErr)
		}
		if !allMon {
			allowedIDs := make(map[int64]bool, len(visMon))
			for _, mid := range visMon {
				allowedIDs[mid] = true
			}
			filtered := make([]NotificationMonitorAssignmentView, 0, len(out.Monitors))
			for _, m := range out.Monitors {
				if allowedIDs[m.ID] {
					filtered = append(filtered, m)
				}
			}
			out.Monitors = filtered
		}

		allGrp, visGrp, vErr := h.access.VisibleGroupIDs(c.Request().Context(), userID)
		if vErr != nil {
			return mapNotifError(c, vErr)
		}
		if !allGrp {
			allowedIDs := make(map[int64]bool, len(visGrp))
			for _, gid := range visGrp {
				allowedIDs[gid] = true
			}
			filtered := make([]NotificationGroupAssignmentView, 0, len(out.Groups))
			for _, g := range out.Groups {
				if allowedIDs[g.ID] {
					filtered = append(filtered, g)
				}
			}
			out.Groups = filtered
		}
	}

	return c.JSON(http.StatusOK, out)
}

// Update handles PUT /api/notifications/:id. Requires can_manage_notifications;
// the notification's creator is irrelevant (see the type doc), except that
// only an admin may change the config of an admin-created notification
// (requireNotificationRetarget).
func (h *NotificationHandlers) Update(c echo.Context) error {
	actorID, err := h.requireManageNotifications(c)
	if err != nil {
		return err
	}

	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		return badRequest(c, "invalid notification id")
	}

	existing, err := h.svc.GetByID(c.Request().Context(), id)
	if err != nil {
		return mapNotifError(c, err)
	}

	var req UpdateNotificationRequest
	if err := c.Bind(&req); err != nil {
		return badRequest(c, "invalid request body")
	}
	// Masked values sent back unchanged keep the stored secret; a new value
	// replaces it. The retarget check compares the restored config, so a
	// config returned with its secret placeholders is not a destination change.
	var restored map[string]any
	if req.Config != nil {
		restored = domain.RestoreSecretConfig(existing.Config, req.Config)
	}
	if err := h.requireNotificationRetarget(c, actorID, existing, restored); err != nil {
		return err
	}

	if req.Name != "" && req.Name != existing.Name {
		if err := domain.ValidateConfigName(req.Name); err != nil {
			return badRequest(c, err.Error())
		}
		existing.Name = req.Name
	}
	if req.Active != nil {
		existing.Active = *req.Active
	}
	if req.IsDefault != nil {
		existing.IsDefault = *req.IsDefault
	}
	if req.IncludeAckURL != nil {
		existing.IncludeAckURL = *req.IncludeAckURL
	}
	// PUT replaces the selectable template association. A missing or explicit
	// null template_id means "use the provider default layout".
	existing.TemplateID = req.TemplateID
	if req.Config != nil {
		existing.Config = restored
		if domain.ConfigHasSecretPlaceholder(existing.Config) {
			return badRequest(c, unresolvedPlaceholderMessage)
		}
	}

	if err := h.svc.Update(c.Request().Context(), existing); err != nil {
		return mapNotifError(c, err)
	}

	return c.JSON(http.StatusOK, toNotificationView(existing))
}

// Delete handles DELETE /api/notifications/:id. Requires can_manage_notifications.
func (h *NotificationHandlers) Delete(c echo.Context) error {
	if _, err := h.requireManageNotifications(c); err != nil {
		return err
	}

	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		return badRequest(c, "invalid notification id")
	}

	if _, err := h.svc.GetByID(c.Request().Context(), id); err != nil {
		return mapNotifError(c, err)
	}

	if err := h.svc.Delete(c.Request().Context(), id); err != nil {
		return mapNotifError(c, err)
	}

	return c.NoContent(http.StatusNoContent)
}

// --- Monitor-Notification Association ------------------------------------

// AttachToMonitor handles POST /api/notifications/:id/monitor/:monitorId.
//
// Two gates, both required: the caller must hold can_manage_notifications, AND
// must be able to VIEW the monitor. Without the second gate a capability holder
// could wire a notification onto a monitor they were never granted and start
// receiving alerts about it.
func (h *NotificationHandlers) AttachToMonitor(c echo.Context) error {
	if _, err := h.requireManageNotifications(c); err != nil {
		return err
	}

	notifID, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		return badRequest(c, "invalid notification id")
	}
	monitorID, err := strconv.ParseInt(c.Param("monitorId"), 10, 64)
	if err != nil {
		return badRequest(c, "invalid monitor id")
	}

	if _, err := h.svc.GetByID(c.Request().Context(), notifID); err != nil {
		return mapNotifError(c, err)
	}
	if err := requireMonitorViewAccess(c, h.access, monitorID); err != nil {
		return err
	}

	includeTarget, err := bindIncludeTarget(c)
	if err != nil {
		return err
	}
	if err := h.svc.AttachToMonitor(c.Request().Context(), monitorID, notifID, includeTarget); err != nil {
		return mapNotifError(c, err)
	}

	return c.NoContent(http.StatusNoContent)
}

// bindIncludeTarget reads an optional JSON body { "include_target": bool },
// defaulting to true. An empty body (legacy attach) is not an error.
func bindIncludeTarget(c echo.Context) (bool, error) {
	var req struct {
		IncludeTarget *bool `json:"include_target"`
	}
	if err := json.NewDecoder(c.Request().Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		_ = badRequest(c, "invalid request body")
		return false, errAccessDenied
	}
	includeTarget := domain.DefaultIncludeTarget
	if req.IncludeTarget != nil {
		includeTarget = *req.IncludeTarget
	}
	return includeTarget, nil
}

// DetachFromMonitor handles DELETE /api/notifications/:id/monitor/:monitorId.
// Same two gates as AttachToMonitor.
func (h *NotificationHandlers) DetachFromMonitor(c echo.Context) error {
	if _, err := h.requireManageNotifications(c); err != nil {
		return err
	}

	notifID, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		return badRequest(c, "invalid notification id")
	}
	monitorID, err := strconv.ParseInt(c.Param("monitorId"), 10, 64)
	if err != nil {
		return badRequest(c, "invalid monitor id")
	}

	if _, err := h.svc.GetByID(c.Request().Context(), notifID); err != nil {
		return mapNotifError(c, err)
	}
	if err := requireMonitorViewAccess(c, h.access, monitorID); err != nil {
		return err
	}

	if err := h.svc.DetachFromMonitor(c.Request().Context(), monitorID, notifID); err != nil {
		return mapNotifError(c, err)
	}

	return c.NoContent(http.StatusNoContent)
}

// UpdateMonitorLink handles PUT /api/notifications/:id/monitor/:monitorId and
// updates the link-specific include_target flag. Same two gates as AttachToMonitor.
func (h *NotificationHandlers) UpdateMonitorLink(c echo.Context) error {
	if _, err := h.requireManageNotifications(c); err != nil {
		return err
	}

	notifID, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		return badRequest(c, "invalid notification id")
	}
	monitorID, err := strconv.ParseInt(c.Param("monitorId"), 10, 64)
	if err != nil {
		return badRequest(c, "invalid monitor id")
	}

	if _, err := h.svc.GetByID(c.Request().Context(), notifID); err != nil {
		return mapNotifError(c, err)
	}
	if err := requireMonitorViewAccess(c, h.access, monitorID); err != nil {
		return err
	}

	includeTarget, err := bindIncludeTarget(c)
	if err != nil {
		return err
	}
	if err := h.svc.SetIncludeTarget(c.Request().Context(), monitorID, notifID, includeTarget); err != nil {
		return mapNotifError(c, err)
	}

	return c.NoContent(http.StatusNoContent)
}

// --- Group (folder) assignment -------------------------------------------
//
// Attaching a notification to a GROUP means "alert me when this folder as a whole
// trips", per the folder's own condition (worst_of_children / threshold / …). It
// does NOT inherit down to the monitors inside it — they alert through their own
// attachments, independently. See services.GroupAlertService.

// AttachToGroup handles POST /api/notifications/:id/group/:groupId. Same two gates
// as AttachToMonitor: the can_manage_notifications capability, plus view access to
// the folder being pointed at (404, never 403).
func (h *NotificationHandlers) AttachToGroup(c echo.Context) error {
	if _, err := h.requireManageNotifications(c); err != nil {
		return err
	}

	notifID, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		return badRequest(c, "invalid notification id")
	}
	groupID, err := strconv.ParseInt(c.Param("groupId"), 10, 64)
	if err != nil {
		return badRequest(c, "invalid group id")
	}

	if _, err := h.svc.GetByID(c.Request().Context(), notifID); err != nil {
		return mapNotifError(c, err)
	}
	if err := requireGroupViewAccess(c, h.access, groupID); err != nil {
		return err
	}

	if err := h.svc.AttachToGroup(c.Request().Context(), groupID, notifID); err != nil {
		return mapNotifError(c, err)
	}

	return c.NoContent(http.StatusNoContent)
}

// DetachFromGroup handles DELETE /api/notifications/:id/group/:groupId.
// Same two gates as AttachToGroup.
func (h *NotificationHandlers) DetachFromGroup(c echo.Context) error {
	if _, err := h.requireManageNotifications(c); err != nil {
		return err
	}

	notifID, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		return badRequest(c, "invalid notification id")
	}
	groupID, err := strconv.ParseInt(c.Param("groupId"), 10, 64)
	if err != nil {
		return badRequest(c, "invalid group id")
	}

	if _, err := h.svc.GetByID(c.Request().Context(), notifID); err != nil {
		return mapNotifError(c, err)
	}
	if err := requireGroupViewAccess(c, h.access, groupID); err != nil {
		return err
	}

	if err := h.svc.DetachFromGroup(c.Request().Context(), groupID, notifID); err != nil {
		return mapNotifError(c, err)
	}

	return c.NoContent(http.StatusNoContent)
}

// ListForGroup handles GET /api/monitor-groups/:id/notifications — the folder's
// attached providers, for the group form's checkbox list.
//
// Read gate is view access to the folder, not the manage capability: a user who
// can see the folder may see what it alerts through, exactly as ListForMonitor
// works for a monitor.
func (h *NotificationHandlers) ListForGroup(c echo.Context) error {
	groupID, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		return badRequest(c, "invalid group id")
	}
	if err := requireGroupViewAccess(c, h.access, groupID); err != nil {
		return err
	}

	notifications, err := h.svc.GetByGroupID(c.Request().Context(), groupID)
	if err != nil {
		return mapNotifError(c, err)
	}

	views := make([]*NotificationView, len(notifications))
	for i, n := range notifications {
		views[i] = toNotificationView(n)
	}
	return c.JSON(http.StatusOK, views)
}

// --- Test Notification ---------------------------------------------------

// Test handles POST /api/notifications/:id/test. Requires
// can_manage_notifications: firing a test message is a side effect on the outside
// world (an email, a Slack post), not a read.
func (h *NotificationHandlers) Test(c echo.Context) error {
	actorID, err := h.requireManageNotifications(c)
	if err != nil {
		return err
	}

	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		return badRequest(c, "invalid notification id")
	}

	n, err := h.svc.GetByID(c.Request().Context(), id)
	if err != nil {
		return mapNotifError(c, err)
	}

	if err := h.svc.SendTest(c.Request().Context(), actorID, n); err != nil {
		slog.WarnContext(c.Request().Context(), "notification test send failed",
			"notification_id", n.ID)
		return c.JSON(http.StatusInternalServerError, errorBody("test send failed"))
	}

	return c.JSON(http.StatusOK, map[string]string{"status": "sent"})
}

// --- Error translation helper -------------------------------------------

func mapNotifError(c echo.Context, err error) error {
	switch {
	case errors.Is(err, domain.ErrNotFound) || errors.Is(err, ports.ErrNotFound):
		return c.JSON(http.StatusNotFound, errorBody(errNotificationNotFound))
	case errors.Is(err, domain.ErrValidation):
		return c.JSON(http.StatusBadRequest, errorBody(err.Error()))
	default:
		return c.JSON(http.StatusInternalServerError, errorBody("internal error"))
	}
}
