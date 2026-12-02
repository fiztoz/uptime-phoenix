package repository

import (
	"testing"
	"time"

	"github.com/uptrace/bun/dialect"
)

// The database clock is read at its own precision (replayDatabaseTime), so a
// sample taken inside the same tick must not count as future evidence.
func TestObservedInReplayFutureComparesAtClockPrecision(t *testing.T) {
	tick := time.Date(2026, 12, 2, 10, 0, 0, 123_000_000, time.UTC)
	for _, tc := range []struct {
		name     string
		engine   dialect.Name
		observed time.Time
		want     bool
	}{
		{"sqlite sample inside the same millisecond", dialect.SQLite, tick.Add(456_789 * time.Nanosecond), false},
		{"sqlite sample on the tick", dialect.SQLite, tick, false},
		{"sqlite sample in the next millisecond", dialect.SQLite, tick.Add(time.Millisecond), true},
		{"sqlite sample before the tick", dialect.SQLite, tick.Add(-time.Nanosecond), false},
		{"mariadb sample inside the same microsecond", dialect.MySQL, tick.Add(456 * time.Nanosecond), false},
		{"mariadb sample in the next microsecond", dialect.MySQL, tick.Add(time.Microsecond), true},
		{"mariadb sample later in the same millisecond", dialect.MySQL, tick.Add(456_789 * time.Nanosecond), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := observedInReplayFuture(tc.engine, tc.observed, tick); got != tc.want {
				t.Fatalf("observedInReplayFuture(%s, %s, %s) = %t, want %t", tc.engine, tc.observed.Format(time.RFC3339Nano), tick.Format(time.RFC3339Nano), got, tc.want)
			}
		})
	}
}
