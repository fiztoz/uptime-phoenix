package domain

import (
	"slices"
	"strings"
)

// MCPOAuthPermissions is what an owner lets one connected app do besides reading
// the monitoring data they can see. Both need an administrator, checked again on
// every request: consent bounds an app, it never grants its owner anything.
type MCPOAuthPermissions struct {
	// Regional adds regional health and the status-page incidents.
	Regional bool
	// Write adds the tools that pause and resume monitors, acknowledge alerts
	// and create maintenance windows.
	Write bool
}

// Scope returns the one spelling that is stored and sent to apps. The names are
// those of the API key scopes, and read access is always one of them, so an app
// finds what it asked for. It fits the 32 characters of the stored column.
func (p MCPOAuthPermissions) Scope() string {
	scope := "mcp:read"
	if p.Regional {
		scope += " " + RegionalReadScope
	}
	if p.Write {
		scope += " mcp"
	}
	return scope
}

// ParseMCPOAuthScope accepts a scope only in the spelling Scope returns.
func ParseMCPOAuthScope(scope string) (MCPOAuthPermissions, bool) {
	names := strings.Split(scope, " ")
	p := MCPOAuthPermissions{Regional: slices.Contains(names, RegionalReadScope), Write: slices.Contains(names, "mcp")}
	if p.Scope() != scope {
		return MCPOAuthPermissions{}, false
	}
	return p, true
}

// Covers reports whether p allows everything q allows.
func (p MCPOAuthPermissions) Covers(q MCPOAuthPermissions) bool {
	return (p.Regional || !q.Regional) && (p.Write || !q.Write)
}

// MCPOAuthBinding fixes the consented client, redirect, audience, scope and S256 challenge.
type MCPOAuthBinding struct {
	ClientID, RedirectURI, Resource, Scope, CodeChallenge string
}

// MCPOAuthRequestLifetimeSeconds bounds a browser request from initial issuance,
// not from review or submission of the decision.
const MCPOAuthRequestLifetimeSeconds = 600

// MCPOAuthDecision consumes the original sealed request, not a session-specific
// review ID. IssuedAt is UTC epoch seconds. A nil approval means explicit denial.
type MCPOAuthDecision struct {
	UserID        int64
	RequestDigest string
	IssuedAt      int64
	Approval      *MCPOAuthApproval
}

// MCPOAuthApproval holds only the pending code digest and validated binding.
type MCPOAuthApproval struct {
	CodeDigest string
	Binding    MCPOAuthBinding
}

// MCPOAuthGrant is the non-credential portion of a live grant for policy checks.
type MCPOAuthGrant struct {
	ID, UserID int64
	Binding    MCPOAuthBinding
}

// MCPOAuthIssuedGrant is an owner's outstanding authorization, independent
// of the shorter access-token lifetime. All dates are UTC epoch seconds.
// LastUsedAt is zero until an access token is accepted; see
// MCPOAuthActivityIntervalSeconds. Issuance, refresh and expiry never set it.
type MCPOAuthIssuedGrant struct {
	MCPOAuthGrant
	IssuedAt, ExpiresAt, LastUsedAt int64
}

// MCPOAuthActivityIntervalSeconds bounds activity writes. A grant's last use
// advances only when the stored value is at least this old, so it may trail
// the most recent accepted access token by up to this interval.
const MCPOAuthActivityIntervalSeconds = 60

// MCPOAuthTokenDigests are the only token representations allowed across the storage boundary.
type MCPOAuthTokenDigests struct {
	Access, Refresh string
}
