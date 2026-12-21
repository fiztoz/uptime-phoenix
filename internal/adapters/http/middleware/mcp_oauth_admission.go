package middleware

import (
	"time"

	"github.com/labstack/echo/v4"
)

// MCPOAuthTokenAttempts is how many token requests one client IP may make in
// MCPOAuthTokenWindow. A connected client normally needs one refresh every ten
// minutes; this leaves room for many clients behind one NAT while bounding
// guessing and the storage work each request can cause.
//
// MCPOAuthAuthorizeAttempts bounds how many browser authorization requests one
// client IP may start in the same window. Starting one stores nothing, but it
// issues an encrypted request cookie, and every consent decision needs one, so
// this also bounds the decisions a browser can produce.
const (
	MCPOAuthTokenAttempts     = 30
	MCPOAuthAuthorizeAttempts = 30
	MCPOAuthTokenWindow       = time.Minute
)

// MCPOAuthTokenAdmission limits token requests per client IP before any body
// is read or storage touched. Every request counts, successful or not. With
// Redis configured the budget is shared across replicas; if Redis fails each
// replica falls back to its own limiter rather than admitting everything.
// The 429 body is an RFC 6749 error object, and like every token response it
// is never cached.
func MCPOAuthTokenAdmission(redisURL string) echo.MiddlewareFunc {
	return mcpOAuthAdmission("mcp-oauth-token", MCPOAuthTokenAttempts, redisURL)
}

// MCPOAuthAuthorizeAdmission limits GET /oauth/authorize per client IP the
// same way, with its own budget. Its 429 is never cached and sends no
// referrer, like the authorization response it replaces.
func MCPOAuthAuthorizeAdmission(redisURL string) echo.MiddlewareFunc {
	return mcpOAuthAdmission("mcp-oauth-authorize", MCPOAuthAuthorizeAttempts, redisURL)
}

func mcpOAuthAdmission(scope string, attempts int, redisURL string) echo.MiddlewareFunc {
	limit := CredentialRateLimit(CredentialRateLimitConfig{
		MaxAttempts: attempts,
		Window:      MCPOAuthTokenWindow,
		RedisURL:    redisURL,
		Scope:       scope,
		Key:         func(c echo.Context) string { return c.RealIP() },
		Message:     "temporarily_unavailable",
	})
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		limited := limit(next)
		return func(c echo.Context) error {
			headers := c.Response().Header()
			headers.Set("Cache-Control", "no-store")
			headers.Set("Referrer-Policy", "no-referrer")
			return limited(c)
		}
	}
}
