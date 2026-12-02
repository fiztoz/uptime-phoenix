package repository_test

import (
	"testing"
	"time"

	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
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
			now := sqliteClockNow(t, db)
			var future int
			// Same shape as the MariaDB helper: wait until every stored row is
			// strictly in the past. A missing row is a zero count, not an error.
			err := db.NewRaw("SELECT COUNT(*) FROM monitor_probe_state WHERE monitor_id=? AND (observed_at >= ? OR received_at >= ?)", monitorID, now, now).Scan(t.Context(), &future)
			if err != nil {
				t.Fatal(err)
			}
			if future == 0 {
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

// CurrentAfterReplay already waits in awaitSourceReceiptClock, so it does not
// catch a revert of this helper. Lifecycle, review, and cutover tests call it
// after heartbeats.Record with no pre-ingest wait; keep the SQLite branch and
// pin it here.
func TestAwaitProbeClockForWaitsUntilSQLiteClockPassesStoredTimes(t *testing.T) {
	p := newReviewPipeline(t, "sqlite", false)
	start := sqliteClockNow(t, p.f.db)
	deadline := time.Now().Add(3 * time.Second)
	for sqliteClockNow(t, p.f.db).Equal(start) {
		if time.Now().After(deadline) {
			t.Fatal("SQLite clock did not tick")
		}
		time.Sleep(50 * time.Microsecond)
	}
	stamp := sqliteClockNow(t, p.f.db)
	res, err := p.f.db.ExecContext(t.Context(), "UPDATE monitor_probe_state SET observed_at=?, received_at=? WHERE monitor_id=?", stamp, stamp, p.monitor.ID)
	if err != nil {
		t.Fatal(err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		t.Fatal(err)
	}
	if n == 0 {
		_, err = p.f.db.ExecContext(t.Context(), `INSERT INTO monitor_probe_state
 (monitor_id, probe_id, assignment_generation, stream_id, seq, config_revision, status, down_count, observed_at, received_at)
 VALUES (?, ?, 1, ?, 1, 1, 1, 0, ?, ?)`, p.monitor.ID, domain.LocalProbeID, domain.LocalStreamID, stamp, stamp)
		if err != nil {
			t.Fatal(err)
		}
	}
	awaitProbeClockFor(t, p.f.db, p.monitor.ID)
	if !sqliteClockNow(t, p.f.db).After(stamp) {
		t.Fatal("awaitProbeClockFor returned before the SQLite clock passed the stored times")
	}
}
