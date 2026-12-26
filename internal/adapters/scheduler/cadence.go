package scheduler

import (
	"errors"
	"sync"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

// checkCadence remembers the last recorded outcome that moves a hub monitor off
// its plain interval: an unconfirmed failure or a rate-limited check. The delay
// is computed when the next check is considered, so an edited interval applies
// at once.
type checkCadence struct {
	outcomes sync.Map // monitorID int64 -> checkOutcome
}

type checkOutcome struct {
	at     time.Time
	status domain.Status
	limit  *ports.RateLimit
}

// started forgets the previous outcome. The plain interval applies until the
// running check is recorded, so a slow check never overlaps its own retry.
func (c *checkCadence) started(monitorID int64) { c.outcomes.Delete(monitorID) }

// recorded keeps the outcome when it changes the pace of the next check.
func (c *checkCadence) recorded(monitorID int64, status domain.Status, limit *ports.RateLimit, at time.Time) {
	if status != domain.StatusPending && limit == nil {
		c.outcomes.Delete(monitorID)
		return
	}
	c.outcomes.Store(monitorID, checkOutcome{at: at, status: status, limit: limit})
}

// settingsChanged reports whether a result was not stored because its monitor is checked
// with other settings by now. The monitor is then due at once.
func (c *checkCadence) settingsChanged(monitorID int64, lastCheck *sync.Map, err error) bool {
	if !errors.Is(err, ports.ErrSettingsChanged) {
		return false
	}
	lastCheck.Delete(monitorID)
	return true
}

// due reports whether m should be checked at now. A retry or a backoff counts
// from the end of the previous check, as on a remote probe. Everything else
// keeps the hub's fixed rate from the start of the previous check.
func (c *checkCadence) due(m *domain.Monitor, lastCheck *sync.Map, now time.Time) bool {
	if m.Interval <= 0 {
		return false
	}
	last, ok := lastCheck.Load(m.ID)
	if !ok {
		// Never checked — always run.
		return true
	}
	if v, ok := c.outcomes.Load(m.ID); ok {
		outcome := v.(checkOutcome)
		if outcome.limit != nil || m.RetryInterval > 0 {
			return now.Sub(outcome.at) >= services.NextCheckDelay(m, outcome.status, outcome.limit)
		}
	}
	return now.Sub(last.(time.Time)) >= time.Duration(m.Interval)*time.Second
}
