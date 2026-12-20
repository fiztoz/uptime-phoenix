package middleware

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/labstack/echo/v4"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/http/handlers"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

// MCPCredential authenticates POST /api/mcp. Without an OAuth access service it
// is exactly SessionOrAPIKey(authSvc, apiKeyRepo, "mcp"), as in every release
// that does not enable OAuth for external MCP clients.
//
// With one, a "Bearer mcpa_…" Authorization header selects OAuth and nothing
// else: it is never tried as a session token or API key, and it must be the
// only credential presented. A browser request rejected as cross-origin is
// refused before authentication, so it never counts as use of the grant. The
// accepted caller is stored under ContextMCPOAuthKey only; ContextUserIDKey and
// ContextAPIKeyKey stay unset, so no downstream code can mistake it for a
// session or a key. Every 401 carries a Bearer challenge naming the RFC 9728
// resource metadata, as the MCP authorization specification requires.
func MCPCredential(authSvc *services.AuthService, apiKeyRepo ports.APIKeyRepository, oauth *services.MCPOAuthAccess) echo.MiddlewareFunc {
	legacy := SessionOrAPIKey(authSvc, apiKeyRepo, "mcp")
	if oauth == nil {
		return legacy
	}
	origin := oauth.Origin()
	metadata := origin + handlers.MCPOAuthResourceMetadataPath + strings.TrimPrefix(oauth.Resource(), origin)
	challenge := fmt.Sprintf(`Bearer resource_metadata="%s", scope="%s"`, metadata, services.MCPOAuthScope)
	crossOrigin := http.NewCrossOriginProtection()
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		fallback := legacy(next)
		return func(c echo.Context) error {
			r := c.Request()
			token, presented := mcpOAuthBearer(r)
			unauthorized := challenge
			res := c.Response()
			res.Before(func() {
				if res.Status == http.StatusUnauthorized && res.Header().Get("WWW-Authenticate") == "" {
					res.Header().Set("WWW-Authenticate", unauthorized)
				}
			})
			if !presented {
				return fallback(c)
			}
			c.Response().Header().Set("Cache-Control", "no-store")
			if len(r.Header.Values("Authorization")) != 1 || r.Header.Get("X-API-Key") != "" {
				c.Response().Header().Set("WWW-Authenticate", challenge+`, error="invalid_request"`)
				return c.JSON(http.StatusBadRequest, map[string]string{"error": "invalid_request"})
			}
			if err := crossOrigin.Check(r); err != nil {
				return c.NoContent(http.StatusForbidden)
			}
			// From here a 401 means this token, so say so (RFC 6750 §3.1).
			unauthorized = challenge + `, error="invalid_token"`
			p, recheck, err := oauth.Authenticate(r.Context(), token)
			if errors.Is(err, services.ErrMCPOAuthGrant) {
				return c.JSON(http.StatusUnauthorized, map[string]string{"error": "invalid_token"})
			}
			if err != nil {
				return c.JSON(http.StatusServiceUnavailable, map[string]string{"error": "temporarily_unavailable"})
			}
			c.SetRequest(r.WithContext(services.WithLiveAccess(r.Context())))
			c.Set(handlers.ContextMCPOAuthKey, handlers.MCPOAuthCaller{MCPOAuthPrincipal: p, Recheck: recheck})
			return next(c)
		}
	}
}

// mcpOAuthBearer finds an OAuth access token in any Authorization header.
func mcpOAuthBearer(r *http.Request) (string, bool) {
	for _, value := range r.Header.Values("Authorization") {
		scheme, token, ok := strings.Cut(strings.TrimSpace(value), " ")
		token = strings.TrimSpace(token)
		if ok && strings.EqualFold(scheme, "bearer") && services.IsMCPOAuthAccessToken(token) {
			return token, true
		}
	}
	return "", false
}
