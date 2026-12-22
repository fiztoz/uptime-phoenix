package services

import (
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

// NextCheckDelay returns how long a scheduler waits after a recorded check
// before it starts the next one. The hub schedulers and the remote probe
// scheduler share it, so a monitor confirms a failure at the same pace
// wherever it runs.
//
//   - PENDING (a failure inside the retry window) waits retry_interval when it
//     is set. Every other status waits interval.
//   - A rate-limited check never retries sooner than interval: probing faster
//     would extend the block. A longer Retry-After is honored up to twice the
//     longer of the two configured intervals. RegionalFreshnessWindow allows
//     that gap (plus the check timeout), so backing off cannot make the
//     monitor's own evidence expire to UNKNOWN.
func NextCheckDelay(m *domain.Monitor, status domain.Status, limit *ports.RateLimit) time.Duration {
	interval := time.Duration(m.Interval) * time.Second
	retry := time.Duration(m.RetryInterval) * time.Second
	delay := interval
	if status == domain.StatusPending && retry > 0 {
		delay = retry
	}
	if limit == nil {
		return delay
	}
	return max(delay, interval, min(limit.RetryAfter, 2*max(interval, retry)))
}
