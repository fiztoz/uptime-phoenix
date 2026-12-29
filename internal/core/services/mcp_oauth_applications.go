package services

import (
	"context"
	"errors"
	"fmt"
	"time"
)

const mcpApplicationsPageSize = 50

// MCPOAuthApplication is one revocable connection, not a client-wide grant.
// A missing current binding suppresses the name and effective scope, not the
// ability to revoke. No callback, challenge or credential leaves this service.
// LastUsedAt is zero until an access token for this grant is accepted.
type MCPOAuthApplication struct {
	GrantID                              int64
	ClientID, ClientName, EffectiveScope string
	IssuedAt, ExpiresAt, LastUsedAt      time.Time
}

// MCPOAuthApplicationPage uses an exclusive grant ID cursor. Zero ends paging.
type MCPOAuthApplicationPage struct {
	Applications []MCPOAuthApplication
	NextBeforeID int64
}

// Origin returns the trusted browser origin of the configured MCP resource.
func (s *MCPOAuthAccess) Origin() string { return s.policy.origin() }

// ListOwned lists only the authenticated session owner's connections. Admin
// status grants no override. Each grant is independently revocable, even if
// several grants share the same client registration.
func (s *MCPOAuthAccess) ListOwned(ctx context.Context, userID, beforeID int64) (MCPOAuthApplicationPage, error) {
	var empty MCPOAuthApplicationPage
	if userID <= 0 || beforeID < 0 {
		return empty, ErrMCPOAuthRequest
	}
	grants, err := s.store.ListOwned(ctx, userID, beforeID, mcpApplicationsPageSize+1)
	if err != nil {
		return empty, fmt.Errorf("list MCP applications: %w", err)
	}
	page := MCPOAuthApplicationPage{Applications: make([]MCPOAuthApplication, 0, len(grants))}
	previous := beforeID
	for _, g := range grants {
		if g.UserID != userID || g.ID <= 0 || (previous != 0 && g.ID >= previous) || !mcpStoredClientID.MatchString(g.Binding.ClientID) {
			return empty, errors.New("invalid MCP application page")
		}
		if len(page.Applications) == mcpApplicationsPageSize {
			page.NextBeforeID = previous
			break
		}
		app := MCPOAuthApplication{
			GrantID: g.ID, ClientID: g.Binding.ClientID,
			IssuedAt: time.Unix(g.IssuedAt, 0).UTC(), ExpiresAt: time.Unix(g.ExpiresAt, 0).UTC(),
		}
		if g.LastUsedAt > 0 {
			app.LastUsedAt = time.Unix(g.LastUsedAt, 0).UTC()
		}
		if s.policy.validBinding(g.Binding) {
			client, _ := s.policy.client(g.Binding.ClientID, g.Binding.RedirectURI)
			app.ClientName = client.Name
			app.EffectiveScope = g.Binding.Scope
		}
		page.Applications = append(page.Applications, app)
		previous = g.ID
	}
	if err := ctx.Err(); err != nil {
		return empty, err
	}
	return page, nil
}
