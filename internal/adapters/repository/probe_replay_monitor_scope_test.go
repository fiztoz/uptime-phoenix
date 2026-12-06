package repository_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/uptrace/bun"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

type firstEventAuthority struct{ check func() }

func (a firstEventAuthority) AuthorizeEvent(ctx context.Context, facts domain.ProbeReplayAuthorityFacts, event domain.ProbeReplayEvent, now time.Time) (string, bool) {
	if event.Seq == 1 {
		a.check()
	}
	return (&services.AccessService{}).AuthorizeEvent(ctx, facts, event, now)
}

func TestObservationReplayMonitorLockScope(t *testing.T) {
	for _, engine := range []string{"sqlite", "mariadb"} {
		t.Run(engine, func(t *testing.T) {
			r := newReplayFixture(t, engine)
			ctx := t.Context()
			local := r.f.monitor(t)
			if _, err := r.f.assignments.InitializeLocal(ctx, local); err != nil {
				t.Fatal(err)
			}
			deleted := r.f.monitor(t)
			if _, err := r.f.db.ExecContext(ctx, "DELETE FROM monitors WHERE id = ?", deleted); err != nil {
				t.Fatal(err)
			}
			legacy := r.f.monitor(t) // Exists without an assignment-set row.
			members, revision := bulkReplayMonitors(t, r, 32)
			events := make([]domain.ProbeReplayEvent, 0, len(members)+2)
			for _, id := range append(members, legacy, deleted) {
				events = append(events, r.observationAt(int64(len(events)+1), id, revision, r.at))
			}
			check := func() {}
			if engine == "mariadb" {
				peer := reopenConfigDB(t, r.f)
				check = func() { checkReplayMonitorFences(t, peer, local, members[0], legacy, deleted) }
			}
			result, err := r.store.IngestReplayBatch(ctx, r.session, r.batch(events...), firstEventAuthority{check: check})
			if err != nil {
				t.Fatal(err)
			}
			if result.AcceptedCount != int64(len(members)) || result.CommittedSeq != int64(len(events)) ||
				len(result.Rejected) != 2 || result.Rejected[0].Code != "config_revision_mismatch" || result.Rejected[1].Code != "monitor_not_found" {
				t.Fatalf("existing, legacy or deleted monitor classified incorrectly: %+v", result)
			}
		})
	}
}

// Probe the live replay transaction from a second connection. Each attempted
// mutation rolls back so a missing fence cannot change the fixture's authority.
func checkReplayMonitorFences(t *testing.T, peer *bun.DB, local, member, legacy, deleted int64) {
	t.Helper()
	for _, probe := range []struct {
		name, query string
		id          int64
		blocked     bool
	}{
		{"unrelated lease", "SELECT worker_id, lease_epoch, leased_at FROM monitors WHERE id = ? FOR UPDATE", local, false},
		{"unrelated assignment", "SELECT revision FROM monitor_probe_assignment_sets WHERE monitor_id = ? FOR UPDATE", local, false},
		{"delete requested monitor", "DELETE FROM monitors WHERE id = ?", member, true},
		{"replace requested assignment", "UPDATE monitor_probe_assignment_sets SET revision = revision + 1 WHERE monitor_id = ?", member, true},
		{"create legacy assignment", "INSERT INTO monitor_probe_assignment_sets (monitor_id, revision, health_policy, created_at, updated_at) VALUES (?, 1, 'any_down', NOW(6), NOW(6))", legacy, true},
		{"restore deleted monitor", "INSERT INTO monitors (id, name, type, config) VALUES (?, 'restored', 'http', '{}')", deleted, true},
	} {
		tx, err := peer.BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		_, err = tx.ExecContext(t.Context(), "SET STATEMENT innodb_lock_wait_timeout = 0 FOR "+probe.query, probe.id)
		if rollbackErr := tx.Rollback(); rollbackErr != nil {
			t.Fatal(rollbackErr)
		}
		var conflict *mysql.MySQLError
		if probe.blocked {
			if !errors.As(err, &conflict) || conflict.Number != 1205 {
				t.Errorf("%s: got %v, want lock conflict", probe.name, err)
			}
		} else if err != nil {
			t.Errorf("%s: %v", probe.name, err)
		}
	}
}
