package domain

import "testing"

func TestMCPOAuthScopeSpelling(t *testing.T) {
	for scope, want := range map[string]MCPOAuthPermissions{
		"mcp:read":                   {},
		"mcp:read regional:read":     {Regional: true},
		"mcp:read mcp":               {Write: true},
		"mcp:read regional:read mcp": {Regional: true, Write: true},
	} {
		got, ok := ParseMCPOAuthScope(scope)
		if !ok || got != want || got.Scope() != scope {
			t.Errorf("%q parsed as %+v, %v", scope, got, ok)
		}
		if len(scope) > 32 {
			t.Errorf("%q does not fit the stored column", scope)
		}
	}
	for _, scope := range []string{"", "mcp", "regional:read", "mcp mcp:read", "mcp:read  mcp", "mcp:read mcp mcp", "mcp:read write", "mcp:read ext:*", "MCP:READ"} {
		if got, ok := ParseMCPOAuthScope(scope); ok || got != (MCPOAuthPermissions{}) {
			t.Errorf("accepted %q as %+v", scope, got)
		}
	}
	all := MCPOAuthPermissions{Regional: true, Write: true}
	if !all.Covers(MCPOAuthPermissions{Write: true}) || (MCPOAuthPermissions{Regional: true}).Covers(all) || !(MCPOAuthPermissions{}).Covers(MCPOAuthPermissions{}) {
		t.Error("wrong permission comparison")
	}
}
