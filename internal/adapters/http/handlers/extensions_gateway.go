package handlers

import (
	"net/http"
	"strings"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/extensiongateway"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

// Call applies the intersection of the live owner grant and key scope to one registered upstream.
func (h *ExtensionHandlers) Call(c echo.Context) error {
	id := c.Param("id")
	uid, ok := userIDFromContext(c)
	if !ok {
		return unauthenticated(c)
	}
	var proxy *extensiongateway.Proxy
	for _, item := range h.items {
		if item.ID == id {
			proxy = item.gateway
			break
		}
	}
	if proxy == nil {
		return c.JSON(http.StatusNotFound, errorBody("extension API not found"))
	}
	req := c.Request()
	suffix := strings.TrimPrefix(req.URL.Path, "/api/extensions/"+id+"/call")
	if !extensiongateway.ValidRequestPath(suffix, req.URL.EscapedPath()) {
		return c.JSON(http.StatusBadRequest, errorBody("invalid extension API path"))
	}
	write, allowed := proxy.RequiredWrite(req.Method, suffix)
	if !allowed {
		return c.JSON(http.StatusNotFound, errorBody("extension API path not found"))
	}
	identity := extensiongateway.Identity{UserID: uid}
	key, withKey := c.Get(ContextAPIKeyKey).(domain.APIKeyPrincipal)
	if withKey {
		identity.KeyID = key.ID
	}
	start := time.Now()
	defer func() { proxy.LogCall(identity, req.Method, suffix, c.Response().Status, time.Since(start)) }()
	if h.access == nil {
		return c.JSON(http.StatusServiceUnavailable, errorBody("extension access unavailable"))
	}
	level, err := h.access.ExtensionLevel(req.Context(), uid, id)
	if err != nil {
		return mapAuthError(c, err)
	}
	if withKey {
		cap := domain.APIKeyExtensionLevel(key.Scopes, id)
		if !cap.AtLeast(level) {
			level = cap
		}
	}
	if !level.AtLeast(domain.ExtensionRead) || (write && !level.AtLeast(domain.ExtensionWrite)) {
		return c.JSON(http.StatusForbidden, errorBody("insufficient extension access"))
	}
	identity.Write = level.AtLeast(domain.ExtensionWrite)
	requestID := c.Response().Header().Get(echo.HeaderXRequestID)
	proxy.Serve(c.Response(), req, suffix, requestID, c.RealIP(), identity)
	return nil
}
