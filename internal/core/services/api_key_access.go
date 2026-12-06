package services

import (
	"context"
	"fmt"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

// MaxSelfServiceKeyAgeDays bounds delegated credentials, including operator configuration.
const MaxSelfServiceKeyAgeDays = 90

// WithSelfServiceKeyMaxAge sets the permitted age of a self-service API key in days.
func WithSelfServiceKeyMaxAge(days int) AuthServiceOption {
	return func(s *AuthService) { s.selfServiceKeyMaxDays = days }
}

// SelfServiceKeyMaxAgeDays returns the configured limit or the standard 90-day maximum.
func (s *AuthService) SelfServiceKeyMaxAgeDays() int {
	if s.selfServiceKeyMaxDays > 0 && s.selfServiceKeyMaxDays <= MaxSelfServiceKeyAgeDays {
		return s.selfServiceKeyMaxDays
	}
	return MaxSelfServiceKeyAgeDays
}

// AuthorizeSelfServiceKey checks the caller's current permissions for every requested surface.
func (s *AccessService) AuthorizeSelfServiceKey(ctx context.Context, userID int64, scopes []string) error {
	user, err := s.liveExtensionUser(ctx, userID)
	if err != nil {
		return err
	}
	if !user.IsAdmin && !user.CanCreateAPIKeys {
		return domain.ErrUnauthorized
	}
	for _, scope := range scopes {
		if !domain.ValidAPIKeyScope(scope) {
			return fmt.Errorf("%w: unknown API key scope %q", domain.ErrValidation, scope)
		}
		if user.IsAdmin || scope == "read" || scope == "mcp" || scope == "mcp:read" {
			continue
		}
		id, _, ok := domain.ParseExtensionScope(scope)
		if !ok {
			// Phoenix has no independent non-admin metrics/scrape grant.
			return domain.ErrUnauthorized
		}
		level, err := s.ExtensionLevel(ctx, userID, id)
		if err != nil {
			return err
		}
		if !level.AtLeast(domain.ExtensionRead) {
			return domain.ErrUnauthorized
		}
	}
	return nil
}

// CreateSelfServiceAPIKey requires a bounded lifetime and the owner's live grants.
func (s *AuthService) CreateSelfServiceAPIKey(ctx context.Context, access *AccessService, userID int64, name string, scopes []string, expiresAt *time.Time) (string, *domain.APIKey, error) {
	if access == nil {
		return "", nil, domain.ErrUnauthorized
	}
	if err := access.AuthorizeSelfServiceKey(ctx, userID, scopes); err != nil {
		return "", nil, err
	}
	now := s.clock.Now().UTC()
	if expiresAt == nil || !expiresAt.After(now) || expiresAt.After(now.AddDate(0, 0, s.SelfServiceKeyMaxAgeDays())) {
		return "", nil, fmt.Errorf("%w: expiration must be in the next %d days", domain.ErrValidation, s.SelfServiceKeyMaxAgeDays())
	}
	return s.CreateAPIKey(ctx, userID, name, scopes, expiresAt)
}

// ListAllAPIKeys returns every owner's keys to the administrative management endpoint.
func (s *AuthService) ListAllAPIKeys(ctx context.Context) ([]*domain.APIKey, error) {
	return s.apiKeys.List(ctx, 0)
}

// RevokeAnyAPIKey removes a key through the administrative management endpoint.
func (s *AuthService) RevokeAnyAPIKey(ctx context.Context, keyID int64) error {
	return s.apiKeys.Delete(ctx, keyID)
}
