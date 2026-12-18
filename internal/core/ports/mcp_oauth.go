package ports

import (
	"context"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

// MCPOAuthCodeStore serializes code redemption and refresh across replicas. Verify must be
// pure: it runs against the stored binding under the owner's transaction lock.
// A proven replay revokes the existing grant and commits before returning ErrNotFound.
type MCPOAuthCodeStore interface {
	CreatePending(ctx context.Context, userID int64, codeDigest string, binding domain.MCPOAuthBinding) error
	Redeem(ctx context.Context, codeDigest string, tokens domain.MCPOAuthTokenDigests, verify func(domain.MCPOAuthBinding) error) error
	Rotate(ctx context.Context, refreshDigest string, tokens domain.MCPOAuthTokenDigests, verify func(domain.MCPOAuthBinding) error) error
}
