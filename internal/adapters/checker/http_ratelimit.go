package checker

import (
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

// httpRateLimit reports a target that asked to be checked less often: a 429,
// or a 503 that names a Retry-After. Only a failed check counts, so a monitor
// that accepts such a status keeps its configured pace.
func httpRateLimit(status domain.Status, resp *http.Response, now time.Time) *ports.RateLimit {
	if status != domain.StatusDown {
		return nil
	}
	after, named := parseRetryAfter(resp.Header.Get("Retry-After"), now)
	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable && named {
		return &ports.RateLimit{RetryAfter: after}
	}
	return nil
}

// parseRetryAfter reads both forms of the header (RFC 9110 §10.2.3): a number
// of seconds or an HTTP date. The scheduler caps the result.
func parseRetryAfter(value string, now time.Time) (time.Duration, bool) {
	value = strings.TrimSpace(value)
	if seconds, err := strconv.ParseInt(value, 10, 64); err == nil {
		if seconds < 0 {
			return 0, false
		}
		return time.Duration(min(seconds, math.MaxInt32)) * time.Second, true
	}
	at, err := http.ParseTime(value)
	if err != nil {
		return 0, false
	}
	return max(at.Sub(now), 0), true
}
