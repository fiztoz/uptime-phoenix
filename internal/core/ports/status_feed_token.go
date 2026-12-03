package ports

import "errors"

// ErrStatusFeedToken is returned for malformed, forged, or revoked feed tokens.
var ErrStatusFeedToken = errors.New("invalid status feed token")

// StatusFeedTokenCodec issues and verifies bearer capabilities for protected
// status-page Atom and iCalendar feeds. Tokens are scoped to one status page
// and bound to its current access-code hash so changing the code revokes them.
type StatusFeedTokenCodec interface {
	// Issue mints a feed capability for statusPageID and its current access hash.
	Issue(statusPageID int64, accessHash string) (token string, err error)
	// Verify checks signature, page scope, and current access-hash binding.
	Verify(token string, statusPageID int64, accessHash string) error
}
