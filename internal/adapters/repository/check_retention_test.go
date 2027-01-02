package repository_test

import (
	"reflect"
	"testing"
	"time"

	"github.com/uptrace/bun"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

// oldCheck is one row of the observations.
type oldCheck struct {
	bun.BaseModel        `bun:"table:probe_observations"`
	MonitorID            int64
	ProbeID              string
	AssignmentGeneration int64
	StreamID             string
	Seq                  int64
	ConfigRevision       int64
	Status               domain.Status
	RawStatus            domain.Status
	DownCount            int
	Message              string
	ObservedAt           time.Time
	ReceivedAt           time.Time
}

func countOldChecks(t *testing.T, r replayFixture, table, column string, before time.Time) int {
	t.Helper()
	n, err := r.f.db.NewSelect().Table(table).Where("? < ?", bun.Ident(column), before).Count(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return int(n)
}

// Every check adds a row to the observations and every minute one to the statistics. Both
// have to go at some time, without a change to the history that is left.
func TestOldChecksAreDeleted(t *testing.T) {
	for _, engine := range []string{"sqlite", "mariadb"} {
		t.Run(engine, func(t *testing.T) {
			r := oldHistoryFixture(t, engine)
			store := repository.NewRegionalCommitStore(r.f.db)
			const day = 24 * 60 * 60
			r.ingest(t, r.batch(
				replayObservationAt(r, 1, day/2, domain.StatusUp),
				replayObservationAt(r, 2, day-10, domain.StatusUp),
				replayObservationAt(r, 3, day+30, domain.StatusDown),
				replayObservationAt(r, 4, day+90, domain.StatusUp),
			))
			drainHistory(t, r)
			// More than fits into two batches, from an earlier life of the probe.
			rows := make([]oldCheck, 2101)
			for i := range rows {
				at := r.at.Add(time.Duration(i) * time.Second)
				rows[i] = oldCheck{MonitorID: r.monitor, ProbeID: r.session.ProbeID, AssignmentGeneration: 1, StreamID: "8cb9c6f1-9765-4e69-9911-594943d28219", Seq: int64(i + 1), ConfigRevision: 1, Status: domain.StatusUp, RawStatus: domain.StatusUp, ObservedAt: at, ReceivedAt: at}
			}
			if _, err := r.f.db.NewInsert().Model(&rows).Exec(t.Context()); err != nil {
				t.Fatal(err)
			}

			second := r.at.Add(24 * time.Hour)
			minute := readHistoryAggregate(t, r, "1m", second)
			if minute.UpUS != 30*time.Second.Microseconds() || minute.DownUS != 30*time.Second.Microseconds() {
				t.Fatalf("the day must start with the last status of the day before: %+v", minute)
			}
			hour, firstDay := readHistoryAggregate(t, r, "1h", r.at.Add(12*time.Hour)), readHistoryAggregate(t, r, "1d", r.at)
			health, err := r.f.projections.ListHealthHistory(t.Context(), r.monitor, r.at, second.Add(time.Hour))
			if err != nil {
				t.Fatal(err)
			}

			// One observation of each of the two streams stays.
			minutes := countOldChecks(t, r, "heartbeat_1m", "bucket", second)
			if minutes == 0 {
				t.Fatal("the first day has no statistics per minute")
			}
			for _, want := range []int{1 + 2100 + minutes, 0} {
				if deleted, err := store.DeleteOldChecks(t.Context(), second.Add(5*time.Hour)); err != nil || deleted != want {
					t.Fatalf("deleted %d rows, want %d: %v", deleted, want, err)
				}
			}
			if left := countOldChecks(t, r, "probe_observations", "observed_at", second); left != 2 {
				t.Fatalf("%d old observations are left, want the last one of each stream", left)
			}
			if left := countOldChecks(t, r, "heartbeat_1m", "bucket", second); left != 0 {
				t.Fatalf("%d old statistics per minute are left", left)
			}
			if left := replayCount(t, r.f, "probe_observations"); left != 4 {
				t.Fatalf("%d observations are left, want 4", left)
			}

			// The rest stays as it was, also when it is calculated again.
			if err := store.MarkDirty(t.Context(), domain.DirtyBucketsForObservation(domain.RegionalObservation{MonitorID: r.monitor, ProbeID: r.session.ProbeID, ObservedAt: second})); err != nil {
				t.Fatal(err)
			}
			drainHistory(t, r)
			for what, pair := range map[string][2]repository.AggregateModel{
				"first minute of the day": {minute, readHistoryAggregate(t, r, "1m", second)},
				"old hour":                {hour, readHistoryAggregate(t, r, "1h", r.at.Add(12*time.Hour))},
				"old day":                 {firstDay, readHistoryAggregate(t, r, "1d", r.at)},
			} {
				if !reflect.DeepEqual(pair[0], pair[1]) {
					t.Errorf("%s changed:\n%+v\n%+v", what, pair[0], pair[1])
				}
			}
			after, err := r.f.projections.ListHealthHistory(t.Context(), r.monitor, r.at, second.Add(time.Hour))
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(spans(health), spans(after)) {
				t.Errorf("the health history changed:\n%+v\n%+v", spans(health), spans(after))
			}
		})
	}
}

// The checks stay as long as history has to be calculated from them.
func TestOldChecksWaitForTheHistory(t *testing.T) {
	for _, engine := range []string{"sqlite", "mariadb"} {
		t.Run(engine, func(t *testing.T) {
			r := oldHistoryFixture(t, engine)
			store := repository.NewRegionalCommitStore(r.f.db)
			second := r.at.Add(24 * time.Hour)
			check := func(why string, want bool) {
				t.Helper()
				before := countOldChecks(t, r, "probe_observations", "observed_at", second)
				if _, err := store.DeleteOldChecks(t.Context(), second); err != nil {
					t.Fatal(err)
				}
				if deleted := countOldChecks(t, r, "probe_observations", "observed_at", second) != before; deleted != want {
					t.Fatalf("%s: deleted = %v, want %v", why, deleted, want)
				}
			}
			r.ingest(t, r.batch(replayObservationAt(r, 1, 0, domain.StatusUp), replayObservationAt(r, 2, 60, domain.StatusUp)))
			check("a minute waits", false)
			drainHistory(t, r)
			execHistory(t, r, "INSERT INTO probe_history_ranges (monitor_id, probe_id, cursor_at, observed_through) VALUES (?, ?, ?, ?)", r.monitor, r.session.ProbeID, r.at, r.at.Add(time.Minute))
			check("a range waits", false)
			drainHistory(t, r)
			gap := domain.ProbeTelemetryGap{StreamID: r.session.StreamID, FromSeq: 3, ThroughSeq: 4, Reason: "retention_age", ObservedFrom: r.at.Add(70 * time.Second), ObservedThrough: r.at.Add(80 * time.Second), AffectedMonitorIDs: []int64{r.monitor}}
			r.ingest(t, domain.ProbeReplayBatch{ProbeID: r.session.ProbeID, StreamID: r.session.StreamID, FirstSeq: 3, LastSeq: 4, Gap: &gap})
			check("a gap waits", false)
			drainHistory(t, r)
			check("nothing waits", true)
		})
	}
}

// spans returns the health history without what differs when it is written again.
func spans(history []domain.MonitorHealthInterval) []string {
	out := make([]string, 0, len(history))
	for _, h := range history {
		out = append(out, h.From.UTC().Format(time.RFC3339Nano)+" "+h.To.UTC().Format(time.RFC3339Nano)+" "+h.Status.String())
	}
	return out
}
