package handlers

import (
	"net/http"
	"strings"

	"github.com/labstack/echo/v4"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

// Frame handles GET /api/extensions/:id/frame. It is the iframe launch point:
// the router authenticates and the handler checks the specific extension grant,
// and it answers a 302 into the extension's own Ingress path. Launch URLs never
// carry extension credentials; the extension's direct path must enforce its own
// authorization. Unknown ids are 404.
func (h *ExtensionHandlers) Frame(c echo.Context) error {
	userID, ok := userIDFromContext(c)
	if !ok {
		return unauthenticated(c)
	}
	if h.access == nil {
		return c.JSON(http.StatusForbidden, errorBody("access control unavailable"))
	}
	id := strings.TrimSpace(c.Param("id"))
	for _, item := range h.items {
		if item.ID != id {
			continue
		}
		level, err := h.access.ExtensionLevel(c.Request().Context(), userID, item.ID)
		if err != nil {
			return mapAuthError(c, err)
		}
		if !level.AtLeast(domain.ExtensionView) {
			break
		}
		c.Response().Header().Set("Cache-Control", "no-store")
		if item.LaunchMode == ticketMode {
			c.Response().Header().Set("Referrer-Policy", "no-referrer")
			return c.String(http.StatusConflict, "Relaunch this dashboard from the Phoenix extensions page.")
		}
		return c.Redirect(http.StatusFound, item.Path)
	}
	return c.JSON(http.StatusNotFound, map[string]string{"error": "extension not found"})
}
