package middleware

import (
	"strings"

	"github.com/labstack/echo/v4"

	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

// APIKeyMiddleware authenticates requests using API keys for endpoints like /metrics.
// Supports "Authorization: ApiKey <plaintext>" or Basic Auth username as key.
func APIKeyMiddleware(authSvc *services.AuthService, apiKeyRepo ports.APIKeyRepository) echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			key := apiKeyFromRequest(c, c.Request().Header.Get("Authorization"))
			if basic, _, ok := c.Request().BasicAuth(); ok {
				key = basic
			} else if legacy, ok := strings.CutPrefix(c.Request().Header.Get("Authorization"), "Basic "); ok {
				// Earlier Phoenix versions accepted an unencoded key in this header.
				key = legacy
			}
			return authenticateAPIKey(c, authSvc, apiKeyRepo, key, "metrics", next)
		}
	}
}
