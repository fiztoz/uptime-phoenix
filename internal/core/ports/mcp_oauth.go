package ports

import (
	"context"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

// MCPOAuthDecisionStore consumes the original request once, whether approved
// or denied. Any pending code must commit atomically with the decision.
type MCPOAuthDecisionStore interface {
	ConsumeDecision(ctx context.Context, decision domain.MCPOAuthDecision) error
}

// MCPOAuthAccessStore checks active owners, current tokens and grant lifetimes
// against the database clock. RevokeOwned never authorizes cross-owner changes.
type MCPOAuthAccessStore interface {
	ActiveGrant(ctx context.Context, accessDigest string) (domain.MCPOAuthGrant, error)
	// RecordUse stamps the database time on the grant whose current, unexpired
	// access digest this is, at most once per activity interval. A stale,
	// revoked or ownerless credential records nothing and is not an error.
	RecordUse(ctx context.Context, accessDigest string) error
	// ListOwned returns issued, unrevoked, unexpired grants by descending ID.
	// A positive beforeID is exclusive. Zero starts at the newest grant.
	ListOwned(ctx context.Context, userID, beforeID int64, limit int) ([]domain.MCPOAuthIssuedGrant, error)
	RevokeOwned(ctx context.Context, userID, grantID int64) error
}

// MCPOAuthCodeStore serializes code redemption and refresh across replicas. Verify must be
// pure: it runs against the stored binding under the owner's transaction lock.
// A proven replay revokes the existing grant and commits before returning ErrNotFound.
type MCPOAuthCodeStore interface {
	CreatePending(ctx context.Context, userID int64, codeDigest string, binding domain.MCPOAuthBinding) error
	Redeem(ctx context.Context, codeDigest string, tokens domain.MCPOAuthTokenDigests, verify func(domain.MCPOAuthBinding) error) error
	Rotate(ctx context.Context, refreshDigest string, tokens domain.MCPOAuthTokenDigests, verify func(domain.MCPOAuthBinding) error) error
}
