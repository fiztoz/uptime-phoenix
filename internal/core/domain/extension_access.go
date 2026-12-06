package domain

import (
	"regexp"
	"time"
)

// ExtensionLevel describes an owner's grant on one catalog entry.
type ExtensionLevel string

const (
	ExtensionView  ExtensionLevel = "view"
	ExtensionRead  ExtensionLevel = "read"
	ExtensionWrite ExtensionLevel = "write"
)

// AtLeast compares valid grant levels. Unknown or missing levels never authorize.
func (l ExtensionLevel) AtLeast(required ExtensionLevel) bool {
	switch required {
	case ExtensionView:
		return l == ExtensionView || l == ExtensionRead || l == ExtensionWrite
	case ExtensionRead:
		return l == ExtensionRead || l == ExtensionWrite
	case ExtensionWrite:
		return l == ExtensionWrite
	default:
		return false
	}
}

var extensionIDPattern = regexp.MustCompile("^[a-z0-9]([-a-z0-9]*[a-z0-9])?$")

// ValidExtensionID accepts a concrete catalog ID (one DNS-1123 label).
func ValidExtensionID(id string) bool {
	return len(id) <= 63 && extensionIDPattern.MatchString(id)
}

// ExtensionGrant is a named or wildcard grant. GrantedBy is zero for a
// migration or a legacy capability change whose original grantor is unknown.
type ExtensionGrant struct {
	ExtensionID string
	Level       ExtensionLevel
	GrantedBy   int64
	GrantedAt   time.Time
}
