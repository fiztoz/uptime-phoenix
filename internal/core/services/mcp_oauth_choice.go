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
// Neither the account nor the app's request can be replaced here. Scope is what
// the owner allows; it is empty on a denial. An approval without one is read-only,
// whatever the app asked for.
type MCPOAuthChoice struct {
	ReviewID string
	Decision string
	Scope    string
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

	scope := ""
	if choice.Decision == "allow" {
		if scope, err = s.allowedScope(ctx, userID, choice.Scope); err != nil {
			return "", err
		}
	} else if choice.Scope != "" {
		return "", ErrMCPOAuthRequest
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
		binding := s.binding(req)
		binding.Scope = scope
		d.Approval = &domain.MCPOAuthApproval{CodeDigest: mcpOAuthDigest(code), Binding: binding}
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
	return s.binding(req).RedirectURI + "?" + response.Encode(), nil
}

// allowedScope returns the scope to store, or refuses one the owner cannot give.
func (s *MCPOAuthBrowser) allowedScope(ctx context.Context, userID int64, chosen string) (string, error) {
	if chosen == "" {
		return domain.MCPOAuthPermissions{}.Scope(), nil
	}
	wanted, ok := domain.ParseMCPOAuthScope(chosen)
	if !ok {
		return "", ErrMCPOAuthRequest
	}
	offered, err := s.offered(ctx, userID)
	if err != nil {
		return "", err
	}
	if !offered.Covers(wanted) {
		return "", ErrMCPOAuthRequest
	}
	return chosen, nil
}

// offered returns the permissions this owner may add to an app right now.
func (s *MCPOAuthBrowser) offered(ctx context.Context, userID int64) (domain.MCPOAuthPermissions, error) {
	if s.owners == nil {
		return domain.MCPOAuthPermissions{}, nil
	}
	admin, err := s.owners.IsAdmin(WithLiveAccess(ctx), userID)
	if err != nil {
		return domain.MCPOAuthPermissions{}, fmt.Errorf("resolve MCP app owner: %w", err)
	}
	return domain.MCPOAuthPermissions{Regional: admin, Write: admin}, nil
}
