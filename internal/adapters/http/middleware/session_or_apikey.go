package middleware

import (
	"context"
	"log/slog"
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
	if key == "" {
		return c.JSON(http.StatusUnauthorized, map[string]string{"error": "invalid API key"})
	}
	hash := services.FingerprintAPIKey(key)
	ak, user := activeAPIKeyPrincipal(ctx, authSvc, repo, hash)
	if ak == nil {
		return c.JSON(http.StatusUnauthorized, map[string]string{"error": "invalid API key"})
	}
	scopes, allowed := effectiveAPIKeyScopes(ak, user)
	if !allowed {
		return c.JSON(http.StatusForbidden, map[string]string{"error": "API key access is disabled"})
	}
	if !domain.APIKeyHasScope(scopes, scope) {
		return c.JSON(http.StatusUnauthorized, map[string]string{"error": "required API key scope is missing"})
	}
	if scope == "mcp" || (scope == "read" && domain.APIKeyHasScope(scopes, domain.RegionalReadScope)) {
		expectedKeyID, expectedUserID := ak.ID, user.ID
		ctx = context.WithValue(ctx, liveReadKey{}, func(ctx context.Context) []string {
			current, owner := activeAPIKeyPrincipal(ctx, authSvc, repo, hash)
			if current == nil || current.ID != expectedKeyID || owner.ID != expectedUserID {
				return nil
			}
			live, ok := effectiveAPIKeyScopes(current, owner)
			if !ok || !domain.APIKeyHasScope(live, scope) {
				return nil
			}
			return live
		})
	}
	recordAPIKeyUse(ctx, repo, ak, time.Now())
	c.SetRequest(c.Request().WithContext(services.WithLiveAccess(ctx)))
	c.Set(ContextUserIDKey, user.ID)
	c.Set(handlers.ContextAPIKeyKey, domain.APIKeyPrincipal{ID: ak.ID, Scopes: scopes})
	return next(c)
}

// recordAPIKeyUse stamps an accepted key's last use when one is due. The
// value read with the key skips the write on most requests; the repository
// re-checks the interval atomically. It is bookkeeping, so a failed write is
// logged and the already-authorized request goes ahead.
func recordAPIKeyUse(ctx context.Context, repo ports.APIKeyRepository, ak *domain.APIKey, now time.Time) {
	if !domain.APIKeyUseDue(ak.LastUsedAt, now) {
		return
	}
	if err := repo.RecordUse(ctx, ak.ID, now); err != nil {
		slog.WarnContext(ctx, "record API key use", "key_id", ak.ID, "error", err)
	}
}

type liveReadKey struct{}

func liveReadScopes(ctx context.Context) []string {
	check, _ := ctx.Value(liveReadKey{}).(func(context.Context) []string)
	if check == nil {
		return nil
	}
	return check(ctx)
}

// RecheckRegionalKey verifies the initiating read surface and the live add-on scope.
func RecheckRegionalKey(ctx context.Context) bool {
	return domain.APIKeyHasScope(liveReadScopes(ctx), domain.RegionalReadScope)
}

// RecheckMCPExtensionKey reauthorizes the originating key after downstream
// discovery, without passing its plaintext or fingerprint to the caller.
func RecheckMCPExtensionKey(ctx context.Context, extensionID string) bool {
	live := liveReadScopes(ctx)
	return domain.APIKeyHasScope(live, "mcp") && domain.APIKeyExtensionLevel(live, extensionID).AtLeast(domain.ExtensionRead)
}

func effectiveAPIKeyScopes(ak *domain.APIKey, user *domain.User) ([]string, bool) {
	scopes := ak.Scopes
	if !user.IsAdmin {
		if !user.CanCreateAPIKeys || ak.ExpiresAt == nil {
			return nil, false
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
	return scopes, true
}

func activeAPIKeyPrincipal(ctx context.Context, authSvc *services.AuthService, repo ports.APIKeyRepository, hash string) (*domain.APIKey, *domain.User) {
	if authSvc == nil || repo == nil {
		return nil, nil
	}
	ak, err := repo.GetByHash(ctx, hash)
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
