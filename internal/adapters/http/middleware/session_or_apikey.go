package middleware

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/http/handlers"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"

	"github.com/labstack/echo/v4"

	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

// apiKeyPrefix is the header prefix that marks an Authorization value as an
// API key credential (as opposed to a "Bearer <jwt>" session token).
const apiKeyPrefix = "apikey "

// SessionOrAPIKey returns an Echo middleware that authenticates a request
// via either a session JWT ("Authorization: Bearer <jwt>") or an API key
// ("Authorization: ApiKey <key>" or the "X-API-Key: <key>" header).
//
// The session token is tried first because it is the common case for
// browser-driven admin actions. If that is absent or invalid, the request
// falls back to the API key path, which additionally requires the key to
// be active and to carry requiredScope (skipped when requiredScope is "").
//
// On success the resolved user ID is stored under ContextUserIDKey (the
// same key AuthMiddleware uses) so downstream handlers do not need to know
// which credential type was presented.
func SessionOrAPIKey(authSvc *services.AuthService, apiKeyRepo ports.APIKeyRepository, requiredScope string) echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			ctx := c.Request().Context()
			raw := c.Request().Header.Get("Authorization")

			if strings.HasPrefix(strings.ToLower(raw), bearerPrefix) {
				token := strings.TrimSpace(raw[len(bearerPrefix):])
				if token != "" {
					if userID, err := authSvc.VerifyToken(ctx, token); err == nil {
						c.Set(ContextUserIDKey, userID)
						return next(c)
					}
				}
			}

			key := apiKeyFromRequest(c, raw)
			return authenticateAPIKey(c, authSvc, apiKeyRepo, key, requiredScope, next)
		}
	}
}

// authenticateAPIKey reloads both the credential and its owner on each request.
func authenticateAPIKey(c echo.Context, authSvc *services.AuthService, repo ports.APIKeyRepository, key, scope string, next echo.HandlerFunc) error {
	ctx := c.Request().Context()
	ak, user := activeAPIKeyPrincipal(ctx, authSvc, repo, key)
	if ak == nil {
		return c.JSON(http.StatusUnauthorized, map[string]string{"error": "invalid API key"})
	}
	scopes := ak.Scopes
	if !user.IsAdmin {
		if !user.CanCreateAPIKeys || ak.ExpiresAt == nil {
			return c.JSON(http.StatusForbidden, map[string]string{"error": "API key access is disabled"})
		}
		// Re-evaluate an older key after demotion; admin-only scopes cannot
		// survive a role change even if its owner can still create keys.
		scopes = make([]string, 0, len(ak.Scopes))
		for _, value := range ak.Scopes {
			if value == "read" || value == "mcp" || value == "mcp:read" {
				scopes = append(scopes, value)
			} else if _, _, ok := domain.ParseExtensionScope(value); ok {
				scopes = append(scopes, value)
			}
		}
	}
	if !domain.APIKeyHasScope(scopes, scope) {
		return c.JSON(http.StatusUnauthorized, map[string]string{"error": "required API key scope is missing"})
	}
	c.SetRequest(c.Request().WithContext(services.WithLiveAccess(ctx)))
	c.Set(ContextUserIDKey, user.ID)
	c.Set(handlers.ContextAPIKeyKey, domain.APIKeyPrincipal{ID: ak.ID, Scopes: scopes})
	return next(c)
}

func activeAPIKeyPrincipal(ctx context.Context, authSvc *services.AuthService, repo ports.APIKeyRepository, key string) (*domain.APIKey, *domain.User) {
	if key == "" || authSvc == nil || repo == nil {
		return nil, nil
	}
	ak, err := repo.GetByHash(ctx, services.FingerprintAPIKey(key))
	if err != nil || ak == nil || !ak.Active || services.APIKeyExpired(ak, time.Now()) {
		return nil, nil
	}
	user, err := authSvc.GetUser(ctx, ak.UserID)
	if err != nil || user == nil || user.ID != ak.UserID || !user.Active {
		return nil, nil
	}
	return ak, user
}

// apiKeyFromRequest extracts a plaintext API key from either the
// "Authorization: ApiKey <key>" header or the "X-API-Key" header.
func apiKeyFromRequest(c echo.Context, authHeader string) string {
	if strings.HasPrefix(strings.ToLower(authHeader), apiKeyPrefix) {
		return strings.TrimSpace(authHeader[len(apiKeyPrefix):])
	}
	return strings.TrimSpace(c.Request().Header.Get("X-API-Key"))
}
