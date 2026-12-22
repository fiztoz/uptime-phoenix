package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"

	"github.com/labstack/echo/v4"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

// probeAlertChannelStore is each probe's own saved alert channel list, the
// same store phoenix-probe-admin alert-channels writes.
type probeAlertChannelStore interface {
	Get(ctx context.Context, probeID string) (domain.ProbeAlertChannels, error)
	Replace(ctx context.Context, probeID string, expectedRevision int64, desired []domain.ProbeAlertChannel) (domain.ProbeAlertChannels, error)
}

// ProbeAlertChannelHandlers serve GET/PUT /api/probes/:probe_id/alert-channels.
type ProbeAlertChannelHandlers struct {
	store   probeAlertChannelStore
	enabled bool
}

// NewProbeAlertChannelHandlers builds the handlers. A nil store answers 501.
func NewProbeAlertChannelHandlers(store probeAlertChannelStore, enabled bool) *ProbeAlertChannelHandlers {
	return &ProbeAlertChannelHandlers{store: store, enabled: enabled}
}

// ProbeAlertChannelView is one channel on the list. It carries no channel
// settings or credentials.
type ProbeAlertChannelView struct {
	NotificationID int64 `json:"notification_id"`
	IncludeTarget  bool  `json:"include_target"`
}

// ProbeAlertChannelsView is the wire shape of a probe's saved list. An empty
// list means the probe uses each monitor's channels. Revision is a decimal
// string, like the other probe revisions.
type ProbeAlertChannelsView struct {
	Revision string                  `json:"revision"`
	Channels []ProbeAlertChannelView `json:"channels"`
}

// probeAlertChannelsRequest replaces the complete list. Both fields are
// required, so a client cannot clear the list by leaving a field out.
type probeAlertChannelsRequest struct {
	ExpectedRevision *string                     `json:"expected_revision"`
	Channels         *[]probeAlertChannelRequest `json:"channels"`
}

// probeAlertChannelRequest names one channel. An omitted include_target keeps
// the same default as a monitor's channel link.
type probeAlertChannelRequest struct {
	NotificationID int64           `json:"notification_id"`
	IncludeTarget  json.RawMessage `json:"include_target"`
}

// probeAlertChannelsMaxBodyBytes fits the domain limit of 1000 channels.
const probeAlertChannelsMaxBodyBytes = 128 << 10

func toProbeAlertChannelsView(s domain.ProbeAlertChannels) ProbeAlertChannelsView {
	view := ProbeAlertChannelsView{Revision: strconv.FormatInt(s.Revision, 10), Channels: make([]ProbeAlertChannelView, 0, len(s.Channels))}
	for _, channel := range s.Channels {
		view.Channels = append(view.Channels, ProbeAlertChannelView(channel))
	}
	return view
}

func (h *ProbeAlertChannelHandlers) prepare(c echo.Context) bool {
	c.Response().Header().Set("Cache-Control", "no-store")
	if userID, ok := userIDFromContext(c); !ok || userID <= 0 {
		_ = fleetError(c, http.StatusUnauthorized, "unauthenticated", "authentication required")
		return false
	}
	// An unwired hub says nothing about whether probes are enabled, so it
	// answers 501 before the feature check.
	if h.store == nil {
		_ = fleetError(c, http.StatusNotImplemented, "alert_channels_unavailable", "probe alert channels are not available on this hub")
		return false
	}
	if !h.enabled {
		_ = fleetError(c, http.StatusServiceUnavailable, "probes_disabled", "multi-region probes are disabled")
		return false
	}
	return true
}

// Get handles GET /api/probes/:probe_id/alert-channels.
func (h *ProbeAlertChannelHandlers) Get(c echo.Context) error {
	if !h.prepare(c) {
		return nil
	}
	saved, err := h.store.Get(c.Request().Context(), c.Param("probe_id"))
	if err != nil {
		return probeAlertChannelsError(c, err)
	}
	return c.JSON(http.StatusOK, toProbeAlertChannelsView(saved))
}

// Replace handles PUT /api/probes/:probe_id/alert-channels. A 200 means the
// list is saved, not applied: the probe config pipeline prepares a new revision
// from it, and the probe detail view reports when the probe applies that.
func (h *ProbeAlertChannelHandlers) Replace(c echo.Context) error {
	if !h.prepare(c) {
		return nil
	}
	raw, err := io.ReadAll(io.LimitReader(c.Request().Body, probeAlertChannelsMaxBodyBytes+1))
	if err != nil {
		return probeAlertChannelsError(c, domain.ErrValidation)
	}
	if len(raw) > probeAlertChannelsMaxBodyBytes {
		return fleetError(c, http.StatusRequestEntityTooLarge, "alert_channels_too_large", "request body exceeds the alert channel list limit")
	}
	desired, expected, ok := decodeProbeAlertChannels(raw)
	if !ok {
		return probeAlertChannelsError(c, domain.ErrValidation)
	}
	probeID := c.Param("probe_id")
	saved, err := h.store.Replace(c.Request().Context(), probeID, expected, desired)
	if err != nil {
		if errors.Is(err, ports.ErrConflict) || errors.Is(err, domain.ErrConflict) {
			// The store also answers conflict for a disabled probe. Do not
			// report that as a stale revision.
			if current, getErr := h.store.Get(c.Request().Context(), probeID); getErr == nil && current.Revision == expected {
				return fleetError(c, http.StatusConflict, "probe_disabled", "the probe is disabled; enable it before changing its alert channels")
			}
		}
		return probeAlertChannelsError(c, err)
	}
	return c.JSON(http.StatusOK, toProbeAlertChannelsView(saved))
}

// decodeProbeAlertChannels accepts exactly one JSON object with no unknown
// fields and nothing after it.
func decodeProbeAlertChannels(raw []byte) ([]domain.ProbeAlertChannel, int64, bool) {
	var req probeAlertChannelsRequest
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		return nil, 0, false
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, 0, false
	}
	if req.ExpectedRevision == nil || req.Channels == nil {
		return nil, 0, false
	}
	expected, err := strconv.ParseInt(*req.ExpectedRevision, 10, 64)
	if err != nil || expected < 0 || strconv.FormatInt(expected, 10) != *req.ExpectedRevision {
		return nil, 0, false
	}
	desired := make([]domain.ProbeAlertChannel, 0, len(*req.Channels))
	for _, item := range *req.Channels {
		channel := domain.ProbeAlertChannel{NotificationID: item.NotificationID, IncludeTarget: domain.DefaultIncludeTarget}
		if item.IncludeTarget != nil {
			if bytes.Equal(item.IncludeTarget, []byte("null")) || json.Unmarshal(item.IncludeTarget, &channel.IncludeTarget) != nil {
				return nil, 0, false
			}
		}
		desired = append(desired, channel)
	}
	if domain.ValidateProbeAlertChannels(domain.ProbeAlertChannels{Channels: desired}) != nil {
		return nil, 0, false
	}
	return desired, expected, true
}

func probeAlertChannelsError(c echo.Context, err error) error {
	switch {
	case errors.Is(err, ports.ErrNotFound), errors.Is(err, domain.ErrNotFound):
		return fleetError(c, http.StatusNotFound, "probe_not_found", "probe not found")
	case errors.Is(err, ports.ErrConflict), errors.Is(err, domain.ErrConflict):
		return fleetError(c, http.StatusConflict, "alert_channels_revision_conflict", "alert channels changed; reload and retry with the current revision")
	case errors.Is(err, domain.ErrValidation):
		return fleetError(c, http.StatusBadRequest, "invalid_alert_channels",
			"alert channels need one JSON object with expected_revision and channels; each channel has a unique existing notification_id and an optional include_target")
	default:
		return fleetError(c, http.StatusServiceUnavailable, "fleet_unavailable", "fleet administration unavailable")
	}
}
