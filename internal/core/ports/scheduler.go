package ports

import (
	"context"
	"time"
)

// Scheduler defines the interface for scheduling monitor checks.
type Scheduler interface {
	Run(ctx context.Context) error
}

// CronScheduleChecker tells whether an expression is a schedule at all. It is
// optional: evaluators without it accept every expression.
type CronScheduleChecker interface {
	// StartsEver reports whether expr can be parsed and has a start after now.
	StartsEver(expr string, now time.Time, loc *time.Location) bool
}

// CronEvaluator evaluates whether a cron expression is currently within an active window.
// This port keeps cron library usage out of the core/services layer.
type CronEvaluator interface {
	// IsWindowActive returns true if `now` falls within the half-open interval
	// [lastScheduledStart, lastScheduledStart + durationMinutes) evaluated in loc.
	// A nil loc is treated as UTC. Fixed single windows are NOT evaluated here —
	// only cron strategy uses this port.
	IsWindowActive(cronExpr string, durationMinutes int, now time.Time, loc *time.Location) bool
	// StartsWithin tests for a scheduled start in (now,until].
	StartsWithin(expr string, now, until time.Time, loc *time.Location) bool
}
