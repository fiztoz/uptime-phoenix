package middleware

import (
	"time"

	"github.com/labstack/echo/v4"
)

// MCPOAuthTokenAttempts is how many token requests one client IP may make in
// MCPOAuthTokenWindow. A connected client normally needs one refresh every ten
// minutes; this leaves room for many clients behind one NAT while bounding
// guessing and the storage work each request can cause.
const (
	MCPOAuthTokenAttempts = 30
	MCPOAuthTokenWindow   = time.Minute
)

// MCPOAuthTokenAdmission limits token requests per client IP before any body
// is read or storage touched. Every request counts, successful or not. With
// Redis configured the budget is shared across replicas; if Redis fails each
// replica falls back to its own limiter rather than admitting everything.
// The 429 body is an RFC 6749 error object, and like every token response it
// is never cached.
func MCPOAuthTokenAdmission(redisURL string) echo.MiddlewareFunc {
	limit := CredentialRateLimit(CredentialRateLimitConfig{
		MaxAttempts: MCPOAuthTokenAttempts,
		Window:      MCPOAuthTokenWindow,
		RedisURL:    redisURL,
		Scope:       "mcp-oauth-token",
		Key:         func(c echo.Context) string { return c.RealIP() },
		Message:     "temporarily_unavailable",
	})
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		limited := limit(next)
		return func(c echo.Context) error {
			c.Response().Header().Set("Cache-Control", "no-store")
			return limited(c)
		}
	}
}
