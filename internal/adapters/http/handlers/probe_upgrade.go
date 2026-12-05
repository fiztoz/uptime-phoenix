package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"reflect"
	"strconv"
	"strings"

	"github.com/labstack/echo/v4"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

// Bounds of the manual probe upgrade HTTP contract: a 128 KiB request body
// (the deployment key is bounded separately by the domain) and a strict
// three-member submission.
const (
	probeUpgradeMaxBodyBytes      = 128 << 10
	probeUpgradeRetryAfterSeconds = "5"
	probeUpgradeFieldUpgradeID    = "upgrade_id"
	probeUpgradeFieldPrivateKey   = "private_key"
	probeUpgradeFieldTarget       = "target_version"
	probeUpgradeRequestMembers    = 3
	probeUpgradeStateQueued       = "queued"
	probeUpgradeStateIssued       = "issued"
	probeUpgradeStateConfirming   = "confirming"
)

// probeUpgradeRunner is the manual systemd upgrade service behind the two
// administrative routes. Submit commits one client-identified operation and
// only confirms a target the staged profile really pins; Observe is a pure
// read so polling can never dispatch a second upgrade. Without the service the
// routes answer a typed 503 instead of pretending to work.
type probeUpgradeRunner interface {
	Submit(ctx context.Context, probeID, upgradeID, targetVersion string, key []byte, actor int64) (*domain.ProbeUpgradeOperation, error)
	Observe(ctx context.Context, probeID, upgradeID string) (*domain.ProbeUpgradeOperation, error)
}

// ProbeUpgradeHandlers exposes the manual systemd upgrade routes
// (POST /api/probes/:probe_id/upgrade and
// GET /api/probes/:probe_id/upgrades/:upgrade_id). The probe identity comes
// only from the path and the actor only from authenticated context. Every
// response is an explicit receipt view; no private key, staged pin detail,
// owner/stream ID, address, fingerprint or remote output is rendered.
type ProbeUpgradeHandlers struct {
	svc probeUpgradeRunner
}

// NewProbeUpgradeHandlers builds the handlers; a missing (including typed-nil)
// service answers with a typed 503.
func NewProbeUpgradeHandlers(svc probeUpgradeRunner) *ProbeUpgradeHandlers {
	if svc != nil {
		if value := reflect.ValueOf(svc); value.Kind() == reflect.Pointer && value.IsNil() {
			svc = nil
		}
	}
	return &ProbeUpgradeHandlers{svc: svc}
}

// ProbeUpgradeView is the exact receipt shape, five members only. Status is the
// durable journal state, never a local guess: verified is the only success,
// not_started means the host was never touched, rolled_back means the previous
// binary still runs and unknown means the outcome could not be observed. The
// previous/target versions are the pinned release versions the hub compared,
// not free text supplied by the caller.
type ProbeUpgradeView struct {
	UpgradeID       string `json:"upgrade_id"`
	ProbeID         string `json:"probe_id"`
	PreviousVersion string `json:"previous_version"`
	TargetVersion   string `json:"target_version"`
	Status          string `json:"status"`
}

// probeUpgradeSettledStates are terminal: no further host effect is expected.
// unknown is terminal for redispatch too — the operation stays exclusive
// because a second attempt could stack on an unobserved host change.
var probeUpgradeSettledStates = map[string]struct{}{
	"verified":    {},
	"not_started": {},
	"rolled_back": {},
	"unknown":     {},
}

// probeUpgradeNonterminalStates are committed but still in flight.
var probeUpgradeNonterminalStates = map[string]struct{}{
	probeUpgradeStateQueued:     {},
	probeUpgradeStateIssued:     {},
	probeUpgradeStateConfirming: {},
}

// Submit handles POST /api/probes/:probe_id/upgrade. It answers 202 once the
// service committed a nonterminal operation and 200 for a settled receipt; a
// repeated submit of the same upgrade_id observes the same operation instead of
// dispatching a second host effect.
func (h *ProbeUpgradeHandlers) Submit(c echo.Context) error {
	if !h.prepare(c) {
		return nil
	}
	probeID := c.Param("probe_id")
	if !validProbeUpgradeProbeID(probeID) {
		return fleetError(c, http.StatusBadRequest, "invalid_probe_id", "invalid probe id")
	}
	raw, err := io.ReadAll(io.LimitReader(c.Request().Body, probeUpgradeMaxBodyBytes+1))
	defer zeroInstallBuffer(raw)
	if err != nil {
		return fleetError(c, http.StatusBadRequest, "invalid_upgrade", "invalid upgrade submission")
	}
	if len(raw) > probeUpgradeMaxBodyBytes {
		return fleetError(c, http.StatusRequestEntityTooLarge, "upgrade_too_large", "request body exceeds the upgrade limit")
	}
	submission, err := decodeProbeUpgradeSubmission(raw)
	if err != nil {
		return fleetError(c, http.StatusBadRequest, "invalid_upgrade", "invalid upgrade submission")
	}
	privateKey := []byte(submission.privateKey)
	defer zeroInstallBuffer(privateKey)
	// Every rejection below happens before any service call, mirroring the
	// invariants the service re-checks against the staged profile.
	if !domain.ValidProbeOperationID(submission.upgradeID) ||
		!validProbeUpgradeTargetVersion(submission.targetVersion) ||
		len(privateKey) < 1 || len(privateKey) > domain.MaxProbeInstallPrivateKeySize {
		return fleetError(c, http.StatusBadRequest, "invalid_upgrade", "invalid upgrade submission")
	}
	userID, _ := userIDFromContext(c)
	operation, err := h.svc.Submit(c.Request().Context(), probeID, submission.upgradeID, submission.targetVersion, privateKey, userID)
	if err != nil {
		return probeUpgradeServiceError(c, err)
	}
	view, settled, err := toProbeUpgradeView(operation, probeID, submission.upgradeID)
	// A receipt for another request than the one just submitted is a server
	// fault, not a success: never render a foreign target as this upgrade.
	if err != nil || view.TargetVersion != submission.targetVersion {
		return probeUpgradeUnavailableError(c)
	}
	if settled {
		return c.JSON(http.StatusOK, view)
	}
	return c.JSON(http.StatusAccepted, view)
}

// Observe handles GET /api/probes/:probe_id/upgrades/:upgrade_id and renders
// the stored receipt. It performs no dispatch, so an uncertain submit can be
// resumed by the same client-generated upgrade id without repeating it.
func (h *ProbeUpgradeHandlers) Observe(c echo.Context) error {
	if !h.prepare(c) {
		return nil
	}
	probeID, upgradeID := c.Param("probe_id"), c.Param("upgrade_id")
	if !validProbeUpgradeProbeID(probeID) {
		return fleetError(c, http.StatusBadRequest, "invalid_probe_id", "invalid probe id")
	}
	if !domain.ValidProbeOperationID(upgradeID) {
		return fleetError(c, http.StatusBadRequest, "invalid_upgrade_id", "invalid upgrade id")
	}
	operation, err := h.svc.Observe(c.Request().Context(), probeID, upgradeID)
	if err != nil {
		return probeUpgradeServiceError(c, err)
	}
	view, _, err := toProbeUpgradeView(operation, probeID, upgradeID)
	if err != nil {
		return probeUpgradeUnavailableError(c)
	}
	return c.JSON(http.StatusOK, view)
}

// prepare gates every route like the other administrative probe surfaces.
func (h *ProbeUpgradeHandlers) prepare(c echo.Context) bool {
	c.Response().Header().Set("Cache-Control", "no-store")
	userID, ok := userIDFromContext(c)
	if !ok || userID <= 0 {
		_ = fleetError(c, http.StatusUnauthorized, "unauthenticated", "authentication required")
		return false
	}
	if h == nil || h.svc == nil {
		_ = probeUpgradeUnavailableError(c)
		return false
	}
	return true
}

// validProbeUpgradeProbeID accepts a canonical remote probe identity. The
// reserved local scheduler is never an upgrade target.
func validProbeUpgradeProbeID(id string) bool {
	return domain.ValidHubID(id) && id != domain.LocalProbeID
}

// validProbeUpgradeTargetVersion applies the release grammar the domain
// enforces for a pinned artifact: exactly three canonical decimal fields. The
// hub still decides what is actually staged and newer; this only refuses
// obviously malformed input before any host work is considered.
func validProbeUpgradeTargetVersion(version string) bool {
	if len(version) < 1 || len(version) > 64 {
		return false
	}
	fields := strings.Split(version, ".")
	if len(fields) != 3 {
		return false
	}
	for _, field := range fields {
		if len(field) < 1 || len(field) > 10 {
			return false
		}
		value, err := strconv.ParseUint(field, 10, 32)
		if err != nil || strconv.FormatUint(value, 10) != field {
			return false
		}
	}
	return true
}

var errInvalidProbeUpgradeBody = errors.New("invalid upgrade submission body")

// probeUpgradeSubmission is the decoded submission; the key never leaves the
// handler except as bytes handed to the service.
type probeUpgradeSubmission struct {
	upgradeID     string
	privateKey    string
	targetVersion string
}

// decodeProbeUpgradeSubmission accepts exactly one JSON object with exactly the
// three required string members. Unknown or case-variant keys, duplicates,
// non-string or null values, missing members and trailing JSON all refuse.
func decodeProbeUpgradeSubmission(raw []byte) (probeUpgradeSubmission, error) {
	var submission probeUpgradeSubmission
	decoder := json.NewDecoder(bytes.NewReader(raw))
	token, err := decoder.Token()
	if err != nil || token != json.Delim('{') {
		return submission, errInvalidProbeUpgradeBody
	}
	values := make(map[string]string, probeUpgradeRequestMembers)
	for decoder.More() {
		keyToken, err := decoder.Token()
		if err != nil {
			return submission, errInvalidProbeUpgradeBody
		}
		key, ok := keyToken.(string)
		if !ok || (key != probeUpgradeFieldUpgradeID && key != probeUpgradeFieldPrivateKey && key != probeUpgradeFieldTarget) {
			return submission, errInvalidProbeUpgradeBody
		}
		if _, dup := values[key]; dup {
			return submission, errInvalidProbeUpgradeBody
		}
		valueToken, err := decoder.Token()
		if err != nil {
			return submission, errInvalidProbeUpgradeBody
		}
		value, ok := valueToken.(string)
		if !ok {
			return submission, errInvalidProbeUpgradeBody
		}
		values[key] = value
	}
	if token, err := decoder.Token(); err != nil || token != json.Delim('}') {
		return submission, errInvalidProbeUpgradeBody
	}
	if _, err := decoder.Token(); err != io.EOF {
		return submission, errInvalidProbeUpgradeBody
	}
	if len(values) != probeUpgradeRequestMembers {
		return submission, errInvalidProbeUpgradeBody
	}
	submission.upgradeID = values[probeUpgradeFieldUpgradeID]
	submission.privateKey = values[probeUpgradeFieldPrivateKey]
	submission.targetVersion = values[probeUpgradeFieldTarget]
	return submission, nil
}

// toProbeUpgradeView validates a complete stored receipt, then renders it. A
// nil, foreign, corrupt, non-allowlisted or unparsable receipt fails closed.
func toProbeUpgradeView(operation *domain.ProbeUpgradeOperation, wantProbeID, wantUpgradeID string) (ProbeUpgradeView, bool, error) {
	var view ProbeUpgradeView
	if operation == nil || operation.Intent.UpgradeID != wantUpgradeID || operation.Intent.ProbeID != wantProbeID {
		return view, false, errors.New("invalid upgrade receipt identity")
	}
	previous, target := operation.Intent.Previous.Version, operation.Intent.Target.Version
	if !validProbeUpgradeTargetVersion(previous) || !validProbeUpgradeTargetVersion(target) || previous == target {
		return view, false, errors.New("invalid upgrade receipt versions")
	}
	settled, ok := probeUpgradeStateSettled(operation.State)
	if !ok {
		return view, false, errors.New("non-allowlisted upgrade state")
	}
	view = ProbeUpgradeView{
		UpgradeID:       operation.Intent.UpgradeID,
		ProbeID:         operation.Intent.ProbeID,
		PreviousVersion: previous,
		TargetVersion:   target,
		Status:          operation.State,
	}
	return view, settled, nil
}

// probeUpgradeStateSettled reports whether state is a known receipt state and
// whether that state is terminal.
func probeUpgradeStateSettled(state string) (settled, known bool) {
	if _, ok := probeUpgradeSettledStates[state]; ok {
		return true, true
	}
	if _, ok := probeUpgradeNonterminalStates[state]; ok {
		return false, true
	}
	return false, false
}

// probeUpgradeServiceError maps the service sentinels onto fixed codes; the
// underlying error text is never echoed.
func probeUpgradeServiceError(c echo.Context, err error) error {
	switch {
	case errors.Is(err, domain.ErrInternal):
		return probeUpgradeUnavailableError(c)
	case errors.Is(err, domain.ErrValidation), errors.Is(err, domain.ErrProbeSSHInput):
		return fleetError(c, http.StatusBadRequest, "invalid_upgrade", "invalid upgrade submission")
	case errors.Is(err, ports.ErrNotFound), errors.Is(err, domain.ErrNotFound):
		return fleetError(c, http.StatusNotFound, "upgrade_not_found", "probe or upgrade not found")
	case errors.Is(err, ports.ErrConflict), errors.Is(err, domain.ErrConflict):
		return fleetError(c, http.StatusConflict, "upgrade_conflict", "the probe is not eligible for this upgrade, or another upgrade is in progress")
	case errors.Is(err, domain.ErrProbeInstallBusy):
		c.Response().Header().Set(echo.HeaderRetryAfter, probeUpgradeRetryAfterSeconds)
		return fleetError(c, http.StatusServiceUnavailable, "upgrades_busy", "SSH probe capacity exhausted")
	case errors.Is(err, domain.ErrProbeInstallClosed):
		return fleetError(c, http.StatusServiceUnavailable, "upgrades_closed", "SSH probe executor is stopped")
	default:
		return probeUpgradeUnavailableError(c)
	}
}

func probeUpgradeUnavailableError(c echo.Context) error {
	return fleetError(c, http.StatusServiceUnavailable, "upgrade_unavailable", "upgrade operations unavailable")
}
