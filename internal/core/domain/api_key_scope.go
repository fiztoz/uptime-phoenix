package domain

import (
	"slices"
	"strings"
)

// APIKeyPrincipal carries the non-secret key metadata of an authenticated request.
type APIKeyPrincipal struct {
	ID     int64
	Scopes []string
}

// RegionalReadScope adds redacted region detail to an existing read surface.
const RegionalReadScope = "regional:read"

// ValidAPIKeyScope reports whether scope names a supported Phoenix surface.
func ValidAPIKeyScope(scope string) bool {
	switch scope {
	case "read", "write", "metrics", "mcp", "mcp:read", "ext:*", RegionalReadScope:
		return true
	default:
		_, _, ok := ParseExtensionScope(scope)
		return ok
	}
}

// ParseExtensionScope returns the concrete extension and whether access is capped at read.
func ParseExtensionScope(scope string) (id string, readOnly, ok bool) {
	rest, ok := strings.CutPrefix(scope, "ext:")
	if !ok {
		return "", false, false
	}
	id, readOnly = strings.CutSuffix(rest, ":read")
	return id, readOnly, ValidExtensionID(id)
}

// APIKeyHasScope checks a surface, including the read-only MCP variant.
func APIKeyHasScope(scopes []string, required string) bool {
	return required == "" || slices.Contains(scopes, required) ||
		(required == "mcp" && slices.Contains(scopes, "mcp:read"))
}

// APIKeyExtensionLevel is the key's upper bound on this extension.
// The caller must intersect it with the owner's current grant.
func APIKeyExtensionLevel(scopes []string, extensionID string) ExtensionLevel {
	if !ValidExtensionID(extensionID) {
		return ""
	}
	if slices.Contains(scopes, "ext:*") || slices.Contains(scopes, "ext:"+extensionID) {
		return ExtensionWrite
	}
	if slices.Contains(scopes, "ext:"+extensionID+":read") {
		return ExtensionRead
	}
	return ""
}
