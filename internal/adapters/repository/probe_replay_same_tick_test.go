package repository_test

import (
	"testing"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository"
)

// A sample stamped immediately before ingest lands in the same database clock
// tick as the ingest itself (one millisecond on SQLite). It is genuine
// evidence, not future evidence, so it must become current rather than only
// being archived. There is deliberately no clock wait here: the fixture waits
// in probe_clock_fixture_test.go would hide exactly this case.
func TestProbeReplayMakesSameTickSampleCurrent(t *testing.T) {
	for _, engine := range []string{"sqlite", "mariadb"} {
		t.Run(engine, func(t *testing.T) {
			for _, perEvent := range []bool{false, true} {
				name := "Batched"
				if perEvent {
					name = "PerEvent"
				}
				t.Run(name, func(t *testing.T) {
					r := newReplayFixture(t, engine)
					activateReplayConfig(t, r)
					repository.SetReplayPerEventForTest(r.store, perEvent)
					const samples = 25
					for seq := int64(1); seq <= samples; seq++ {
						event := r.observationAt(seq, r.monitor, 1, time.Now().UTC())
						r.ingest(t, r.batch(event))
						var current int64
						if err := r.f.db.QueryRowContext(t.Context(), "SELECT seq FROM monitor_probe_state WHERE monitor_id=? AND probe_id=?", r.monitor, r.session.ProbeID).Scan(&current); err != nil {
							t.Fatalf("sample %d was archived but never became current: %v", seq, err)
						}
						if current != seq {
							t.Fatalf("current state is at seq %d after ingesting sample %d stamped just before ingest", current, seq)
						}
					}
				})
			}
		})
	}
}
