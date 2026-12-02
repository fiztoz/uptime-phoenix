package repository_test

import (
	"testing"
	"time"

	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect"
)

// awaitProbeClock never rewrites evidence or fabricates a historical receipt.
// The local producer and disposable DB are distinct clocks: wait until the
// authoritative DB can genuinely observe the just-recorded source sample.
func awaitProbeClock(t *testing.T, p reviewPipeline) {
	t.Helper()
	awaitProbeClockFor(t, p.f.db, p.monitor.ID)
}

// awaitSourceReceiptClock retains the genuine captured source timestamp. A
// future replay observation is archived but deliberately not made current.
func awaitSourceReceiptClock(t *testing.T, db *bun.DB, observed time.Time) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	if db.Dialect().Name() != dialect.MySQL {
		for !sqliteClockNow(t, db).After(observed.UTC().Truncate(time.Microsecond)) {
			if time.Now().After(deadline) {
				t.Fatal("DB receipt clock has not reached the genuine source sample")
			}
			time.Sleep(100 * time.Microsecond)
		}
		return
	}
	for {
		var ready bool
		if err := db.NewRaw("SELECT UTC_TIMESTAMP(6) >= ?", observed.UTC().Truncate(time.Microsecond)).Scan(t.Context(), &ready); err != nil {
			t.Fatal(err)
		}
		if ready {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("DB receipt clock has not reached the genuine source sample")
		}
		time.Sleep(time.Millisecond)
	}
}

func awaitProbeClockFor(t *testing.T, db *bun.DB, monitorID int64) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	if db.Dialect().Name() != dialect.MySQL {
		for {
			var state struct{ ObservedAt, ReceivedAt time.Time }
			err := db.NewSelect().Table("monitor_probe_state").Column("observed_at", "received_at").Where("monitor_id=?", monitorID).Limit(1).Scan(t.Context(), &state)
			if err != nil {
				return // no current evidence row: nothing to wait for
			}
			now := sqliteClockNow(t, db)
			if now.After(state.ObservedAt) && now.After(state.ReceivedAt) {
				return
			}
			if time.Now().After(deadline) {
				t.Fatal("DB clock has not reached the actual source observation")
			}
			time.Sleep(100 * time.Microsecond)
		}
	}
	for {
		var future int
		if err := db.NewRaw("SELECT COUNT(*) FROM monitor_probe_state WHERE monitor_id=? AND (observed_at >= UTC_TIMESTAMP(6) OR received_at >= UTC_TIMESTAMP(6))", monitorID).Scan(t.Context(), &future); err != nil {
			t.Fatal(err)
		}
		if future == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("DB clock has not reached the actual source observation")
		}
		time.Sleep(time.Millisecond)
	}
}

// sqliteClockNow reads SQLite's own clock with the same millisecond
// truncation the production code uses (replayDatabaseTime). The Go test clock
// has microsecond/nanosecond precision, so a sample taken in the same
// millisecond as the ingest is still "in the future" for the DB.
func sqliteClockNow(t *testing.T, db *bun.DB) time.Time {
	t.Helper()
	var value string
	if err := db.NewRaw("SELECT strftime('%Y-%m-%d %H:%M:%f', 'now')").Scan(t.Context(), &value); err != nil {
		t.Fatal(err)
	}
	now, err := time.ParseInLocation("2006-01-02 15:04:05.999999", value, time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	return now
}
