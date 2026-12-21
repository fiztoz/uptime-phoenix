package http

import (
	"net/http"

	"github.com/labstack/echo/v4"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/http/handlers"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/http/middleware"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

// MCPOAuthRoutes is OAuth for external MCP clients: authorization, browser
// consent, token, discovery and Connected Applications. Bootstrap builds it
// only when MCP_OAUTH_ENABLED is true, together with RouterOptions.MCPOAuth,
// so the tokens it issues are the ones /api/mcp accepts. Every handler is
// required.
type MCPOAuthRoutes struct {
	Browser      *handlers.MCPOAuthBrowserHandlers
	Token        *handlers.MCPOAuthTokenHandlers
	Discovery    *handlers.MCPOAuthDiscoveryHandlers
	Applications *handlers.MCPOAuthApplicationHandlers
}

func (r *MCPOAuthRoutes) complete() bool {
	return r != nil && r.Browser != nil && r.Token != nil && r.Discovery != nil && r.Applications != nil
}

// mcpOAuthDiscoveryPaths are the metadata documents MCP clients look for.
var mcpOAuthDiscoveryPaths = []string{
	handlers.MCPOAuthResourceMetadataPath + "/api/mcp",
	handlers.MCPOAuthResourceMetadataPath,
	handlers.MCPOAuthServerMetadataPath,
}

// mountMCPOAuth registers the OAuth routes with their admission limits, or,
// when OAuth is off, answers its protocol paths with a bare 404. Without that
// the SPA fallback would answer them with HTML and a 200, and a client looking
// for OAuth metadata would get a page instead of "there is none". The consent
// page and the Connected apps section probe these APIs and stay hidden on 404.
func mountMCPOAuth(e *echo.Echo, routes *MCPOAuthRoutes, oauth *services.MCPOAuthAccess, authSvc *services.AuthService, redisURL string) {
	if !routes.complete() || oauth == nil || authSvc == nil {
		absent := func(c echo.Context) error { return c.NoContent(http.StatusNotFound) }
		for _, path := range mcpOAuthDiscoveryPaths {
			e.GET(path, absent)
		}
		e.GET(handlers.MCPOAuthAuthorizePath, absent)
		e.POST(handlers.MCPOAuthTokenPath, absent)
		return
	}
	for _, path := range mcpOAuthDiscoveryPaths {
		if path == handlers.MCPOAuthServerMetadataPath {
			e.GET(path, routes.Discovery.AuthorizationServer)
		} else {
			e.GET(path, routes.Discovery.ProtectedResource)
		}
	}
	e.GET(handlers.MCPOAuthAuthorizePath, routes.Browser.Begin, middleware.MCPOAuthAuthorizeAdmission(redisURL))
	e.POST(handlers.MCPOAuthTokenPath, routes.Token.Token, middleware.MCPOAuthTokenAdmission(redisURL))

	// Consent and Connected Applications act for the signed-in browser only:
	// session middleware, never an API key or an OAuth token. Each handler
	// also requires HTTPS on the configured origin and checks Origin.
	session := e.Group("/api/auth", middleware.AuthMiddleware(authSvc))
	session.POST("/mcp-consent/review", routes.Browser.Review)
	session.POST("/mcp-consent/decision", routes.Browser.Decide)
	session.GET("/connected-applications", routes.Applications.List)
	session.DELETE("/connected-applications/:id", routes.Applications.Revoke)
}
