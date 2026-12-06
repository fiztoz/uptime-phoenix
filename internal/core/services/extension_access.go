package services

import (
	"context"
	"fmt"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

// SetExtensionCatalog replaces the deploy-time catalog of eligible IDs. Grants
// for absent IDs remain editable by administrators but confer no authority.
func (s *AccessService) SetExtensionCatalog(ids []string) {
	catalog := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		if domain.ValidExtensionID(id) {
			catalog[id] = struct{}{}
		}
	}
	s.mu.Lock()
	s.extensionCatalog = catalog
	s.mu.Unlock()
}

func (s *AccessService) deployedExtensions() map[string]struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.extensionCatalog // immutable after publication
}

// liveExtensionUser bypasses the dashboard TTL cache so revocations take
// effect on the next key, grant or gateway decision on every replica.
func (s *AccessService) liveExtensionUser(ctx context.Context, id int64) (*domain.User, error) {
	if s.users == nil || id <= 0 {
		return nil, domain.ErrUnauthorized
	}
	u, err := s.users.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if u == nil || u.ID != id || !u.Active {
		return nil, domain.ErrUnauthorized
	}
	return u, nil
}

// CanCreateAPIKeys checks the current owner's self-service capability.
func (s *AccessService) CanCreateAPIKeys(ctx context.Context, id int64) (bool, error) {
	u, err := s.liveExtensionUser(ctx, id)
	if err != nil {
		return false, err
	}
	return u.IsAdmin || u.CanCreateAPIKeys, nil
}

func (s *AccessService) grants(ctx context.Context, id int64) ([]domain.ExtensionGrant, error) {
	if s.extensions == nil {
		return nil, fmt.Errorf("extension grants unavailable: %w", domain.ErrInternal)
	}
	return s.extensions.ExtensionGrants(ctx, id)
}

// ExtensionLevel resolves an exact grant before falling back to the wildcard.
func (s *AccessService) ExtensionLevel(ctx context.Context, userID int64, id string) (domain.ExtensionLevel, error) {
	if _, ok := s.deployedExtensions()[id]; !ok {
		return "", nil
	}
	levels, err := s.ExtensionLevels(ctx, userID)
	return levels[id], err
}

// ExtensionLevels returns visible, deployed entries using one owner and one grant
// lookup, independent of catalog size.
func (s *AccessService) ExtensionLevels(ctx context.Context, userID int64) (map[string]domain.ExtensionLevel, error) {
	u, err := s.liveExtensionUser(ctx, userID)
	if err != nil {
		return nil, err
	}
	return s.visibleExtensionLevels(ctx, u)
}

func (s *AccessService) visibleExtensionLevels(ctx context.Context, u *domain.User) (map[string]domain.ExtensionLevel, error) {
	catalog := s.deployedExtensions()
	out := make(map[string]domain.ExtensionLevel, len(catalog))
	if len(catalog) == 0 {
		return out, nil
	}
	if u.IsAdmin {
		for id := range catalog {
			out[id] = domain.ExtensionWrite
		}
		return out, nil
	}
	grants, err := s.grants(ctx, u.ID)
	if err != nil {
		return nil, err
	}
	var wildcard domain.ExtensionLevel
	for _, g := range grants {
		if g.ExtensionID == "*" {
			wildcard = g.Level
			continue
		}
		if _, ok := catalog[g.ExtensionID]; ok && g.Level.AtLeast(domain.ExtensionView) {
			out[g.ExtensionID] = g.Level
		}
	}
	if wildcard.AtLeast(domain.ExtensionView) {
		for id := range catalog {
			if _, ok := out[id]; !ok {
				out[id] = wildcard
			}
		}
	}
	return out, nil
}

// CanViewExtensions checks the catalog capability, including scoped grants.
func (s *AccessService) CanViewExtensions(ctx context.Context, id int64) (bool, error) {
	u, err := s.liveExtensionUser(ctx, id)
	if err != nil {
		return false, err
	}
	if u.IsAdmin {
		return true, nil
	}
	levels, err := s.visibleExtensionLevels(ctx, u)
	return len(levels) > 0, err
}

func (s *AccessService) extensionAdmin(ctx context.Context, id int64) error {
	u, err := s.liveExtensionUser(ctx, id)
	if err != nil {
		return err
	}
	if !u.IsAdmin {
		return domain.ErrUnauthorized
	}
	return nil
}

// ListExtensionAccess returns saved grants (including retired catalog entries).
func (s *AccessService) ListExtensionAccess(ctx context.Context, actorID, userID int64) ([]domain.ExtensionGrant, error) {
	if err := s.extensionAdmin(ctx, actorID); err != nil {
		return nil, err
	}
	if _, err := s.users.GetByID(ctx, userID); err != nil {
		return nil, err
	}
	return s.grants(ctx, userID)
}

// ReplaceExtensionAccess validates and atomically replaces a user's grants.
func (s *AccessService) ReplaceExtensionAccess(ctx context.Context, actorID, userID int64, grants []domain.ExtensionGrant) error {
	if err := s.extensionAdmin(ctx, actorID); err != nil {
		return err
	}
	if s.extensions == nil {
		return fmt.Errorf("extension grants unavailable: %w", domain.ErrInternal)
	}
	seen := make(map[string]bool, len(grants))
	for _, g := range grants {
		if (g.ExtensionID != "*" && !domain.ValidExtensionID(g.ExtensionID)) || !g.Level.AtLeast(domain.ExtensionView) || seen[g.ExtensionID] {
			return fmt.Errorf("invalid or duplicate extension grant: %w", domain.ErrValidation)
		}
		seen[g.ExtensionID] = true
	}
	return s.extensions.ReplaceExtensionGrants(ctx, actorID, userID, grants, time.Now().UTC())
}

// SetExtensionAccess sets or, with an empty level, revokes exactly one exact
// grant. Every other grant keeps its stored level and grant attribution, so the
// resulting set is returned instead of being reconstructed and replaced.
func (s *AccessService) SetExtensionAccess(ctx context.Context, actorID, userID int64, extensionID string, level domain.ExtensionLevel) ([]domain.ExtensionGrant, error) {
	if err := s.extensionAdmin(ctx, actorID); err != nil {
		return nil, err
	}
	if s.extensions == nil {
		return nil, fmt.Errorf("extension grants unavailable: %w", domain.ErrInternal)
	}
	// "*" is the legacy wildcard capability, not an exact grant: it is only
	// changed through the capability and profile paths.
	if !domain.ValidExtensionID(extensionID) {
		return nil, fmt.Errorf("invalid extension id: %w", domain.ErrValidation)
	}
	if level != "" && !level.AtLeast(domain.ExtensionView) {
		return nil, fmt.Errorf("invalid extension level: %w", domain.ErrValidation)
	}
	if userID <= 0 {
		return nil, fmt.Errorf("invalid target user: %w", domain.ErrValidation)
	}
	return s.extensions.SetExtensionGrant(ctx, actorID, userID, extensionID, level, time.Now().UTC())
}

func updateUserWithAccess(ctx context.Context, users ports.UserRepository, u *domain.User, changeView, changeKeys bool) error {
	if updater, ok := users.(ports.UserAccessUpdater); ok {
		return updater.UpdateWithAccess(ctx, u, changeView, changeKeys)
	}
	return users.Update(ctx, u)
}
