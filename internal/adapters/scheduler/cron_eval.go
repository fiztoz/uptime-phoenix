// Package scheduler provides adapters for the ports.Scheduler and ports.CronEvaluator interfaces.
package scheduler

import (
	"strings"
	"time"

	"github.com/robfig/cron/v3"
)

// CronEvaluator implements ports.CronEvaluator using robfig/cron/v3.
type CronEvaluator struct{}

// NewCronEvaluator creates a new cron evaluator.
func NewCronEvaluator() *CronEvaluator {
	return &CronEvaluator{}
}

// maxCronExpressionBytes is the longest expression a region accepts.
const maxCronExpressionBytes = 4096

var maintenanceCronParser = cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow | cron.Descriptor)

// IsWindowActive parses the cron expression and checks if now is within an
// active half-open window [start, start+duration) after a scheduled start,
// evaluated in loc. A nil loc is treated as UTC.
//
// Cron schedules are location-aware: "0 2 * * *" in Asia/Bangkok means 02:00
// Bangkok time, not 02:00 UTC. Fixed single windows are handled by the service
// against absolute UTC bounds and never reach this method.
func (CronEvaluator) IsWindowActive(cronExpr string, durationMinutes int, now time.Time, loc *time.Location) bool {
	if loc == nil {
		loc = time.UTC
	}
	sched, err := maintenanceCronParser.Parse(cronExpr)
	if err != nil {
		return false
	}

	// Evaluate in the window's location so wall-clock hours match the operator's intent.
	nowLocal := now.In(loc)

	// A window is active iff a start is in (now-duration,now]. Look up
	// the first candidate directly, preserving the existing 30-day horizon.
	if durationMinutes <= 0 {
		return false
	}
	duration := time.Duration(min(durationMinutes, 30*24*60)) * time.Minute
	if interval, ok := sched.(cron.ConstantDelaySchedule); ok {
		// Relative @every schedules use the historical evaluation anchor.
		first := interval.Next(nowLocal.Add(-30 * 24 * time.Hour))
		if first.After(nowLocal) {
			return false
		}
		last := first.Add((nowLocal.Sub(first) / interval.Delay) * interval.Delay)
		return nowLocal.Before(last.Add(duration))
	}
	next := sched.Next(nowLocal.Add(-duration))
	return !next.IsZero() && !next.After(nowLocal)
}

// StartsWithin reports whether the next scheduled start falls in (now,until].
func (e CronEvaluator) StartsWithin(expr string, now, until time.Time, loc *time.Location) bool {
	next, ok := e.NextStart(expr, now, loc)
	return ok && !next.After(until)
}

// NextStart returns the first scheduled start after now in loc (nil means UTC),
// or false when expr is not a schedule or never starts again.
func (CronEvaluator) NextStart(expr string, now time.Time, loc *time.Location) (time.Time, bool) {
	if loc == nil {
		loc = time.UTC
	}
	sched, err := maintenanceCronParser.Parse(expr)
	if err != nil {
		return time.Time{}, false
	}
	now = now.In(loc)
	next := sched.Next(now)
	if interval, ok := sched.(cron.ConstantDelaySchedule); ok {
		// Preserve the same phase used by IsWindowActive for relative intervals.
		first := interval.Next(now.Add(-30 * 24 * time.Hour))
		next = first
		if !first.After(now) {
			next = first.Add((now.Sub(first)/interval.Delay + 1) * interval.Delay)
		}
	}
	return next, !next.IsZero()
}

// StartsEver reports whether expr is a schedule with a start after now. A zone
// inside the expression must name a place, not the host's own setting.
func (CronEvaluator) StartsEver(expr string, now time.Time, loc *time.Location) bool {
	if loc == nil {
		loc = time.UTC
	}
	fields := strings.Fields(expr)
	if len(fields) == 0 || fields[0] == "TZ=Local" || fields[0] == "CRON_TZ=Local" || len(expr) > maxCronExpressionBytes {
		return false
	}
	sched, err := maintenanceCronParser.Parse(expr)
	return err == nil && !sched.Next(now.In(loc)).IsZero()
}
