package repository_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

// deleteUnused deletes the configurations that nobody has used for a week.
func deleteUnused(t *testing.T, f probeRegistryFixture) int {
	t.Helper()
	deleted, err := repository.NewProbeConfigStore(f.db).DeleteUnused(t.Context(), time.Now().UTC().AddDate(0, 0, -7))
	if err != nil {
		t.Fatal(err)
	}
	return deleted
}

func (f probeRegistryFixture) mustExec(t *testing.T, query string, args ...any) {
	t.Helper()
	if _, err := f.db.ExecContext(t.Context(), query, args...); err != nil {
		t.Fatal(err)
	}
}

// expectRevisions compares the revisions in every table that has some.
func (f probeRegistryFixture) expectRevisions(t *testing.T, probeID string, want ...int64) {
	t.Helper()
	for table, column := range map[string]string{
		"probe_config_snapshots": "revision", "probe_config_applied_receipts": "revision",
		"probe_local_regional_applications": "config_revision", "probe_remote_regional_applications": "config_revision",
		"probe_local_delivery_preparations": "config_revision", "probe_delivery_preparation_requests": "config_revision",
	} {
		var left []int64
		if err := f.db.NewSelect().Table(table).ColumnExpr("DISTINCT "+column).Where("probe_id = ?", probeID).OrderExpr(column+" ASC").Scan(t.Context(), &left); err != nil {
			t.Fatal(err)
		}
		whole := table == "probe_config_snapshots" || table == "probe_config_applied_receipts"
		if whole && !slices.Equal(left, want) || slices.ContainsFunc(left, func(revision int64) bool { return !slices.Contains(want, revision) }) {
			t.Errorf("%s has revisions %v, want %v", table, left, want)
		}
	}
}

// Every settings change stores a full copy of the settings. Those that nobody needs
// anymore must not pile up.
func TestUnusedConfigurationsAreDeleted(t *testing.T) {
	const day = 24 * time.Hour
	for _, engine := range []string{"sqlite", "mariadb"} {
		for _, tc := range []struct {
			name  string
			setup func(t *testing.T, p reviewPipeline)
			want  []int64
		}{
			// Revision 4 was in use until 5 was applied, less than a week ago.
			{"replaced long ago", nil, []int64{4, 5, 6}},
			{"all are recent", func(t *testing.T, p reviewPipeline) {
				p.exec(t, "UPDATE probe_config_applied_receipts SET created_at = ?", time.Now().UTC().Add(-day))
			}, []int64{1, 2, 3, 4, 5, 6}},
			{"nothing changed lately", func(t *testing.T, p reviewPipeline) {
				p.exec(t, "UPDATE probe_config_applied_receipts SET created_at = ?", time.Now().UTC().Add(-30*day))
			}, []int64{6}},
			{"an alert waits since revision 2", func(t *testing.T, p reviewPipeline) {
				p.record(t, domain.StatusDown)
				p.exec(t, "UPDATE probe_delivery_intents SET config_revision = 2, notification_version = 2")
				p.exec(t, "UPDATE probe_incidents SET config_revision = 6")
			}, []int64{2, 3, 4, 5, 6}},
			{"an alert waits, but its assignment has ended", func(t *testing.T, p reviewPipeline) {
				p.record(t, domain.StatusDown)
				p.exec(t, "UPDATE probe_delivery_intents SET config_revision = 2, notification_version = 2, assignment_generation = 7")
				p.exec(t, "UPDATE probe_incidents SET config_revision = 6")
			}, []int64{4, 5, 6}},
			{"an outage began under revision 2", func(t *testing.T, p reviewPipeline) {
				p.record(t, domain.StatusDown)
				p.send(t)
				p.exec(t, "UPDATE probe_incidents SET config_revision = 2")
			}, []int64{2, 4, 5, 6}},
			{"an outage under revision 2 is over", func(t *testing.T, p reviewPipeline) {
				p.record(t, domain.StatusDown)
				p.send(t)
				p.record(t, domain.StatusUp)
				p.send(t)
				p.exec(t, "UPDATE probe_incidents SET config_revision = 2")
			}, []int64{4, 5, 6}},
			{"with prepared alerts", func(t *testing.T, p reviewPipeline) {
				const hub, stream, hash = "11111111-2222-4333-8444-555555555555", domain.LocalStreamID, "1111111111111111111111111111111111111111111111111111111111111111"
				now := time.Now().UTC().Add(-20 * day)
				for revision := range 6 {
					p.exec(t, "INSERT INTO probe_local_delivery_preparations (probe_id, config_revision, monitor_id, assignment_revision, generation, hub_id, stream_id, sha256, alert_delivery, prepared_at) VALUES ('local', ?, ?, 1, 1, ?, ?, ?, 'both', ?)",
						revision+1, p.monitor.ID, hub, stream, hash, now)
				}
				p.exec(t, "INSERT INTO probe_delivery_preparation_rounds (monitor_id, request_round, round_id, assignment_revision, hub_id, alert_delivery, created_at, expires_at) VALUES (?, 1, ?, 1, ?, 'both', ?, ?)", p.monitor.ID, incidentLocalID, hub, now, now.Add(day))
				p.exec(t, "INSERT INTO probe_delivery_preparation_members (monitor_id, request_round, probe_id, generation) VALUES (?, 1, 'local', 1)", p.monitor.ID)
				p.exec(t, "INSERT INTO probe_delivery_preparation_requests (request_id, monitor_id, request_round, probe_id, generation, config_revision, stream_id, sha256, prepared_at) VALUES (?, ?, 1, 'local', 1, 1, ?, ?, ?)", incidentLocalID, p.monitor.ID, stream, hash, now)
			}, []int64{4, 5, 6}},
		} {
			t.Run(engine+"/"+tc.name, func(t *testing.T) {
				p := newReviewPipeline(t, engine, true)
				for want := int64(2); want <= 6; want++ {
					localMonitor(t, p.f)
					if revision := p.apply(t); revision != want {
						t.Fatalf("applied revision %d, want %d", revision, want)
					}
				}
				p.exec(t, "UPDATE probe_config_applied_receipts SET created_at = ? WHERE revision <= 4", time.Now().UTC().Add(-20*day))
				if tc.setup != nil {
					tc.setup(t, p)
				}
				for _, want := range []int{6 - len(tc.want), 0} {
					if deleted := deleteUnused(t, p.f); deleted != want {
						t.Errorf("deleted %d configurations, want %d", deleted, want)
					}
					p.f.expectRevisions(t, domain.LocalProbeID, tc.want...)
				}
				// The hub goes on with the rest.
				localMonitor(t, p.f)
				if revision := p.apply(t); revision != 7 {
					t.Fatalf("applied revision %d after the cleanup, want 7", revision)
				}
			})
		}
	}
}

// More than fits into one batch.
func TestManyUnusedConfigurationsAreDeleted(t *testing.T) {
	for _, engine := range []string{"sqlite", "mariadb"} {
		t.Run(engine, func(t *testing.T) {
			p := newReviewPipeline(t, engine, true)
			for range 24 {
				localMonitor(t, p.f)
				p.apply(t)
			}
			p.exec(t, "UPDATE probe_config_applied_receipts SET created_at = ?", time.Now().UTC().AddDate(0, 0, -20))
			if deleted := deleteUnused(t, p.f); deleted != 24 {
				t.Fatalf("deleted %d configurations, want 24", deleted)
			}
			p.f.expectRevisions(t, domain.LocalProbeID, 25)
		})
	}
}

// An alert is only sent if its channel never changed since it was queued. All
// configurations since then show that.
func TestWaitingAlertAfterTheConfigCleanup(t *testing.T) {
	for _, engine := range []string{"sqlite", "mariadb"} {
		t.Run(engine, func(t *testing.T) {
			p := newReviewPipeline(t, engine, true)
			p.useProductionAuthority(t)
			localMonitor(t, p.f)
			p.apply(t)
			p.record(t, domain.StatusDown)
			for range 3 {
				localMonitor(t, p.f)
				p.apply(t)
			}
			p.exec(t, "UPDATE probe_config_applied_receipts SET created_at = ?", time.Now().UTC().AddDate(0, 0, -20))
			if deleted := deleteUnused(t, p.f); deleted != 1 {
				t.Fatalf("deleted %d configurations, want only the one before the alert", deleted)
			}
			p.send(t)
			if len(p.sender.alerts) != 1 {
				t.Fatalf("sent %d alerts, want 1", len(p.sender.alerts))
			}
		})
	}
}

// A probe can be lost for a long time. Its results still need the configuration that it
// had when it was lost, and the hub refuses them for good without it.
func TestConfigurationsOfARemoteProbe(t *testing.T) {
	for _, engine := range []string{"sqlite", "mariadb"} {
		for _, tc := range []struct {
			name  string
			setup func(t *testing.T, r remoteRegionalFixture)
			want  []int64
		}{
			{"reports", func(t *testing.T, r remoteRegionalFixture) { r.reported(t, 0) }, []int64{3, 4}},
			{"lost for 5 days", func(t *testing.T, r remoteRegionalFixture) { r.reported(t, 5) }, []int64{3, 4}},
			{"lost for 30 days", func(t *testing.T, r remoteRegionalFixture) { r.reported(t, 30) }, []int64{1, 2, 3, 4}},
			{"never reported", func(*testing.T, remoteRegionalFixture) {}, []int64{1, 2, 3, 4}},
			{"watched under revision 1", func(t *testing.T, r remoteRegionalFixture) {
				r.reported(t, 0)
				r.f.mustExec(t, "INSERT INTO probe_watchdog_state (probe_id, version, config_revision, armed, loss_elapsed_ns, pending_loss, status, incident_seq, updated_at) VALUES (?, 1, 1, 0, 0, 0, 'unarmed', 0, ?)", r.session.ProbeID, time.Now().UTC())
			}, []int64{1, 3, 4}},
		} {
			t.Run(engine+"/"+tc.name, func(t *testing.T) {
				r := newRemoteRegionalFixture(t, engine, true)
				r.record(t)
				for want := int64(2); want <= 4; want++ {
					r.f.mustExec(t, "UPDATE monitors SET name = ? WHERE id = ?", "changed "+time.Now().String(), r.monitor)
					var err error
					if r.metadata, err = r.syncer.RefreshRemote(t.Context(), syncTarget(), time.Now().UTC()); err != nil || r.metadata.Revision != want {
						t.Fatalf("published revision %d, want %d: %v", r.metadata.Revision, want, err)
					}
					if want < 4 { // The probe has not confirmed the newest one yet.
						r.acknowledge(t)
					}
				}
				r.f.mustExec(t, "UPDATE probe_config_applied_receipts SET created_at = ?", time.Now().UTC().AddDate(0, 0, -20))
				tc.setup(t, r)
				if deleted := deleteUnused(t, r.f); deleted != 4-len(tc.want) {
					t.Errorf("deleted %d configurations, want %d", deleted, 4-len(tc.want))
				}
				var left []int64
				if err := r.f.db.NewSelect().Table("probe_config_snapshots").Column("revision").Where("probe_id = ?", r.session.ProbeID).OrderExpr("revision ASC").Scan(t.Context(), &left); err != nil || !slices.Equal(left, tc.want) {
					t.Fatalf("revisions %v, want %v: %v", left, tc.want, err)
				}
			})
		}
	}
}

// reported stores a result of the probe that is some days old.
func (r remoteRegionalFixture) reported(t *testing.T, daysAgo int) {
	t.Helper()
	r.ingest(t, r.batch(r.observation(1)))
	r.f.mustExec(t, "UPDATE probe_observations SET observed_at = ?", time.Now().UTC().AddDate(0, 0, -daysAgo))
}

// Applying settings and results lock the same rows in another order.
func TestConfigCleanupAfterADeadlock(t *testing.T) {
	p := newReviewPipeline(t, "mariadb", true)
	localMonitor(t, p.f)
	p.apply(t)
	p.exec(t, "UPDATE probe_config_applied_receipts SET created_at = ?", time.Now().UTC().AddDate(0, 0, -20))
	peer, deleted := reopenConfigDB(t, p.f), 0
	err := loseDeadlock(t, p.f.db, peer,
		"SELECT revision FROM probe_config_snapshots WHERE probe_id = 'local' AND revision = 1 FOR UPDATE",
		"SELECT revision FROM probe_config_applied_receipts WHERE probe_id = 'local' AND revision = 1 FOR UPDATE",
		func(ctx context.Context) (err error) {
			deleted, err = repository.NewProbeConfigStore(peer).DeleteUnused(ctx, time.Now().UTC().AddDate(0, 0, -7))
			return err
		})
	if err != nil || deleted != 1 {
		t.Fatalf("deleted %d configurations, want 1: %v", deleted, err)
	}
	p.f.expectRevisions(t, domain.LocalProbeID, 2)
}
