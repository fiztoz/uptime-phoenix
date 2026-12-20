package services

import (
	"context"
	"crypto/hmac"
	"errors"
	"fmt"
	"net/url"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

// MCPOAuthChoice is the entire browser-controlled portion of a decision.
// Neither the account nor any authorization parameter can be replaced here.
type MCPOAuthChoice struct {
	ReviewID string
	Decision string
}

// Decide consumes an explicit choice for the exact reviewed session. It returns
// the registered callback only after the shared database commit succeeds.
// The caller must supply a freshly authenticated Phoenix session and subject.
func (s *MCPOAuthBrowser) Decide(ctx context.Context, cookie string, userID int64, session string, choice MCPOAuthChoice) (string, error) {
	if userID <= 0 || session == "" || (choice.Decision != "allow" && choice.Decision != "deny") {
		return "", ErrMCPOAuthRequest
	}
	req, err := s.open(cookie)
	if err != nil || !hmac.Equal([]byte(choice.ReviewID), []byte(s.reviewID(cookie, userID, session))) {
		return "", ErrMCPOAuthRequest
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}

	// The ID above varies by session. The replay guard must not.
	d := domain.MCPOAuthDecision{
		UserID: userID, RequestDigest: mcpOAuthDigest(cookie), IssuedAt: req.IssuedAt,
	}
	response := url.Values{"state": {string(req.State)}, "iss": {s.Origin()}}
	if choice.Decision == "allow" {
		code, err := newMCPOAuthCode()
		if err != nil {
			return "", err
		}
		d.Approval = &domain.MCPOAuthApproval{CodeDigest: mcpOAuthDigest(code), Binding: s.binding(req)}
		response.Set("code", code)
	} else {
		response.Set("error", "access_denied")
	}
	if err := s.decisions.ConsumeDecision(ctx, d); err != nil {
		if errors.Is(err, ports.ErrNotFound) {
			return "", ErrMCPOAuthRequest
		}
		return "", fmt.Errorf("consume MCP authorization decision: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	// Policy forbids any existing query or fragment. Preserve the exact
	// registered callback; encode the opaque client state as one parameter.
	return s.policy.clients[req.ClientID].RedirectURI + "?" + response.Encode(), nil
}
