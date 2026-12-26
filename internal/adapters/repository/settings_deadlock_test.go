package repository_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/uptrace/bun"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository/mariadb"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

// loseDeadlock runs write on peer so that it ends in a deadlock with a transaction on db.
// That one executes first before write starts, and then while write waits for it. It has
// changed more rows, so InnoDB ends write.
func loseDeadlock(t *testing.T, db, peer *bun.DB, first, then string, write func(context.Context) error) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	peer.SetMaxOpenConns(1)
	connection := connectionID(ctx, t, peer)
	deadlocks := func() (n int) {
		var name string
		if err := db.QueryRowContext(ctx, "SHOW GLOBAL STATUS LIKE 'Innodb_deadlocks'").Scan(&name, &n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	before := deadlocks()
	other, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = other.Rollback() }()
	for i := range 50 {
		if _, err := other.ExecContext(ctx, "INSERT INTO settings (setting_key, value) VALUES (?, '1')", fmt.Sprintf("more rows %d", i)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := other.ExecContext(ctx, first); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- write(ctx) }()
	if finished, err := waitForInnoDBLockWait(ctx, t, db, connection, done); finished {
		t.Fatalf("the write did not wait for the other transaction: %v", err)
	}
	if _, err := other.ExecContext(ctx, then); err != nil {
		t.Fatalf("InnoDB ended the other transaction: %v", err)
	}
	if err := other.Commit(); err != nil {
		t.Fatal(err)
	}
	err = <-done
	if deadlocks() == before {
		t.Fatal("there was no deadlock")
	}
	return err
}

// Applying settings and sending an alert read all settings in one transaction. It locks
// rows in another order than many writes, and InnoDB ends the smaller transaction, which is
// the write. The person who saves must not notice.
func TestSettingsAreSavedAfterADeadlock(t *testing.T) {
	const (
		lock  = " FOR UPDATE"
		share = " LOCK IN SHARE MODE"
	)
	type ids struct{ monitor, channel, policy, tag, folder, window int64 }
	for _, tc := range []struct {
		name, first, then string
		write             func(context.Context, *mariadb.Repository, ids) error
		query             string // Counts what there is after the write.
		count             int
		before            string
	}{
		{
			"channel deleted", "SELECT * FROM monitor_notification" + share, "SELECT * FROM notifications" + share,
			func(ctx context.Context, r *mariadb.Repository, id ids) error {
				return r.NotificationRepo.Delete(ctx, id.channel)
			},
			"notifications", 0, "",
		},
		{
			"channel linked", "SELECT notification_id FROM monitor_notification" + share, "SELECT * FROM monitors" + lock,
			func(ctx context.Context, r *mariadb.Repository, id ids) error {
				return r.MonitorNotificationRepo.Attach(ctx, id.monitor, id.channel, true)
			},
			"monitor_notification", 1, "DELETE FROM monitor_notification",
		},
		{
			"channel linked to a folder", "SELECT notification_id FROM group_notifications" + share, "SELECT * FROM monitor_groups" + lock,
			func(ctx context.Context, r *mariadb.Repository, id ids) error {
				return r.GroupNotificationRepo.Attach(ctx, id.folder, id.channel)
			},
			"group_notifications", 1, "",
		},
		{
			"policy added", "SELECT * FROM escalation_steps" + share, "SELECT * FROM users" + lock,
			func(ctx context.Context, r *mariadb.Repository, id ids) error {
				policy, err := r.EscalationPolicyRepo.GetByID(ctx, id.policy)
				if err != nil {
					return err
				}
				policy.ID, policy.Name = 0, "nights"
				return r.EscalationPolicyRepo.Create(ctx, policy)
			},
			"escalation_policies p JOIN escalation_steps s ON s.policy_id = p.id", 2, "",
		},
		{
			"policy saved", "SELECT * FROM escalation_steps" + share, "SELECT * FROM escalation_policies" + share,
			func(ctx context.Context, r *mariadb.Repository, id ids) error {
				policy, err := r.EscalationPolicyRepo.GetByID(ctx, id.policy)
				if err != nil {
					return err
				}
				policy.Steps = append(policy.Steps, domain.EscalationStep{StepOrder: 2, NotificationIDs: []int64{id.channel}})
				return r.EscalationPolicyRepo.Update(ctx, policy)
			},
			"escalation_steps", 2, "",
		},
		{
			"policy deleted", "SELECT * FROM escalation_policy_monitors" + share, "SELECT * FROM escalation_policies" + share,
			func(ctx context.Context, r *mariadb.Repository, id ids) error {
				return r.EscalationPolicyRepo.Delete(ctx, id.policy)
			},
			"escalation_policies", 0, "",
		},
		{
			"policy linked", "SELECT policy_id FROM escalation_policy_monitors" + share, "SELECT * FROM monitors" + lock,
			func(ctx context.Context, r *mariadb.Repository, id ids) error {
				return r.EscalationAssignmentRepo.AssignMonitor(ctx, id.monitor, id.policy)
			},
			"escalation_policy_monitors", 1, "DELETE FROM escalation_policy_monitors",
		},
		{
			"policy linked to a folder", "SELECT policy_id FROM escalation_policy_groups" + share, "SELECT * FROM monitor_groups" + lock,
			func(ctx context.Context, r *mariadb.Repository, id ids) error {
				return r.EscalationAssignmentRepo.AssignGroup(ctx, id.folder, id.policy)
			},
			"escalation_policy_groups", 1, "",
		},
		{
			"tag deleted", "SELECT * FROM monitor_tags" + share, "SELECT * FROM tags" + share,
			func(ctx context.Context, r *mariadb.Repository, id ids) error { return r.TagRepo.Delete(ctx, id.tag) },
			"tags", 0, "",
		},
		{
			"tag linked", "SELECT tag_id FROM monitor_tags" + share, "SELECT * FROM monitors" + lock,
			func(ctx context.Context, r *mariadb.Repository, id ids) error {
				return r.MonitorTagRepo.Assign(ctx, id.monitor, id.tag, "web")
			},
			"monitor_tags", 1, "DELETE FROM monitor_tags",
		},
		{
			"maintenance linked", "SELECT monitor_id FROM maintenance_window_monitors" + share, "SELECT * FROM maintenance_windows" + lock,
			func(ctx context.Context, r *mariadb.Repository, id ids) error {
				return r.MaintenanceWindowMonitorRepo.Assign(ctx, id.window, id.monitor)
			},
			"maintenance_window_monitors", 1, "",
		},
		{
			"folder deleted", "SELECT * FROM monitor_groups" + share, "SELECT * FROM monitors" + lock,
			func(ctx context.Context, r *mariadb.Repository, id ids) error {
				return r.MonitorGroupRepo.Delete(ctx, id.folder)
			},
			"monitor_groups", 0, "",
		},
		{
			"monitor added", "SELECT * FROM users" + lock, "UPDATE probes SET revision = revision",
			func(ctx context.Context, r *mariadb.Repository, id ids) error {
				monitor, err := r.MonitorRepo.GetByID(ctx, id.monitor)
				if err != nil {
					return err
				}
				monitor.ID = 0
				return r.MonitorRepo.Create(ctx, monitor)
			},
			"monitors m JOIN monitor_probe_assignments a ON a.monitor_id = m.id", 2, "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newReviewPipeline(t, "mariadb", true)
			p.assignPolicy(t)
			r := mariadb.NewRepository(p.f.db)
			tag := &domain.Tag{Name: "team", Color: "#123456"}
			folder := &domain.MonitorGroup{UserID: p.monitor.UserID, Name: "folder"}
			window := &domain.MaintenanceWindow{UserID: p.monitor.UserID, Title: "update", Strategy: "single", StartDate: time.Now().UTC(), EndDate: time.Now().UTC().Add(time.Hour)}
			if err := r.TagRepo.Create(t.Context(), tag); err != nil {
				t.Fatal(err)
			}
			if err := r.MonitorTagRepo.Assign(t.Context(), p.monitor.ID, tag.ID, "db"); err != nil {
				t.Fatal(err)
			}
			if err := r.MonitorGroupRepo.Create(t.Context(), folder); err != nil {
				t.Fatal(err)
			}
			if err := r.MaintenanceRepo.Create(t.Context(), window); err != nil {
				t.Fatal(err)
			}
			p.exec(t, "UPDATE monitors SET group_id = ? WHERE id = ?", folder.ID, p.monitor.ID)
			if tc.before != "" {
				p.exec(t, tc.before)
			}
			id := ids{monitor: p.monitor.ID, channel: p.channel(t), tag: tag.ID, folder: folder.ID, window: window.ID}
			if err := p.f.db.NewRaw("SELECT id FROM escalation_policies").Scan(t.Context(), &id.policy); err != nil {
				t.Fatal(err)
			}
			peer := reopenConfigDB(t, p.f)
			if err := loseDeadlock(t, p.f.db, peer, tc.first, tc.then, func(ctx context.Context) error {
				return tc.write(ctx, mariadb.NewRepository(peer), id)
			}); err != nil {
				t.Fatalf("the deadlock reached the person who saved: %v", err)
			}
			var count int
			if err := p.f.db.NewRaw("SELECT COUNT(*) FROM "+tc.query).Scan(t.Context(), &count); err != nil || count != tc.count {
				t.Fatalf("found %d after the write (%v), want %d", count, err, tc.count)
			}
		})
	}
}

// A worker renews its lease of a monitor right after the transaction of a save took its
// snapshot. MariaDB ends the save with Error 1020.
func TestMonitorIsSavedWhileItsLeaseIsRenewed(t *testing.T) {
	p := newReviewPipeline(t, "mariadb", true)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	peer, observer := reopenConfigDB(t, p.f), reopenConfigDB(t, p.f)
	peer.SetMaxOpenConns(1)
	connection := connectionID(ctx, t, peer)
	changed := *p.monitor
	changed.Description = "saved"
	worker, err := p.f.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = worker.Rollback() }()
	if _, err := worker.ExecContext(ctx, "UPDATE monitors SET leased_at = NOW() WHERE id = ?", changed.ID); err != nil {
		t.Fatal(err)
	}
	saved := make(chan error, 1)
	go func() { saved <- mariadb.NewMonitorRepo(peer).Update(ctx, &changed) }()
	if finished, err := waitForInnoDBLockWait(ctx, t, observer, connection, saved); finished {
		t.Fatalf("the save did not wait for the worker: %v", err)
	}
	if err := worker.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-saved; err != nil {
		t.Fatalf("the lease reached the person who saved: %v", err)
	}
	var count int
	if err := p.f.db.NewRaw("SELECT COUNT(*) FROM monitors WHERE description = 'saved' AND leased_at IS NOT NULL").Scan(ctx, &count); err != nil || count != 1 {
		t.Fatalf("found %d monitors after the save: %v", count, err)
	}
}

// MariaDB refuses to change a row that is newer than the snapshot of the transaction. The
// deletion locks everything before that, so it does not have to start again.
func TestFolderIsDeletedWhileSomebodySaves(t *testing.T) {
	for _, tc := range []struct {
		name, save string
		row        func(p reviewPipeline, folder int64) int64
		after      func(query string) bool // When somebody else saves.
	}{
		{
			"its monitor", "UPDATE monitors SET description = 'saved meanwhile' WHERE id = ?",
			func(p reviewPipeline, _ int64) int64 { return p.monitor.ID },
			func(query string) bool { return !strings.HasPrefix(query, "BEGIN") },
		},
		{
			"the folder", "UPDATE monitor_groups SET name = 'renamed' WHERE id = ?",
			func(_ reviewPipeline, folder int64) int64 { return folder },
			func(query string) bool { return strings.Contains(query, "FROM `monitor_groups`") },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newReviewPipeline(t, "mariadb", true)
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			parent, folder := p.folders(t)
			peer, observer := reopenConfigDB(t, p.f), reopenConfigDB(t, p.f)
			var attempts atomic.Int32
			deleting := pauseAfter(t, peer, func(query string) bool {
				if strings.HasPrefix(query, "BEGIN") {
					attempts.Add(1)
				}
				return tc.after(query)
			})
			p.f.db.SetMaxOpenConns(1)
			connection := connectionID(ctx, t, p.f.db)

			deleted, saved := make(chan error, 1), make(chan error, 1)
			go func() { deleted <- mariadb.NewMonitorGroupRepo(peer).Delete(ctx, folder) }()
			<-deleting.reached
			go func() {
				_, err := p.f.db.ExecContext(ctx, tc.save, tc.row(p, folder))
				saved <- err
			}()
			if finished, err := waitForInnoDBLockWait(ctx, t, observer, connection, saved); finished {
				saved <- err
			}
			deleting.resume()
			if err := errors.Join(<-deleted, <-saved); err != nil {
				t.Fatal(err)
			}
			if n := attempts.Load(); n != 1 {
				t.Fatalf("the folder was deleted after %d attempts", n)
			}
			monitor, err := p.repos.MonitorRepo.GetByID(ctx, p.monitor.ID)
			if err != nil || monitor.GroupID == nil || *monitor.GroupID != parent {
				t.Fatalf("monitor after the folder was deleted: %+v, error %v", monitor, err)
			}
			if _, err := p.repos.MonitorGroupRepo.GetByID(ctx, folder); !errors.Is(err, ports.ErrNotFound) {
				t.Fatalf("the folder is still there: %v", err)
			}
		})
	}
}

// folders files the monitor under a folder that is in another one.
func (p reviewPipeline) folders(t *testing.T) (parent, folder int64) {
	t.Helper()
	outer := &domain.MonitorGroup{UserID: p.monitor.UserID, Name: "outer"}
	if err := p.repos.MonitorGroupRepo.Create(t.Context(), outer); err != nil {
		t.Fatal(err)
	}
	inner := &domain.MonitorGroup{UserID: p.monitor.UserID, Name: "inner", ParentID: &outer.ID}
	if err := p.repos.MonitorGroupRepo.Create(t.Context(), inner); err != nil {
		t.Fatal(err)
	}
	p.exec(t, "UPDATE monitors SET group_id = ? WHERE id = ?", inner.ID, p.monitor.ID)
	return outer.ID, inner.ID
}

// pausedQuery holds the transaction that runs the first matching query until resume.
type pausedQuery struct {
	replayAssignmentLockHook
	reached chan struct{}
	resume  func()
}

func pauseAfter(t *testing.T, db *bun.DB, match func(query string) bool) *pausedQuery {
	t.Helper()
	resume := make(chan struct{})
	p := &pausedQuery{reached: make(chan struct{}), resume: sync.OnceFunc(func() { close(resume) })}
	t.Cleanup(p.resume)
	pause := sync.OnceFunc(func() { close(p.reached); <-resume })
	p.after = func(_ context.Context, e *bun.QueryEvent) {
		if e.Err == nil && match(e.Query) {
			pause()
		}
	}
	attachInPlaceQueryHook(db, p)
	return p
}

// A check result and a settings write use the same rows. Both lock the registration of the
// hub's own probe first. In another order, InnoDB ends one of them.
func TestResultsAndSettingsLockInTheSameOrder(t *testing.T) {
	registrationLocked := func(query string) bool {
		return strings.Contains(query, "(id = 'local')") && (strings.HasPrefix(query, "UPDATE `probes`") || strings.Contains(query, "FROM `probes`") && strings.HasSuffix(query, "FOR UPDATE"))
	}
	for _, tc := range []struct {
		name string
		// write runs on its own connection. The rest of the setup uses the pipeline.
		write func(t *testing.T, p reviewPipeline, db *bun.DB) func(context.Context) error
	}{
		{"settings applied", func(t *testing.T, p reviewPipeline, db *bun.DB) func(context.Context) error {
			localMonitor(t, p.f)
			builder, _ := sourceConfigBuilder(t, p.f, p.f.db)
			now := time.Now().UTC()
			next, err := builder.Prepare(t.Context(), "11111111-2222-4333-8444-555555555555", 1, now, now)
			if err != nil {
				t.Fatal(err)
			}
			return func(ctx context.Context) error {
				_, err := activationRepo(p.f, db).ActivateLocal(ctx, ports.LocalActivationParams{Target: next.ProbeConfigTarget, Revision: next.Revision, SHA256: next.SHA256, ExpectedActiveRevision: 1, AppliedAt: now, AssignmentCount: -1})
				return err
			}
		}},
		{"monitor saved", func(_ *testing.T, p reviewPipeline, db *bun.DB) func(context.Context) error {
			return func(ctx context.Context) error {
				monitor := *p.monitor
				monitor.Description = "saved"
				return mariadb.NewMonitorRepo(db).Update(ctx, &monitor)
			}
		}},
		{"probe assigned", func(t *testing.T, p reviewPipeline, db *bun.DB) func(context.Context) error {
			p.f.remote(t, probeRegistryID1, "asia-bangkok")
			return func(ctx context.Context) error {
				_, err := repository.NewProbeAssignmentStore(db).Replace(ctx, p.monitor.ID, 1, []string{domain.LocalProbeID, probeRegistryID1}, domain.HealthPolicyAnyDown)
				return err
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newReviewPipeline(t, "mariadb", true)
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			peer, observer := reopenConfigDB(t, p.f), reopenConfigDB(t, p.f)
			write := tc.write(t, p, peer)
			writing := pauseAfter(t, peer, registrationLocked)
			storing := &replayAssignmentLockHook{}
			attachInPlaceQueryHook(p.f.db, storing)
			p.f.db.SetMaxOpenConns(1)
			connection := connectionID(ctx, t, p.f.db)

			written, stored := make(chan error, 1), make(chan error, 1)
			go func() { written <- write(ctx) }()
			select {
			case <-writing.reached:
			case err := <-written:
				t.Fatalf("the write did not lock the registration: %v", err)
			}
			go func() { stored <- p.storeDown(ctx) }()
			if finished, err := waitForInnoDBLockWait(ctx, t, observer, connection, stored); finished {
				t.Fatalf("the result did not wait for the write: %v", err)
			}
			writing.resume()
			if err := <-written; err != nil {
				t.Fatalf("the write failed: %v", err)
			}
			p.apply(t) // A result waits for a new assignment.
			if err := <-stored; err != nil {
				t.Fatalf("the result was not stored: %v", err)
			}
			if n := writing.deadlocks.Load() + storing.deadlocks.Load(); n != 0 {
				t.Fatalf("%d deadlocks", n)
			}
		})
	}
}

func (p reviewPipeline) storeDown(ctx context.Context) error {
	return p.heartbeats.Record(ctx, p.monitor, ports.CheckResult{Status: domain.StatusDown, AssignmentGeneration: 1, ConfigRevision: 1})
}

// The hub reads a monitor, its folder and then the folder around it. Deleting one of the
// folders takes them in the same order.
func TestFolderIsDeletedWhileSettingsAreRead(t *testing.T) {
	for _, inner := range []bool{true, false} {
		t.Run(map[bool]string{true: "folder of the monitor", false: "folder around it"}[inner], func(t *testing.T) {
			p := newReviewPipeline(t, "mariadb", true)
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			outside, inside := p.folders(t)
			table, folder := "FROM `monitor_groups`", outside
			if inner {
				table, folder = "FROM `monitors` AS `monitor_model`", inside
			}
			p.apply(t)
			hub, peer, observer := reopenConfigDB(t, p.f), reopenConfigDB(t, p.f), reopenConfigDB(t, p.f)
			reading := pauseAfter(t, hub, func(query string) bool { return strings.Contains(query, table) })
			deleting := &replayAssignmentLockHook{}
			attachInPlaceQueryHook(peer, deleting)
			peer.SetMaxOpenConns(1)
			connection := connectionID(ctx, t, peer)

			read, deleted := make(chan error, 1), make(chan error, 1)
			go func() {
				_, err := activationRepo(p.f, hub).(ports.LocalAppliedConfigReader).ReadAppliedLocal(ctx)
				read <- err
			}()
			select {
			case <-reading.reached:
			case err := <-read:
				t.Fatalf("the hub did not get to the settings: %v", err)
			}
			go func() { deleted <- mariadb.NewMonitorGroupRepo(peer).Delete(ctx, folder) }()
			if finished, err := waitForInnoDBLockWait(ctx, t, observer, connection, deleted); finished {
				t.Fatalf("the delete did not wait for the hub: %v", err)
			}
			reading.resume()
			if err := errors.Join(<-read, <-deleted); err != nil {
				t.Fatal(err)
			}
			if n := reading.deadlocks.Load() + deleting.deadlocks.Load(); n != 0 {
				t.Fatalf("%d deadlocks", n)
			}
		})
	}
}

// While the hub reads all settings, somebody adds a monitor and waits for the hub. A result
// that arrives then waits behind both of them, so it must not hold rows that the hub needs.
func TestMonitorIsAddedWhileAResultIsStored(t *testing.T) {
	p := newReviewPipeline(t, "mariadb", true)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	hub, peer, observer := reopenConfigDB(t, p.f), reopenConfigDB(t, p.f), reopenConfigDB(t, p.f)
	reading := pauseAfter(t, hub, func(query string) bool { return strings.Contains(query, "FROM `probes`") })
	adding, storing := &replayAssignmentLockHook{}, &replayAssignmentLockHook{}
	attachInPlaceQueryHook(peer, adding)
	attachInPlaceQueryHook(p.f.db, storing)
	peer.SetMaxOpenConns(1)
	p.f.db.SetMaxOpenConns(1)
	addingConnection, storingConnection := connectionID(ctx, t, peer), connectionID(ctx, t, p.f.db)

	read, added, stored := make(chan error, 1), make(chan error, 1), make(chan error, 1)
	go func() {
		_, err := activationRepo(p.f, hub).(ports.LocalAppliedConfigReader).ReadAppliedLocal(ctx)
		read <- err
	}()
	select {
	case <-reading.reached:
	case err := <-read:
		t.Fatalf("the hub did not lock the registration: %v", err)
	}
	monitor := *p.monitor
	monitor.ID = 0
	go func() { added <- mariadb.NewMonitorRepo(peer).Create(ctx, &monitor) }()
	if finished, err := waitForInnoDBLockWait(ctx, t, observer, addingConnection, added); finished {
		t.Fatalf("the new monitor did not wait for the hub: %v", err)
	}
	go func() { stored <- p.storeDown(ctx) }()
	if finished, err := waitForInnoDBLockWait(ctx, t, observer, storingConnection, stored); finished {
		t.Fatalf("the result did not wait: %v", err)
	}
	reading.resume()
	for name, done := range map[string]chan error{"read": read, "added": added, "stored": stored} {
		if err := <-done; err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	if n := reading.deadlocks.Load() + adding.deadlocks.Load() + storing.deadlocks.Load(); n != 0 {
		t.Fatalf("%d deadlocks", n)
	}
}
