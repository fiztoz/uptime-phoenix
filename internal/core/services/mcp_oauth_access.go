package services

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

// MCPOAuthPrincipal is an external identity bounded by its Scope, never a browser session
// or an API key. It contains no cached owner privileges or credential material.
type MCPOAuthPrincipal struct {
	UserID, GrantID int64
	ClientID, Scope string
}

// MCPOAuthAccess authenticates opaque MCP access tokens and revokes owner grants.
// Resource visibility must still be checked by AccessService for each operation.
type MCPOAuthAccess struct {
	policy *MCPOAuthPolicy
	store  ports.MCPOAuthAccessStore
}

// NewMCPOAuthAccess uses the same trusted registrations as code exchange and refresh.
func NewMCPOAuthAccess(policy *MCPOAuthPolicy, store ports.MCPOAuthAccessStore) *MCPOAuthAccess {
	return &MCPOAuthAccess{policy: policy, store: store}
}

// IsMCPOAuthAccessToken reports whether a bearer value claims to be an MCP
// OAuth access token, so a resource server can route it to Authenticate rather
// than to session or API-key verification. It does not validate the token.
func IsMCPOAuthAccessToken(value string) bool { return strings.HasPrefix(value, mcpAccessPrefix) }

// Resource is the one MCP audience every grant is bound to.
func (s *MCPOAuthAccess) Resource() string { return s.policy.Resource() }

// Authenticate resolves the current owner and binding. Call the returned check
// before releasing evidence: a concurrent refresh can supersede the token
// without changing the owner or grant ID. The closure retains only the digest
// and the non-secret identity, not the plaintext token or original context.
//
// Acceptance is the grant's only activity event, recorded once per call and
// never by the recheck. A failed write denies the call rather than leave an
// accepted credential unrecorded.
func (s *MCPOAuthAccess) Authenticate(ctx context.Context, raw string) (MCPOAuthPrincipal, func(context.Context) error, error) {
	value, ok := strings.CutPrefix(raw, mcpAccessPrefix)
	if !ok || !canonicalBase64URL32(value) {
		return MCPOAuthPrincipal{}, nil, ErrMCPOAuthGrant
	}
	digest := mcpOAuthDigest(raw)
	original, err := s.resolve(ctx, digest)
	if err != nil {
		return MCPOAuthPrincipal{}, nil, err
	}
	if err := s.store.RecordUse(ctx, digest); err != nil {
		return MCPOAuthPrincipal{}, nil, fmt.Errorf("record MCP access: %w", err)
	}
	return original, func(ctx context.Context) error {
		current, err := s.resolve(ctx, digest)
		if err != nil {
			return err
		}
		if current != original {
			return ErrMCPOAuthGrant
		}
		return nil
	}, nil
}

func (s *MCPOAuthAccess) resolve(ctx context.Context, digest string) (MCPOAuthPrincipal, error) {
	grant, err := s.store.ActiveGrant(ctx, digest)
	if errors.Is(err, ports.ErrNotFound) {
		return MCPOAuthPrincipal{}, ErrMCPOAuthGrant
	}
	if err != nil {
		return MCPOAuthPrincipal{}, fmt.Errorf("resolve MCP access: %w", err)
	}
	if grant.ID <= 0 || grant.UserID <= 0 || !s.policy.validBinding(grant.Binding) {
		return MCPOAuthPrincipal{}, ErrMCPOAuthGrant
	}
	return MCPOAuthPrincipal{
		UserID: grant.UserID, GrantID: grant.ID,
		ClientID: grant.Binding.ClientID, Scope: grant.Binding.Scope,
	}, nil
}

// RevokeOwned requires the signed-in browser's subject, never an owner supplied
// by the client. A foreign grant is indistinguishable from a missing one.
func (s *MCPOAuthAccess) RevokeOwned(ctx context.Context, userID, grantID int64) error {
	if userID <= 0 || grantID <= 0 {
		return ports.ErrNotFound
	}
	if err := s.store.RevokeOwned(ctx, userID, grantID); err != nil {
		return fmt.Errorf("revoke MCP grant: %w", err)
	}
	return nil
}
