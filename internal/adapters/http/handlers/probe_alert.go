package handlers

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

// ProbeAlertView contains safe regional attribution and no command plaintext.
type ProbeAlertView struct {
	SourceAlertID        string     `json:"source_alert_id"`
	MonitorID            int64      `json:"monitor_id"`
	ProbeID              string     `json:"probe_id"`
	ProbeName            string     `json:"probe_name"`
	Location             string     `json:"location"`
	AssignmentGeneration int64      `json:"assignment_generation,string"`
	Status               string     `json:"status"`
	SubjectKind          string     `json:"subject_kind"`
	Reason               string     `json:"reason"`
	StartedAt            time.Time  `json:"started_at"`
	AckedAt              *time.Time `json:"acked_at"`
	ResolvedAt           *time.Time `json:"resolved_at"`
}

// ProbeIncidentView is one row of the incident list. Cause is what the check
// that opened the incident found; Reason is what the latest one found.
type ProbeIncidentView struct {
	ProbeAlertView
	Cause string `json:"cause"`
}

// ProbeIncidentListView holds every open incident and the newest resolved ones.
type ProbeIncidentListView struct {
	Incidents     []ProbeIncidentView `json:"incidents"`
	ResolvedTotal int                 `json:"resolved_total"`
}

// ProbeCommandView is the closed browser command receipt vocabulary.
type ProbeCommandView struct {
	CommandID       string `json:"command_id"`
	Status          string `json:"status"`
	RemoteConfirmed bool   `json:"remote_confirmed"`
}

// SetAlerts wires source-owned incident reads and remote acknowledgement.
func (h *MonitorRegionalHandlers) SetAlerts(alerts *services.ProbeAlertService) { h.alerts = alerts }

// ListAlerts returns a bare array of this visible monitor's regional incidents.
func (h *MonitorRegionalHandlers) ListAlerts(c echo.Context) error {
	userID, monitorID, ok := h.request(c)
	if !ok {
		return nil
	}
	if h.alerts == nil {
		return fleetError(c, 503, "regional_unavailable", "regional alerts unavailable")
	}
	rows, err := h.alerts.List(c.Request().Context(), userID, monitorID)
	if err != nil {
		return regionalReadError(c, err)
	}
	out := make([]ProbeAlertView, 0, len(rows))
	for _, row := range rows {
		out = append(out, toProbeAlertView(row))
	}
	return c.JSON(http.StatusOK, out)
}

func toProbeAlertView(row services.ProbeAlertEntry) ProbeAlertView {
	i := row.Incident
	return ProbeAlertView{SourceAlertID: i.SourceAlertID, MonitorID: i.MonitorID,
		ProbeID: i.ProbeID, ProbeName: row.Name, Location: row.Location,
		AssignmentGeneration: i.AssignmentGeneration, Status: i.Status, SubjectKind: i.SubjectKind,
		Reason: i.Reason, StartedAt: i.StartedAt.UTC(), AckedAt: optionalTime(i.AckedAt), ResolvedAt: optionalTime(i.ResolvedAt)}
}

// ListIncidents handles GET /api/monitors/:id/probe-incidents?limit=5. limit
// bounds the resolved incidents; open ones are always included.
func (h *MonitorRegionalHandlers) ListIncidents(c echo.Context) error {
	userID, monitorID, ok := h.request(c)
	if !ok {
		return nil
	}
	if h.alerts == nil {
		return fleetError(c, 503, "regional_unavailable", "regional alerts unavailable")
	}
	limit := 5
	if raw := c.QueryParam("limit"); raw != "" {
		var err error
		if limit, err = strconv.Atoi(raw); err != nil {
			return regionalReadError(c, domain.ErrValidation)
		}
	}
	rows, resolved, err := h.alerts.Recent(c.Request().Context(), userID, monitorID, limit)
	if err != nil {
		return regionalReadError(c, err)
	}
	out := ProbeIncidentListView{Incidents: make([]ProbeIncidentView, 0, len(rows)), ResolvedTotal: resolved}
	for _, row := range rows {
		out.Incidents = append(out.Incidents, ProbeIncidentView{ProbeAlertView: toProbeAlertView(row), Cause: row.Cause})
	}
	return c.JSON(http.StatusOK, out)
}

// DeleteIncident handles DELETE /api/monitors/:id/probe-incidents/:alert_id.
func (h *MonitorRegionalHandlers) DeleteIncident(c echo.Context) error {
	userID, monitorID, ok := h.request(c)
	if !ok {
		return nil
	}
	if h.alerts == nil {
		return fleetError(c, 503, "regional_unavailable", "regional alerts unavailable")
	}
	err := h.alerts.Remove(c.Request().Context(), userID, monitorID, c.Param("alert_id"))
	if errors.Is(err, ports.ErrConflict) {
		return fleetError(c, http.StatusConflict, "incident_open", "an open incident cannot be deleted")
	}
	if err != nil {
		return regionalReadError(c, err)
	}
	return c.NoContent(http.StatusNoContent)
}

// DeleteResolvedIncidents handles DELETE /api/monitors/:id/probe-incidents.
func (h *MonitorRegionalHandlers) DeleteResolvedIncidents(c echo.Context) error {
	userID, monitorID, ok := h.request(c)
	if !ok {
		return nil
	}
	if h.alerts == nil {
		return fleetError(c, 503, "regional_unavailable", "regional alerts unavailable")
	}
	removed, err := h.alerts.RemoveResolved(c.Request().Context(), userID, monitorID)
	if err != nil {
		return regionalReadError(c, err)
	}
	return c.JSON(http.StatusOK, map[string]int64{"deleted": removed})
}

// AcknowledgeAlert records a command before answering 202; it never updates the
// mirrored incident as if remote suppression had already taken effect.
func (h *MonitorRegionalHandlers) AcknowledgeAlert(c echo.Context) error {
	userID, monitorID, ok := h.request(c)
	if !ok {
		return nil
	}
	if h.alerts == nil {
		return fleetError(c, 503, "regional_unavailable", "regional alerts unavailable")
	}
	var request struct {
		CommandID string  `json:"command_id"`
		Note      *string `json:"note"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(c.Response(), c.Request().Body, 4096))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil {
		return fleetError(c, 400, "invalid_command", "invalid acknowledgement request")
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		return fleetError(c, 400, "invalid_command", "invalid acknowledgement request")
	}
	command, err := h.alerts.Acknowledge(c.Request().Context(), userID, monitorID, c.Param("alert_id"), request.CommandID, request.Note)
	if err != nil {
		return probeAlertError(c, err)
	}
	return c.JSON(http.StatusAccepted, toProbeCommandView(command))
}

// AlertCommand reads the exact source receipt for a monitor-bound command.
func (h *MonitorRegionalHandlers) AlertCommand(c echo.Context) error {
	userID, monitorID, ok := h.request(c)
	if !ok {
		return nil
	}
	if h.alerts == nil {
		return fleetError(c, 503, "regional_unavailable", "regional alerts unavailable")
	}
	command, err := h.alerts.Command(c.Request().Context(), userID, monitorID, c.Param("alert_id"), c.Param("command_id"))
	if err != nil {
		return probeAlertError(c, err)
	}
	return c.JSON(http.StatusOK, toProbeCommandView(command))
}

func toProbeCommandView(command *domain.ProbeCommand) ProbeCommandView {
	status := command.Status
	switch status {
	case "pending", "applied", "expired":
	default:
		status = "failed"
	}
	return ProbeCommandView{CommandID: command.CommandID, Status: status, RemoteConfirmed: command.RemoteConfirmed}
}

func probeAlertError(c echo.Context, err error) error {
	switch {
	case errors.Is(err, domain.ErrValidation):
		return fleetError(c, 400, "invalid_command", "invalid acknowledgement request")
	case errors.Is(err, ports.ErrConflict):
		return fleetError(c, 409, "command_conflict", "command conflicts with durable state")
	default:
		return regionalReadError(c, err)
	}
}
