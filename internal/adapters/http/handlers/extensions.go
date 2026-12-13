package handlers

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/netip"

	"os"
	"strings"

	"github.com/labstack/echo/v4"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/extensiongateway"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

// ExtensionView is the public catalog entry for one K8s-registered extension.
// The public projection includes permissions and enabled API routes. Private keys (image,
// secretName, credentials) are ignored even if present in PHOENIX_EXTENSIONS.
// This is not a domain type and is never a monitor.
type ExtensionView struct {
	API        bool                  `json:"api,omitempty"`
	MCP        string                `json:"mcp,omitempty"`
	ID         string                `json:"id"`
	Title      string                `json:"title"`
	Path       string                `json:"path"`
	Icon       string                `json:"icon"`
	Level      domain.ExtensionLevel `json:"level"`
	LaunchMode string                `json:"launch_mode,omitempty"`
}

// extensionEntry is the internal catalog row. UIToken only recognizes the
// retired launch-token field so stale or manually supplied catalogs fail
// closed instead of releasing a durable credential to the browser.
type extensionEntry struct {
	ExtensionView
	ConfiguredMode string                   `json:"launchMode"`
	UIToken        string                   `json:"uiToken"`
	GatewayConfig  *extensiongateway.Config `json:"gateway,omitempty"`
	gateway        *extensiongateway.Proxy
}

// ExtensionHandlers serves GET /api/extensions from the process-start catalog.
type ExtensionHandlers struct {
	items          []extensionEntry
	launcher       *services.ExtensionLauncher
	launchOrigin   string
	trustedProxies []netip.Prefix
	access         *services.AccessService
}

// NewExtensionHandlers parses raw PHOENIX_EXTENSIONS JSON once and stores the
// catalog. Empty, unset, or malformed input logs and becomes an empty catalog
// so the sidebar never 500s.
func NewExtensionHandlers(raw string, access *services.AccessService) *ExtensionHandlers {
	h := &ExtensionHandlers{items: parseExtensionEntries(raw), access: access}
	if access != nil {
		ids := make([]string, 0, len(h.items))
		for _, e := range h.items {
			ids = append(ids, e.ID)
		}
		access.SetExtensionCatalog(ids)
	}
	return h
}

// MCPGateway returns the fixed Service gateway of a unique deployed MCP entry.
// Federation still has to authorize the caller independently of this lookup.
func (h *ExtensionHandlers) MCPGateway(id string) *extensiongateway.Proxy {
	var match *extensionEntry
	for i := range h.items {
		item := &h.items[i]
		if item.ID != id {
			continue
		}
		if match != nil {
			return nil
		}
		match = item
	}
	if match == nil || match.gateway == nil || match.gateway.MCPPath() == "" {
		return nil
	}
	return match.gateway
}

func parseExtensionEntries(raw string) []extensionEntry {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return []extensionEntry{}
	}
	var parsed []extensionEntry
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		slog.Warn("invalid PHOENIX_EXTENSIONS JSON; serving empty catalog", "error", err)
		return []extensionEntry{}
	}
	out := make([]extensionEntry, 0, len(parsed))
	for _, item := range parsed {
		id := strings.TrimSpace(item.ID)
		title := strings.TrimSpace(item.Title)
		path := strings.TrimSpace(item.Path)
		if !domain.ValidExtensionID(id) || title == "" || !safeExtensionPath(path) {
			continue
		}
		item.LaunchMode = item.ConfiguredMode
		if item.LaunchMode == "ingress" {
			item.LaunchMode = ""
		}
		if item.LaunchMode != "" && item.LaunchMode != ticketMode {
			continue
		}
		if strings.TrimSpace(item.UIToken) != "" {
			slog.Warn("extension entry uses unsupported uiToken; skipping insecure launch configuration", "id", id)
			continue
		}
		entry := extensionEntry{
			ExtensionView: ExtensionView{
				ID:         id,
				Title:      title,
				Path:       path,
				Icon:       extensionIconPath(path, item.Icon),
				LaunchMode: item.LaunchMode,
			},
		}
		if cfg := item.GatewayConfig; cfg != nil {
			envKey := "PHOENIX_EXT_IDENTITY_" + strings.ToUpper(strings.ReplaceAll(id, "-", "_"))
			gateway, err := extensiongateway.New(id, path, *cfg, os.Getenv(envKey), nil)
			if err != nil {
				slog.Error("extension programmatic access disabled", "id", id, "error", err)
			} else {
				entry.gateway = gateway
				entry.API = true
				if gateway.MCPPath() != "" {
					entry.MCP = "/api/extensions/" + id + "/call" + gateway.MCPPath()
				}
			}
		}
		out = append(out, entry)
	}
	return out
}

// safeExtensionPath accepts only a clean same-origin path. Query strings and
// fragments are excluded so credentials cannot be moved from a retired launch
// field into another browser-visible part of the redirect URL.
func safeExtensionPath(path string) bool {
	return strings.HasPrefix(path, "/") &&
		path != "/" &&
		!strings.HasPrefix(path, "//") &&
		!strings.ContainsAny(path, "?#\\") &&
		!strings.Contains(path, "..")
}

// extensionIconPath is a same-origin path the plugin image serves (default
// {path}/icon.svg). Helm cannot extract files from a container image; the
// plugin must publish the asset on its Ingress prefix. Remote URLs, schemes,
// and ".." are rejected so the sidebar <img> cannot be pointed off-host.
func extensionIconPath(extPath, icon string) string {
	fallback := strings.TrimRight(extPath, "/") + "/icon.svg"
	icon = strings.TrimSpace(icon)
	if icon == "" || !safeExtensionIconPath(icon) {
		return fallback
	}
	return icon
}

func safeExtensionIconPath(icon string) bool {
	if !strings.HasPrefix(icon, "/") || strings.HasPrefix(icon, "//") {
		return false
	}
	if strings.ContainsAny(icon, ":\\") || strings.Contains(icon, "..") {
		return false
	}
	return true
}

// List handles GET /api/extensions. Always a JSON array, never null.
// The catalog never exposes a deployment outside the caller's current grants.
func (h *ExtensionHandlers) List(c echo.Context) error {
	userID, ok := userIDFromContext(c)
	if !ok {
		return unauthenticated(c)
	}
	if h.access == nil {
		return c.JSON(http.StatusForbidden, errorBody("access control unavailable"))
	}
	out, err := h.VisibleCatalog(c.Request().Context(), userID)
	if err != nil {
		return mapAuthError(c, err)
	}
	return c.JSON(http.StatusOK, out)
}

// VisibleCatalog projects only public entry metadata after checking the user's deployed grants.
func (h *ExtensionHandlers) VisibleCatalog(ctx context.Context, userID int64) ([]ExtensionView, error) {
	if h.access == nil {
		return nil, domain.ErrUnauthorized
	}
	levels, err := h.access.ExtensionLevels(ctx, userID)
	if err != nil {
		return nil, err
	}
	out := make([]ExtensionView, 0, len(levels))
	for _, item := range h.items {
		if level := levels[item.ID]; level.AtLeast(domain.ExtensionView) {
			view := item.ExtensionView
			view.Level = level
			out = append(out, view)
		}
	}
	return out, nil
}
