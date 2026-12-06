package handlers

import (
	"net/http"
	"strings"

	"github.com/labstack/echo/v4"
)

// Frame handles GET /api/extensions/:id/frame. It is the iframe launch point:
// the router gates it behind authentication + the view_extensions capability,
// and it answers a 302 into the extension's own Ingress path. Launch URLs never
// carry extension credentials; the extension's direct path must enforce its own
// authorization. Unknown ids are 404.
func (h *ExtensionHandlers) Frame(c echo.Context) error {
	id := strings.TrimSpace(c.Param("id"))
	for _, item := range h.items {
		if item.ID != id {
			continue
		}
		c.Response().Header().Set("Cache-Control", "no-store")
		if item.LaunchMode == ticketMode {
			return c.String(http.StatusConflict, "Relaunch this dashboard from the Phoenix extensions page.")
		}
		return c.Redirect(http.StatusFound, item.Path)
	}
	return c.JSON(http.StatusNotFound, map[string]string{"error": "extension not found"})
}
