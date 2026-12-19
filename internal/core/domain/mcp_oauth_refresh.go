package domain

// MCPOAuthRefreshLimit tells a client when to retry the still-current refresh
// token. The rejected request does not consume that token or issue a new one.
type MCPOAuthRefreshLimit struct {
	RetryAfterSeconds int64
}

func (e *MCPOAuthRefreshLimit) Error() string { return "MCP refresh rate limited" }

// NextMCPRefreshSchedule reserves one successful rotation using database epoch
// seconds. The grant accrues at most three slots, adding one every five minutes.
// The caller commits the returned schedule together with both new digests.
func NextMCPRefreshSchedule(now, scheduledUntil int64) (int64, error) {
	const interval, burst = 300, 3
	limit := now + (burst-1)*interval
	if scheduledUntil > limit {
		return scheduledUntil, &MCPOAuthRefreshLimit{RetryAfterSeconds: scheduledUntil - limit}
	}
	return max(now, scheduledUntil) + interval, nil
}
