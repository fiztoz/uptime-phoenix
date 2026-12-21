package domain_test

import (
	"testing"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

func TestAPIKeySurfaceScopes(t *testing.T) {
	for _, s := range []string{"read", "write", "metrics", "mcp", "mcp:read", "ext:*", "ext:one", "ext:one:read"} {
		if !domain.ValidAPIKeyScope(s) {
			t.Errorf("scope %q should be accepted", s)
		}
	}
	for _, s := range []string{"", "unrecognized", domain.MCPAutomationScope, "metrics:read", "ext:", "ext:*:read", "ext:One", "ext:one:write", "ext:one:read:read"} {
		if domain.ValidAPIKeyScope(s) {
			t.Errorf("unexpected scope %q", s)
		}
	}
	for _, tc := range []struct {
		scopes []string
		want   domain.ExtensionLevel
	}{
		{[]string{"read", "mcp"}, ""},
		{[]string{"ext:one:read"}, domain.ExtensionRead},
		{[]string{"ext:two", "ext:one:read"}, domain.ExtensionRead},
		{[]string{"ext:one"}, domain.ExtensionWrite},
		{[]string{"ext:*"}, domain.ExtensionWrite},
	} {
		if got := domain.APIKeyExtensionLevel(tc.scopes, "one"); got != tc.want {
			t.Errorf("scopes %v: got %q, want %q", tc.scopes, got, tc.want)
		}
	}
	if !domain.APIKeyHasScope([]string{"mcp:read"}, "mcp") || domain.APIKeyHasScope([]string{"mcp"}, "read") {
		t.Fatal("MCP and REST surface scopes differ")
	}
	// An enrolled key reaches /api/mcp like mcp:read and nothing else.
	automation := []string{domain.MCPAutomationScope}
	if !domain.APIKeyHasScope(automation, "mcp") || domain.APIKeyHasScope(automation, "read") ||
		domain.APIKeyHasScope(automation, "write") || domain.APIKeyHasScope(automation, "mcp:read") ||
		domain.APIKeyExtensionLevel(automation, "one") != "" {
		t.Fatal("the automation scope must reach /api/mcp only")
	}
}
