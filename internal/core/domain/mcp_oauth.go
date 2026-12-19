package domain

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
