package handlers

import (
	"context"

	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

// MCPOAuthCaller is the external read-only identity of one /api/mcp request
// authenticated by an OAuth access token. It holds no credential material and
// no owner privileges: resource access is decided live by AccessService.
type MCPOAuthCaller struct {
	services.MCPOAuthPrincipal
	// Recheck reports whether the presented token is still its grant's current
	// access token for an active owner. Call it before releasing a response:
	// a refresh or revocation can supersede the token mid-request.
	Recheck func(context.Context) error
}
