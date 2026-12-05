package handlers

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/labstack/echo/v4"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

// ProbeFileCheckHandlers serves both recorded-install and enrolled-probe views.
type ProbeFileCheckHandlers struct {
	svc *services.ProbeSystemdInspectionService
}

// NewProbeFileCheckHandlers binds an optional bounded read-only checker.
func NewProbeFileCheckHandlers(svc *services.ProbeSystemdInspectionService) *ProbeFileCheckHandlers {
	return &ProbeFileCheckHandlers{svc}
}

type probeFilesView struct {
	OperationID        string `json:"operation_id"`
	InstallVersion     string `json:"install_version"`
	StagedVersion      string `json:"staged_version"`
	StagedArchitecture string `json:"staged_architecture"`
	Architecture       string `json:"architecture"`
	Helper             string `json:"helper"`
	Runtime            string `json:"runtime"`
	Marker             string `json:"marker"`
	Unit               string `json:"unit"`
}

// Check accepts only the temporary deployment key. All host selection is server-side.
func (h *ProbeFileCheckHandlers) Check(c echo.Context) error {
	c.Response().Header().Set("Cache-Control", "no-store")
	if id, ok := userIDFromContext(c); !ok || id <= 0 {
		return fleetError(c, 401, "unauthenticated", "authentication required")
	}
	if h == nil || h.svc == nil {
		return fleetError(c, 503, "check_unavailable", "remote inspection is unavailable")
	}
	op, probe := c.Param("operation_id"), c.Param("probe_id")
	if (op == "") == (probe == "") || op != "" && !domain.ValidProbeOperationID(op) || probe != "" && (!domain.ValidHubID(probe) || probe == domain.LocalProbeID) {
		return fleetError(c, 400, "invalid_id", "invalid managed install identifier")
	}
	b, err := io.ReadAll(io.LimitReader(c.Request().Body, probeInstallMaxBodyBytes+1))
	defer zeroInstallBuffer(b)
	if len(b) > probeInstallMaxBodyBytes {
		return fleetError(c, 413, "check_too_large", "request body exceeds the inspection limit")
	}
	key, ok := decodeInspectionKey(b)
	defer zeroInstallBuffer(key)
	if err != nil || !ok {
		return fleetError(c, 400, "invalid_check", "invalid inspection request")
	}
	r, err := h.svc.Check(c.Request().Context(), op, probe, key)
	switch {
	case errors.Is(err, ports.ErrNotFound):
		return fleetError(c, 404, "not_managed", "no managed install was found")
	case errors.Is(err, ports.ErrConflict):
		return fleetError(c, 409, "unsupported_install", "a unique recorded systemd stage attempt is required")
	case errors.Is(err, domain.ErrProbeInstallBusy):
		return fleetError(c, 429, "check_busy", "remote inspection is busy")
	case errors.Is(err, domain.ErrValidation), errors.Is(err, domain.ErrProbeSSHInput):
		return fleetError(c, 400, "invalid_check", "invalid inspection request or deployment key")
	case err != nil || !r.Files.Valid():
		return fleetError(c, 502, "could_not_check", "could not check the remote files; verify connectivity and prepare the host with a compatible helper")
	}
	return c.JSON(http.StatusOK, probeFilesView{
		OperationID: r.OperationID, InstallVersion: r.InstallVersion, Architecture: r.Architecture,
		StagedVersion: r.StagedVersion, StagedArchitecture: r.StagedArchitecture,
		Helper: r.Files.Helper, Runtime: r.Files.Runtime, Marker: r.Files.Marker, Unit: r.Files.Unit,
	})
}

func decodeInspectionKey(b []byte) ([]byte, bool) {
	d := json.NewDecoder(bytes.NewReader(b))
	t, err := d.Token()
	if err != nil || t != json.Delim('{') {
		return nil, false
	}
	t, err = d.Token()
	if err != nil || t != "private_key" {
		return nil, false
	}
	t, err = d.Token()
	s, ok := t.(string)
	if err != nil || !ok || s == "" || len(s) > domain.MaxProbeInstallPrivateKeySize {
		return nil, false
	}
	t, err = d.Token()
	if err != nil || t != json.Delim('}') {
		return nil, false
	}
	if _, err = d.Token(); err != io.EOF {
		return nil, false
	}
	return []byte(s), true
}
