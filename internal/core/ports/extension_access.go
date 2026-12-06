package ports

import (
	"context"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

// ExtensionGrantRepository persists a user's explicit grants. Mutations validate
// current administrator authority and audit each changed level in one transaction.
type ExtensionGrantRepository interface {
	ExtensionGrants(ctx context.Context, userID int64) ([]domain.ExtensionGrant, error)
	ReplaceExtensionGrants(ctx context.Context, actorID, userID int64, grants []domain.ExtensionGrant, at time.Time) error
	// SetExtensionGrant sets or, when level is empty, revokes exactly one exact
	// grant without touching any other row or its grant attribution. It shares
	// the replacement serialization boundary and returns the resulting grant set
	// in stable order so callers need no second read.
	SetExtensionGrant(ctx context.Context, actorID, userID int64, extensionID string, level domain.ExtensionLevel, at time.Time) ([]domain.ExtensionGrant, error)
}

// UserAccessUpdater preserves independently changed credentials and grants
// when an older profile snapshot edits unrelated user fields.
type UserAccessUpdater interface {
	UpdateWithAccess(ctx context.Context, u *domain.User, changeView, changeKeys bool) error
}

// OwnedAPIKeyRevoker deletes only the specified owner's key atomically.
type OwnedAPIKeyRevoker interface {
	DeleteOwned(ctx context.Context, userID, id int64) error
}
