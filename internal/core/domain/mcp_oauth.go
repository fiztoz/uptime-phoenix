package domain

// MCPOAuthBinding fixes the consented client, redirect, audience, scope and S256 challenge.
type MCPOAuthBinding struct {
	ClientID, RedirectURI, Resource, Scope, CodeChallenge string
}

// MCPOAuthTokenDigests are the only token representations allowed across the storage boundary.
type MCPOAuthTokenDigests struct {
	Access, Refresh string
}
