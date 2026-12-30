package services

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

// MCPOAuthCodes issues short-lived codes after consent and exchanges them once.
// It neither authenticates the browser nor grants access to the MCP transport.
type MCPOAuthCodes struct {
	policy *MCPOAuthPolicy
	store  ports.MCPOAuthCodeStore
}

// NewMCPOAuthCodes binds the trusted client policy to a shared code store.
func NewMCPOAuthCodes(policy *MCPOAuthPolicy, store ports.MCPOAuthCodeStore) *MCPOAuthCodes {
	return &MCPOAuthCodes{policy: policy, store: store}
}

// Origin returns the trusted public origin that serves the token endpoint.
func (s *MCPOAuthCodes) Origin() string { return s.policy.origin() }

// MCPOAuthTokens contains one-time plaintext results, not a wire DTO.
// Never persist or log it.
type MCPOAuthTokens struct {
	Access, Refresh string
	// Scope is what the owner allowed, which can differ from what the app asked for.
	Scope string
}

const (
	mcpCodePrefix    = "mcpc_"
	mcpAccessPrefix  = "mcpa_"
	mcpRefreshPrefix = "mcpr_"
)

func mcpOAuthDigest(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

func newMCPOAuthCode() (string, error) {
	value, err := randomToken()
	if err != nil {
		return "", fmt.Errorf("generate MCP authorization code: %w", err)
	}
	return mcpCodePrefix + value, nil
}

// IssueAfterConsent accepts only an already consumed server-side transaction.
// Browser decisions must instead commit the code and consumption together via Decide.
func (s *MCPOAuthCodes) IssueAfterConsent(ctx context.Context, userID int64, binding MCPOAuthBinding) (string, error) {
	if userID <= 0 || !s.policy.validBinding(binding) {
		return "", ErrMCPOAuthRequest
	}
	code, err := newMCPOAuthCode()
	if err != nil {
		return "", err
	}
	if err := s.store.CreatePending(ctx, userID, mcpOAuthDigest(code), binding); err != nil {
		if errors.Is(err, ports.ErrNotFound) {
			return "", ErrMCPOAuthRequest
		}
		return "", fmt.Errorf("store MCP authorization code: %w", err)
	}
	return code, nil
}

// Exchange returns a credential pair only after the transaction commits.
// Codes and both token types have disjoint prefixes, including from API keys.
func (s *MCPOAuthCodes) Exchange(ctx context.Context, code string, req MCPOAuthExchange) (MCPOAuthTokens, error) {
	value, ok := strings.CutPrefix(code, mcpCodePrefix)
	if !ok || !canonicalBase64URL32(value) {
		return MCPOAuthTokens{}, ErrMCPOAuthGrant
	}
	var scope string
	tokens, err := issueMCPOAuthTokens(func(digests domain.MCPOAuthTokenDigests) error {
		return s.store.Redeem(ctx, mcpOAuthDigest(code), digests, func(stored MCPOAuthBinding) error {
			scope = stored.Scope
			return s.policy.VerifyCodeBinding(stored, req)
		})
	})
	if err == nil {
		tokens.Scope = scope
	}
	return tokens, err
}

// MCPOAuthRefreshRequest binds rotation to the original client and resource.
// The consented scope always stays. An app may name it or a part of it, never more.
type MCPOAuthRefreshRequest struct {
	ClientID, Resource, Scope string
}

// Refresh replaces both tokens. Reusing a spent refresh token with matching
// client and resource invalidates its entire grant, including newer tokens.
func (s *MCPOAuthCodes) Refresh(ctx context.Context, refresh string, req MCPOAuthRefreshRequest) (MCPOAuthTokens, error) {
	value, ok := strings.CutPrefix(refresh, mcpRefreshPrefix)
	if !ok || !canonicalBase64URL32(value) {
		return MCPOAuthTokens{}, ErrMCPOAuthGrant
	}
	var scope string
	tokens, err := issueMCPOAuthTokens(func(digests domain.MCPOAuthTokenDigests) error {
		return s.store.Rotate(ctx, mcpOAuthDigest(refresh), digests, func(stored MCPOAuthBinding) error {
			if !s.policy.validBinding(stored) || req.ClientID != stored.ClientID ||
				req.Resource != stored.Resource || !withinScope(req.Scope, stored.Scope) {
				return ErrMCPOAuthGrant
			}
			scope = stored.Scope
			return nil
		})
	})
	if err == nil {
		tokens.Scope = scope
	}
	return tokens, err
}

func withinScope(asked, consented string) bool {
	if asked == "" {
		return true
	}
	have := strings.Split(consented, " ")
	for name := range strings.SplitSeq(asked, " ") {
		if !slices.Contains(have, name) {
			return false
		}
	}
	return true
}

// Plaintext never crosses the storage boundary and is returned only after commit.
func issueMCPOAuthTokens(commit func(domain.MCPOAuthTokenDigests) error) (MCPOAuthTokens, error) {
	access, err := randomToken()
	if err != nil {
		return MCPOAuthTokens{}, fmt.Errorf("generate MCP access token: %w", err)
	}
	refresh, err := randomToken()
	if err != nil {
		return MCPOAuthTokens{}, fmt.Errorf("generate MCP refresh token: %w", err)
	}
	tokens := MCPOAuthTokens{Access: mcpAccessPrefix + access, Refresh: mcpRefreshPrefix + refresh}
	digests := domain.MCPOAuthTokenDigests{
		Access: mcpOAuthDigest(tokens.Access), Refresh: mcpOAuthDigest(tokens.Refresh),
	}
	err = commit(digests)
	if errors.Is(err, ports.ErrNotFound) || errors.Is(err, ErrMCPOAuthGrant) {
		return MCPOAuthTokens{}, ErrMCPOAuthGrant
	}
	if err != nil {
		return MCPOAuthTokens{}, fmt.Errorf("commit MCP credentials: %w", err)
	}
	return tokens, nil
}
