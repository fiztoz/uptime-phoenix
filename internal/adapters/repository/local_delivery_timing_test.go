package repository_test

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/uptrace/bun"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/auth"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/probe"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

// The database often runs on another machine, and its clock is never exactly the
// hub's. An alert must not wait because of that.
func TestLocalDeliveryWithOtherDatabaseClock(t *testing.T) {
	dsn := os.Getenv("TEST_MARIADB_DSN")
	for _, offset := range []time.Duration{-10 * time.Minute, -200 * time.Millisecond, 10 * time.Minute} {
		t.Run(offset.String(), func(t *testing.T) {
			shift := func(t *testing.T) {
				if dsn == "" {
					return // The fixture skips.
				}
				cfg, err := mysql.ParseDSN(dsn)
				if err != nil {
					t.Fatal(err)
				}
				if cfg.Params == nil {
					cfg.Params = map[string]string{}
				}
				// A MariaDB session can have its own clock. It stands still at this time.
				cfg.Params["timestamp"] = fmt.Sprintf("%.6f", float64(time.Now().Add(offset).UnixMicro())/1e6)
				t.Setenv("TEST_MARIADB_DSN", cfg.FormatDSN())
			}
			t.Run("outage and recovery", func(t *testing.T) {
				shift(t)
				p := newReviewPipeline(t, "mariadb", true)
				p.useProductionAuthority(t)
				for n, status := range []domain.Status{domain.StatusDown, domain.StatusUp} {
					p.record(t, status)
					p.send(t)
					if len(p.sender.alerts) != n+1 || p.sender.alerts[n].Status != status {
						t.Fatalf("%s: sent %+v", status, p.sender.alerts)
					}
				}
			})
			t.Run("escalation", func(t *testing.T) {
				shift(t)
				testLocalDeliveryCompleteEscalationBehavior(t, "mariadb", "")
			})
		})
	}
}

// hangingChannelSender reports each send when it begins. The channel "hanging"
// answers only after release is closed.
type hangingChannelSender struct {
	begun   chan string
	release chan struct{}
}

func (*hangingChannelSender) Type() string                  { return "webhook" }
func (*hangingChannelSender) Validate(map[string]any) error { return nil }
func (s *hangingChannelSender) Send(ctx context.Context, config map[string]any, alert domain.AlertContext) error {
	channel := strings.TrimPrefix(config["url"].(string), "https://example.test/")
	s.begun <- channel + " " + alert.Status.String()
	if channel == "hanging" {
		<-s.release
	}
	return ctx.Err()
}

func TestLocalDeliveryHangingChannelDelaysOnlyItself(t *testing.T) {
	for _, engine := range []string{"sqlite", "mariadb"} {
		t.Run(engine, func(t *testing.T) {
			p := newReviewPipeline(t, engine, true)
			p.useProductionAuthority(t)
			ctx := t.Context()
			second := p.f.notification(t, p.f.user(t))
			if err := p.repos.MonitorNotificationRepo.Attach(ctx, p.monitor.ID, second, true); err != nil {
				t.Fatal(err)
			}
			if _, err := p.f.db.ExecContext(ctx, `UPDATE notifications SET config = CASE id WHEN ? THEN '{"url":"https://example.test/hanging"}' ELSE '{"url":"https://example.test/healthy"}' END`, second); err != nil {
				t.Fatal(err)
			}
			active, err := refreshService(t, p.f, p.f.db).Refresh(ctx)
			if err != nil {
				t.Fatal(err)
			}
			sender := &hangingChannelSender{begun: make(chan string, 10), release: make(chan struct{})}
			p.consumer.RegisterSender(sender)
			record := func(status domain.Status) {
				t.Helper()
				if err := p.heartbeats.Record(ctx, p.monitor, ports.CheckResult{Status: status, Message: "sample", AssignmentGeneration: 1, ConfigRevision: active.Revision}); err != nil {
					t.Fatal(err)
				}
			}
			expect := func(want ...string) {
				t.Helper()
				var got []string
				for range want {
					select {
					case alert := <-sender.begun:
						got = append(got, alert)
					case <-time.After(5 * time.Second):
						t.Fatalf("only %q began; want %q", got, want)
					}
				}
				slices.Sort(got)
				if !slices.Equal(got, want) {
					t.Fatalf("began %q; want %q", got, want)
				}
			}
			statuses := func() (out []string) {
				t.Helper()
				if err := p.f.db.NewRaw("SELECT status FROM probe_delivery_intents ORDER BY notification_id, source_seq").Scan(ctx, &out); err != nil {
					t.Fatal(err)
				}
				return out
			}

			record(domain.StatusDown)
			tick, done := make(chan time.Time), make(chan error, 1)
			go func() {
				_, err := p.consumer.ProcessBatch(ctx, domain.LocalProbeID, tick)
				done <- err
			}()
			expect("hanging DOWN", "healthy DOWN")
			record(domain.StatusUp)
			tick <- time.Now()
			expect("healthy UP")
			if got := statuses(); !slices.Equal(got[2:], []string{domain.DeliveryStatusLeased, domain.DeliveryStatusPending}) {
				t.Fatalf("alerts of the hanging channel are %q; its recovery has to wait unclaimed", got[2:])
			}
			close(sender.release)
			expect("hanging UP")
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			for _, status := range statuses() {
				if status != domain.DeliveryStatusSent {
					t.Fatalf("alerts ended as %q", statuses())
				}
			}
		})
	}
}

// countingSender accepts every alert at once.
type countingSender struct{ sent atomic.Int32 }

func (*countingSender) Type() string                  { return "webhook" }
func (*countingSender) Validate(map[string]any) error { return nil }
func (s *countingSender) Send(context.Context, map[string]any, domain.AlertContext) error {
	s.sent.Add(1)
	return nil
}

// The checks before a send lock the settings. A save that adds a row has to get in
// during a burst, not after it. SQLite has no such locks.
func TestLocalDeliveryBurstLetsSavesIn(t *testing.T) {
	p := newReviewPipeline(t, "mariadb", true)
	p.useProductionAuthority(t)
	ctx := t.Context()
	user := p.f.user(t)
	policy := p.f.escalationPolicy(t, user)
	monitors := append(make([]int64, 0, 10), p.monitor.ID)
	for range 9 {
		monitors = append(monitors, localMonitor(t, p.f))
	}
	for range 12 {
		channel := p.f.notification(t, user)
		for _, monitorID := range monitors {
			if err := p.repos.MonitorNotificationRepo.Attach(ctx, monitorID, channel, true); err != nil {
				t.Fatal(err)
			}
		}
	}
	active, err := refreshService(t, p.f, p.f.db).Refresh(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, monitorID := range monitors {
		monitor, err := p.repos.MonitorRepo.GetByID(ctx, monitorID)
		if err != nil {
			t.Fatal(err)
		}
		monitor.MaxRetries = 0
		if err := p.heartbeats.Record(ctx, monitor, ports.CheckResult{Status: domain.StatusDown, Message: "sample", AssignmentGeneration: 1, ConfigRevision: active.Revision}); err != nil {
			t.Fatal(err)
		}
	}

	sender := &countingSender{}
	p.consumer.RegisterSender(sender)
	batch, stop := context.WithCancel(ctx)
	defer stop()
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		if _, err := p.consumer.ProcessBatch(batch, domain.LocalProbeID, nil); err != nil && batch.Err() == nil {
			t.Error(err)
		}
	}()
	for sender.sent.Load() < 12 {
		select {
		case <-ended:
			t.Fatalf("the burst ended after %d alerts", sender.sent.Load())
		case <-time.After(time.Millisecond):
		}
	}
	before := sender.sent.Load()
	if err := p.repos.EscalationAssignmentRepo.AssignMonitor(ctx, p.monitor.ID, policy); err != nil {
		t.Fatal(err)
	}
	meanwhile := sender.sent.Load() - before
	stop()
	<-ended
	if meanwhile > 12 {
		t.Fatalf("%d of 121 alerts were sent while a save waited; want 12 at most", meanwhile)
	}
}

// savingAuthority saves other settings right before one step of the first send.
type savingAuthority struct {
	*repository.ProbeActivationStore
	*repository.OperativeDeliveryStore
	step          string
	save          func()
	reads, checks int
}

func (a *savingAuthority) next(step string) {
	if step == a.step {
		a.step = ""
		a.save()
	}
}

func (a *savingAuthority) ReadAppliedLocalDelivery(ctx context.Context, notificationID, revision int64) (*domain.LocalProbeConfigDefinition, error) {
	a.reads++
	a.next("read")
	return a.ProbeActivationStore.ReadAppliedLocalDelivery(ctx, notificationID, revision)
}

func (a *savingAuthority) GetActive(ctx context.Context, probeID string) (*domain.ProbeActiveConfig, error) {
	if a.reads > 0 {
		a.next("after the read")
	}
	return a.ProbeActivationStore.GetActive(ctx, probeID)
}

func (a *savingAuthority) AuthorizeLocalDelivery(ctx context.Context, claim domain.DeliveryClaim, config domain.ProbeActiveConfig, budget time.Duration) (*domain.LocalProviderGrant, error) {
	a.checks++
	a.next("final check")
	return a.OperativeDeliveryStore.AuthorizeLocalDelivery(ctx, claim, config, budget)
}

// useSavingAuthority lets p send with an authority that calls save before the given step.
func useSavingAuthority(t *testing.T, p reviewPipeline, step string, save func()) *savingAuthority {
	t.Helper()
	protector, err := auth.NewProbeConfigProtector(bytes.Repeat([]byte{37}, 32))
	if err != nil {
		t.Fatal(err)
	}
	encoder := probe.LocalConfigEncoder{}
	a := &savingAuthority{ProbeActivationStore: repository.NewProbeActivationStore(p.f.db, encoder, protector), step: step, save: save,
		OperativeDeliveryStore: repository.NewOperativeDeliveryStore(p.f.db, probe.DeliveryCutoverCodec{}, protector, nil, encoder, protector)}
	p.consumer.SetActivationRepository(a)
	p.consumer.SetProviderAuthority(a, a)
	return a
}

// Somebody can save settings at any moment of a send. The alert must not wait for
// the end of its lease then.
func TestLocalDeliveryWhileSettingsAreSaved(t *testing.T) {
	for _, engine := range []string{"sqlite", "mariadb"} {
		for _, tc := range []struct {
			step    string
			applied bool // at once, otherwise a moment later
			checks  int
		}{
			{"read", false, 1},
			{"after the read", true, 1},
			{"final check", true, 2},
			{"final check", false, 2},
		} {
			t.Run(fmt.Sprintf("%s/%s/%t", engine, tc.step, tc.applied), func(t *testing.T) {
				p := newReviewPipeline(t, engine, true)
				apply := func() {
					if _, err := refreshService(t, p.f, p.f.db).Refresh(t.Context()); err != nil {
						t.Error(err)
					}
				}
				var later sync.WaitGroup
				defer later.Wait()
				a := useSavingAuthority(t, p, tc.step, func() {
					if _, err := p.f.db.ExecContext(t.Context(), "UPDATE monitors SET description = 'saved'"); err != nil {
						t.Error(err)
					}
					if tc.applied {
						apply()
					} else {
						later.Go(func() { time.Sleep(300 * time.Millisecond); apply() })
					}
				})
				p.record(t, domain.StatusDown)
				p.send(t)
				if len(p.sender.alerts) != 1 || p.sender.alerts[0].MonitorDescription != "saved" {
					t.Fatalf("sent %+v; want one alert with the saved settings", p.sender.alerts)
				}
				if a.reads != 2 || a.checks != tc.checks {
					t.Errorf("%d reads and %d final checks; want 2 and %d", a.reads, a.checks, tc.checks)
				}
			})
		}
	}
}

// interferer changes a column in all rows of a table and changes it back, right before
// a statement of another transaction. MariaDB ends that transaction then.
type interferer struct {
	statement, table, column string
	left                     atomic.Int32 // how often it still does that
}

func (h *interferer) BeforeQuery(ctx context.Context, event *bun.QueryEvent) context.Context {
	if strings.Contains(event.Query, h.statement) && h.left.Load() > 0 {
		h.left.Add(-1)
		for _, sign := range []string{"+", "-"} {
			if _, err := event.DB.DB.ExecContext(ctx, fmt.Sprintf("UPDATE %s SET %s = %[2]s %s 1", h.table, h.column, sign)); err != nil {
				panic(err)
			}
		}
	}
	return ctx
}

func (*interferer) AfterQuery(context.Context, *bun.QueryEvent) {}

// When somebody changes many monitors one after the other, each of the four tries to
// read the settings can meet a change. The alert must not wait for the end of its
// lease then either.
func TestLocalDeliveryWhileSettingsKeepChanging(t *testing.T) {
	for step, checks := range map[string]int{"read": 1, "final check": 2} {
		t.Run("mariadb/"+step, func(t *testing.T) {
			p := newReviewPipeline(t, "mariadb", true)
			changer := &interferer{statement: "FROM `probes`", table: "monitors", column: "max_retries"}
			attachInPlaceQueryHook(p.f.db, changer)
			a := useSavingAuthority(t, p, step, func() { changer.left.Store(4) })
			p.record(t, domain.StatusDown)
			p.send(t)
			if len(p.sender.alerts) != 1 || changer.left.Load() != 0 {
				t.Fatalf("sent %d alerts, %d changes left; want one alert after 4 changes", len(p.sender.alerts), changer.left.Load())
			}
			if a.reads != 2 || a.checks != checks {
				t.Errorf("%d reads and %d final checks; want 2 and %d", a.reads, a.checks, checks)
			}
		})
	}
}

// deadlock changes the queued alerts in a transaction of its own and then waits for their
// incident, right before a statement of a transaction that holds the incident and wants
// the alerts. It changed more rows, so MariaDB ends the other transaction.
type deadlock struct {
	statement string
	left      atomic.Int32 // how often it still does that
	running   sync.WaitGroup
}

func (h *deadlock) BeforeQuery(ctx context.Context, event *bun.QueryEvent) context.Context {
	if strings.Contains(event.Query, h.statement) && h.left.Load() > 0 {
		h.left.Add(-1)
		tx, err := event.DB.DB.BeginTx(ctx, nil)
		for range 50 {
			if err == nil {
				_, err = tx.ExecContext(ctx, "UPDATE probe_delivery_intents SET config_revision = config_revision + 1")
			}
		}
		if err != nil {
			panic(err)
		}
		h.running.Go(func() {
			_, _ = tx.ExecContext(ctx, "UPDATE probe_incidents SET updated_at = updated_at")
			_ = tx.Rollback()
		})
	}
	return ctx
}

func (*deadlock) AfterQuery(context.Context, *bun.QueryEvent) {}

// Somebody acknowledges an outage while its alerts go out. Neither a result that is stored
// at that moment nor the locks of the checks before a send may make that fail.
func TestLocalDeliveryAcknowledgedWhileSending(t *testing.T) {
	const statement = "UPDATE probe_delivery_intents SET status"
	results := &interferer{statement: statement, table: "probe_delivery_intents", column: "config_revision"}
	locks := &deadlock{statement: statement}
	for _, tc := range []struct {
		name string
		hook bun.QueryHook
		left *atomic.Int32
		uses int32
	}{
		{"result stored", results, &results.left, 1}, // the first try succeeds
		{"deadlock", locks, &locks.left, 3},
	} {
		t.Run("mariadb/"+tc.name, func(t *testing.T) {
			p := newReviewPipeline(t, "mariadb", true)
			p.record(t, domain.StatusDown)
			alert, err := p.repos.AlertRepo.GetOpenByMonitorID(t.Context(), p.monitor.ID)
			if err != nil {
				t.Fatal(err)
			}
			tc.left.Store(3)
			attachInPlaceQueryHook(p.f.db, tc.hook)
			_, err = services.NewAlertService(p.repos.AlertRepo).Acknowledge(t.Context(), alert.ID, nil)
			locks.running.Wait()
			if used := 3 - tc.left.Swap(0); err != nil || used != tc.uses {
				t.Fatalf("acknowledged after %d conflicts: %v; want %d and no error", used, err, tc.uses)
			}
			if p.send(t); len(p.sender.alerts) != 0 {
				t.Fatalf("sent %+v after the acknowledgement", p.sender.alerts)
			}
		})
	}
}
