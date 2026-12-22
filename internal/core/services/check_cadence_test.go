package services

import (
	"testing"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

func TestNextCheckDelay(t *testing.T) {
	limited := func(after time.Duration) *ports.RateLimit { return &ports.RateLimit{RetryAfter: after} }
	for _, tc := range []struct {
		name            string
		interval, retry int
		status          domain.Status
		limit           *ports.RateLimit
		want            time.Duration
	}{
		{"up", 60, 20, domain.StatusUp, nil, 60 * time.Second},
		{"pending uses a faster retry", 60, 20, domain.StatusPending, nil, 20 * time.Second},
		{"pending uses a slower retry", 20, 60, domain.StatusPending, nil, 60 * time.Second},
		{"pending without a retry interval", 60, 0, domain.StatusPending, nil, 60 * time.Second},
		{"confirmed down returns to interval", 60, 20, domain.StatusDown, nil, 60 * time.Second},
		{"maintenance", 60, 20, domain.StatusMaintenance, nil, 60 * time.Second},
		{"rate limit stops fast retries", 60, 20, domain.StatusPending, limited(0), 60 * time.Second},
		{"rate limit keeps a slower retry", 20, 60, domain.StatusPending, limited(0), 60 * time.Second},
		{"short retry-after never speeds up checks", 60, 20, domain.StatusDown, limited(5 * time.Second), 60 * time.Second},
		{"retry-after is honored", 60, 20, domain.StatusPending, limited(90 * time.Second), 90 * time.Second},
		{"retry-after is capped", 60, 20, domain.StatusDown, limited(24 * time.Hour), 120 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := &domain.Monitor{Interval: tc.interval, RetryInterval: tc.retry}
			if got := NextCheckDelay(m, tc.status, tc.limit); got != tc.want {
				t.Fatalf("got %s, want %s", got, tc.want)
			}
		})
	}
}

// A backoff longer than the freshness window would turn a rate-limited monitor
// UNKNOWN between two checks.
func TestNextCheckDelayStaysInsideFreshnessWindow(t *testing.T) {
	for _, cfg := range [][2]int{{5, 0}, {30, 10}, {60, 20}, {20, 60}, {3600, 60}} {
		m := &domain.Monitor{Interval: cfg[0], RetryInterval: cfg[1], Timeout: 5}
		fresh, err := RegionalFreshnessWindow(m.Interval, m.RetryInterval, m.Timeout)
		if err != nil {
			t.Fatal(err)
		}
		if got := NextCheckDelay(m, domain.StatusDown, &ports.RateLimit{RetryAfter: 1000 * time.Hour}); got >= fresh {
			t.Fatalf("interval %d retry %d: backoff %s outlives fresh evidence %s", cfg[0], cfg[1], got, fresh)
		}
	}
}
