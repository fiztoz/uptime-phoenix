package domain

import "time"

// APIKey represents an API key for programmatic access.
type APIKey struct {
	ID        int64
	UserID    int64
	Name      string
	KeyHash   string // SHA-256 of the actual key
	Active    bool
	ExpiresAt *time.Time
	Scopes    []string // e.g. ["read", "write", "metrics"]
	// LastUsedAt is when a request was last accepted with this key, in UTC at
	// second precision, recorded at most once per APIKeyActivityInterval.
	// Nil means no accepted use since recording began.
	LastUsedAt *time.Time
	CreatedAt  time.Time
}

// APIKeyActivityInterval bounds how often an accepted key's last use is
// written, so a busy automation key costs about one write a minute.
const APIKeyActivityInterval = time.Minute

// APIKeyUseDue reports whether a use at now should be recorded over last.
// It never moves the stored time backward, even across skewed clocks.
func APIKeyUseDue(last *time.Time, now time.Time) bool {
	return last == nil || !last.After(now.Add(-APIKeyActivityInterval))
}
