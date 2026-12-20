package handlers

import (
	"errors"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

// MCPOAuthApplicationHandlers manages the current browser owner's grants only.
// Mount behind AuthMiddleware, never SessionOrAPIKey or an admin route.
type MCPOAuthApplicationHandlers struct {
	access  *services.MCPOAuthAccess
	trusted []netip.Prefix
}

// NewMCPOAuthApplicationHandlers snapshots the trusted TLS termination peers.
func NewMCPOAuthApplicationHandlers(access *services.MCPOAuthAccess, trusted []netip.Prefix) *MCPOAuthApplicationHandlers {
	return &MCPOAuthApplicationHandlers{access: access, trusted: append([]netip.Prefix(nil), trusted...)}
}

// Keep IDs exact through browser JSON parsing, including the revoke target.
type mcpApplicationView struct {
	GrantID        string     `json:"grant_id"`
	ClientID       string     `json:"client_id"`
	ClientName     *string    `json:"client_name"`
	EffectiveScope *string    `json:"effective_scope"`
	IssuedAt       time.Time  `json:"issued_at"`
	ExpiresAt      time.Time  `json:"expires_at"`
	LastUsedAt     *time.Time `json:"last_used_at"`
}

type mcpApplicationsView struct {
	Applications []mcpApplicationView `json:"applications"`
	NextBeforeID string               `json:"next_before_id,omitempty"`
}

func (h *MCPOAuthApplicationHandlers) sessionOwner(c echo.Context) (int64, int) {
	c.Response().Header().Set("Cache-Control", "no-store")
	r := c.Request()
	origin := h.access.Origin()
	if !trustedHTTPS(r, h.trusted) || "https://"+r.Host != origin {
		return 0, http.StatusForbidden
	}
	// Same-origin browser GETs can omit Origin. Never allow its absence on a mutation.
	if r.Method != http.MethodGet || len(r.Header.Values("Origin")) != 0 {
		if len(r.Header.Values("Origin")) != 1 || r.Header.Get("Origin") != origin {
			return 0, http.StatusForbidden
		}
	}
	uid, ok := userIDFromContext(c)
	kind, value, found := strings.Cut(r.Header.Get("Authorization"), " ")
	if !ok || uid <= 0 || c.Get(ContextAPIKeyKey) != nil || len(r.Header.Values("Authorization")) != 1 || !found || !strings.EqualFold(kind, "Bearer") || strings.TrimSpace(value) == "" {
		return 0, http.StatusUnauthorized
	}
	if r.ContentLength != 0 {
		return 0, http.StatusBadRequest
	}
	return uid, 0
}

func applicationGrantID(raw string) (int64, bool) {
	id, err := strconv.ParseInt(raw, 10, 64)
	return id, err == nil && id > 0 && strconv.FormatInt(id, 10) == raw
}

// List returns connections in descending grant ID order, not a token inventory.
func (h *MCPOAuthApplicationHandlers) List(c echo.Context) error {
	uid, status := h.sessionOwner(c)
	if status != 0 {
		return c.NoContent(status)
	}
	r := c.Request()
	var before int64
	if r.URL.RawQuery != "" {
		q, err := url.ParseQuery(r.URL.RawQuery)
		var valid bool
		before, valid = applicationGrantID(q.Get("before_id"))
		if err != nil || len(q) != 1 || len(q["before_id"]) != 1 || !valid {
			return c.NoContent(http.StatusBadRequest)
		}
	}
	page, err := h.access.ListOwned(r.Context(), uid, before)
	if err != nil {
		return c.NoContent(http.StatusServiceUnavailable)
	}
	view := mcpApplicationsView{Applications: make([]mcpApplicationView, 0, len(page.Applications))}
	for _, app := range page.Applications {
		item := mcpApplicationView{GrantID: strconv.FormatInt(app.GrantID, 10), ClientID: app.ClientID, IssuedAt: app.IssuedAt, ExpiresAt: app.ExpiresAt}
		if !app.LastUsedAt.IsZero() {
			item.LastUsedAt = &app.LastUsedAt
		}
		if app.EffectiveScope != "" {
			item.ClientName = &app.ClientName
			item.EffectiveScope = &app.EffectiveScope
		}
		view.Applications = append(view.Applications, item)
	}
	if page.NextBeforeID != 0 {
		view.NextBeforeID = strconv.FormatInt(page.NextBeforeID, 10)
	}
	return c.JSON(http.StatusOK, view)
}

// Revoke ends exactly one grant across all token generations and replicas.
func (h *MCPOAuthApplicationHandlers) Revoke(c echo.Context) error {
	uid, status := h.sessionOwner(c)
	if status != 0 {
		return c.NoContent(status)
	}
	r := c.Request()
	id, ok := applicationGrantID(c.Param("id"))
	if !ok || r.Method != http.MethodDelete || r.URL.RawQuery != "" {
		return c.NoContent(http.StatusBadRequest)
	}
	err := h.access.RevokeOwned(r.Context(), uid, id)
	if errors.Is(err, ports.ErrNotFound) {
		return c.NoContent(http.StatusNotFound)
	}
	if err != nil {
		return c.NoContent(http.StatusServiceUnavailable)
	}
	return c.NoContent(http.StatusNoContent)
}
