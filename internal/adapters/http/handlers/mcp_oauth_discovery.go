package handlers

import (
	"net/http"

	"github.com/labstack/echo/v4"

	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

// Paths of the OAuth routes for external MCP clients. The metadata below
// names the first two, so the routes must be mounted at exactly these paths.
const (
	MCPOAuthAuthorizePath = "/oauth/authorize"
	MCPOAuthTokenPath     = "/oauth/token"
	// MCPOAuthServerMetadataPath is RFC 8414 metadata for an issuer with no path.
	MCPOAuthServerMetadataPath = "/.well-known/oauth-authorization-server"
	// MCPOAuthResourceMetadataPath is RFC 9728 metadata. Serve it both here and
	// with the resource's path appended (MCPOAuthResourceMetadataPath+"/api/mcp"),
	// which MCP clients try first.
	MCPOAuthResourceMetadataPath = "/.well-known/oauth-protected-resource"
)

// mcpOAuthMetadataMaxAge lets clients cache metadata briefly. It changes only
// with configuration, and a short lifetime keeps a disabled server from being
// advertised for long.
const mcpOAuthMetadataMaxAge = "public, max-age=300"

type mcpProtectedResourceView struct {
	Resource               string   `json:"resource"`
	AuthorizationServers   []string `json:"authorization_servers"`
	ScopesSupported        []string `json:"scopes_supported"`
	BearerMethodsSupported []string `json:"bearer_methods_supported"`
}

type mcpAuthorizationServerView struct {
	Issuer                                     string   `json:"issuer"`
	AuthorizationEndpoint                      string   `json:"authorization_endpoint"`
	TokenEndpoint                              string   `json:"token_endpoint"`
	ResponseTypesSupported                     []string `json:"response_types_supported"`
	ResponseModesSupported                     []string `json:"response_modes_supported"`
	GrantTypesSupported                        []string `json:"grant_types_supported"`
	TokenEndpointAuthMethodsSupported          []string `json:"token_endpoint_auth_methods_supported"`
	CodeChallengeMethodsSupported              []string `json:"code_challenge_methods_supported"`
	ScopesSupported                            []string `json:"scopes_supported"`
	AuthorizationResponseIssParameterSupported bool     `json:"authorization_response_iss_parameter_supported"`
	ClientIDMetadataDocumentSupported          bool     `json:"client_id_metadata_document_supported,omitempty"`
}

// MCPOAuthDiscoveryHandlers publishes RFC 9728 protected-resource metadata
// and RFC 8414 authorization-server metadata for external MCP clients. Every
// value comes from the configured policy, never from a request's Host or
// forwarding headers, and it advertises only what is implemented: public
// clients, registered or known to Phoenix, the code flow with S256 PKCE, refresh rotation and
// the one read scope. No registration, revocation or OpenID endpoints.
// NewRouter mounts both documents only with the rest of the OAuth runtime
// (MCP_OAUTH_ENABLED): advertising a server that cannot complete a flow would
// strand clients.
type MCPOAuthDiscoveryHandlers struct {
	resource mcpProtectedResourceView
	server   mcpAuthorizationServerView
}

// NewMCPOAuthDiscoveryHandlers fixes both documents from the policy.
func NewMCPOAuthDiscoveryHandlers(policy *services.MCPOAuthPolicy) *MCPOAuthDiscoveryHandlers {
	origin := policy.Origin()
	scopes := []string{services.MCPOAuthScope}
	return &MCPOAuthDiscoveryHandlers{
		resource: mcpProtectedResourceView{
			Resource:               policy.Resource(),
			AuthorizationServers:   []string{origin},
			ScopesSupported:        scopes,
			BearerMethodsSupported: []string{"header"},
		},
		server: mcpAuthorizationServerView{
			Issuer:                            origin,
			AuthorizationEndpoint:             origin + MCPOAuthAuthorizePath,
			TokenEndpoint:                     origin + MCPOAuthTokenPath,
			ResponseTypesSupported:            []string{"code"},
			ResponseModesSupported:            []string{"query"},
			GrantTypesSupported:               []string{"authorization_code", "refresh_token"},
			TokenEndpointAuthMethodsSupported: []string{"none"},
			CodeChallengeMethodsSupported:     []string{"S256"},
			ScopesSupported:                   scopes,
			// The consent callback always carries iss (RFC 9207).
			AuthorizationResponseIssParameterSupported: true,
			// Tells the apps Phoenix knows to identify themselves.
			ClientIDMetadataDocumentSupported: policy.KnownApps(),
		},
	}
}

// ProtectedResource serves RFC 9728 metadata for /api/mcp.
func (h *MCPOAuthDiscoveryHandlers) ProtectedResource(c echo.Context) error {
	c.Response().Header().Set("Cache-Control", mcpOAuthMetadataMaxAge)
	return c.JSON(http.StatusOK, h.resource)
}

// AuthorizationServer serves RFC 8414 metadata for the Phoenix issuer.
func (h *MCPOAuthDiscoveryHandlers) AuthorizationServer(c echo.Context) error {
	c.Response().Header().Set("Cache-Control", mcpOAuthMetadataMaxAge)
	return c.JSON(http.StatusOK, h.server)
}
