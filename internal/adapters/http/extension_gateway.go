package http

import (
	"net/http"
	"strconv"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/http/handlers"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/http/middleware"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

func registerExtensionGateway(e *echo.Echo, h *handlers.ExtensionHandlers, auth *services.AuthService, keys ports.APIKeyRepository, redisURL string) {
	route := "/api/extensions/:id/call/*"
	protection := http.NewCrossOriginProtection()
	checkOrigin := func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			// These GET responses can contain private data and accept cookies. Apply
			// net/http's unsafe-method origin rules to reads as well.
			probe := new(http.Request)
			probe.Method = http.MethodPost
			probe.Host = c.Request().Host
			probe.Header = c.Request().Header
			probe.URL = c.Request().URL
			if err := protection.Check(probe); err != nil {
				return c.JSON(http.StatusForbidden, map[string]string{"error": "cross-origin extension call denied"})
			}
			return next(c)
		}
	}
	explicit := middleware.SessionOrAPIKey(auth, keys, "")
	readAuth := func(next echo.HandlerFunc) echo.HandlerFunc {
		withHeader := explicit(next)
		withCookie := middleware.BearerOrSessionCookie(auth)(next)
		return func(c echo.Context) error {
			header := c.Request().Header
			if len(header.Values("Authorization")) > 0 || len(header.Values("X-API-Key")) > 0 {
				return withHeader(c)
			}
			return withCookie(c)
		}
	}
	limit := func(scope string, max int) echo.MiddlewareFunc {
		return middleware.CredentialRateLimit(middleware.CredentialRateLimitConfig{
			MaxAttempts: max,
			Window:      time.Minute,
			RedisURL:    redisURL,
			Scope:       "extension-" + scope,
			Message:     "extension request limit exceeded",
			Key: func(c echo.Context) string {
				uid, _ := c.Get(handlers.ContextUserIDKey).(int64)
				id := c.Param("id")
				if !domain.ValidExtensionID(id) {
					id = "?"
				}
				return strconv.FormatInt(uid, 10) + ":" + id
			},
		})
	}
	e.Match([]string{http.MethodGet, http.MethodHead}, route, h.Call, checkOrigin, readAuth, limit("read", 120))
	e.Match([]string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete}, route, h.Call, checkOrigin, explicit, limit("write", 30))
}
