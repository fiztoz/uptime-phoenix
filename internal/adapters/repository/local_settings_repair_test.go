package repository_test

import (
	"strings"
	"testing"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/probe"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

// One stored value that a region cannot apply must never stop the checks of
// every other monitor in that region.
func TestStoredSettingsNeverStopTheRegion(t *testing.T) {
	type edit struct {
		name  string
		apply func(*testing.T, reviewPipeline) (undo func())
	}
	at := time.Now().UTC().Truncate(time.Second)
	monitorValue := func(name, column string, value, previous any) edit {
		return edit{name, func(t *testing.T, p reviewPipeline) func() {
			set := func(value any) {
				p.f.mustExec(t, "UPDATE monitors SET "+column+" = ? WHERE id = ?", value, p.monitor.ID)
			}
			set(value)
			return func() { set(previous) }
		}}
	}
	window := func(name string, w domain.MaintenanceWindow) edit {
		return edit{name, func(t *testing.T, p reviewPipeline) func() {
			w := w
			w.UserID, w.Title, w.Active = p.monitor.UserID, "window", true
			if err := p.repos.MaintenanceRepo.Create(t.Context(), &w); err != nil {
				t.Fatal(err)
			}
			if err := p.repos.MaintenanceWindowMonitorRepo.Assign(t.Context(), w.ID, p.monitor.ID); err != nil {
				t.Fatal(err)
			}
			return func() { p.f.mustExec(t, "DELETE FROM maintenance_windows WHERE id = ?", w.ID) }
		}}
	}
	long := strings.Repeat("ก", 200)
	edits := []edit{
		monitorValue("LongMonitorName", "name", long, "monitor"),
		monitorValue("BlankMonitorName", "name", "  ", "monitor"),
		monitorValue("LongDescription", "description", strings.Repeat("ก", 6000), ""),
		monitorValue("NegativeRetries", "max_retries", -1, 0),
		monitorValue("NegativeRetryInterval", "retry_interval", -5, 0),
		monitorValue("NegativeResendInterval", "resend_interval", -1, 0),
		monitorValue("NegativeInterval", "check_interval", -1, 60),
		window("UnreadableSchedule", domain.MaintenanceWindow{Strategy: "cron", CronExpr: "every night", Duration: 60, Timezone: "UTC"}),
		window("ImpossibleSchedule", domain.MaintenanceWindow{Strategy: "cron", CronExpr: "0 0 31 2 *", Duration: 60, Timezone: "UTC"}),
		window("ScheduleWithoutDuration", domain.MaintenanceWindow{Strategy: "cron", CronExpr: "0 2 * * *", Timezone: "UTC"}),
		window("WindowEndsBeforeItStarts", domain.MaintenanceWindow{Strategy: "single", StartDate: at, EndDate: at.Add(-time.Hour), Timezone: "UTC"}),
		window("HostLocalTimezone", domain.MaintenanceWindow{Strategy: "cron", CronExpr: "0 2 * * *", Duration: 60, Timezone: "Local"}),
		{"LongChannelName", func(t *testing.T, p reviewPipeline) func() {
			p.f.mustExec(t, "UPDATE notifications SET name = ?", long)
			return func() { p.f.mustExec(t, "UPDATE notifications SET name = ?", "channel") }
		}},
		{"LayoutChangedProvider", func(t *testing.T, p reviewPipeline) func() {
			layout := &repository.NotificationTemplateModel{UserID: p.monitor.UserID, Name: "layout", Provider: "webhook", BodyTemplate: "{{monitor.name}}", Config: repository.JSONField{}, CreatedAt: at, UpdatedAt: at}
			insertConfigModel(t, p.f.db, layout)
			p.f.mustExec(t, "UPDATE notifications SET template_id = ?", layout.ID)
			p.f.mustExec(t, "UPDATE notification_templates SET provider = ? WHERE id = ?", "discord", layout.ID)
			return func() { p.f.mustExec(t, "UPDATE notifications SET template_id = NULL") }
		}},
		{"ProxyWithScheme", func(t *testing.T, p reviewPipeline) func() {
			proxy := &repository.ProxyModel{UserID: p.monitor.UserID, Protocol: "http", Host: "http://proxy.test", Port: 8080, Active: true}
			insertConfigModel(t, p.f.db, proxy)
			p.f.mustExec(t, "UPDATE monitors SET proxy_id = ? WHERE id = ?", proxy.ID, p.monitor.ID)
			return func() { p.f.mustExec(t, "UPDATE monitors SET proxy_id = NULL WHERE id = ?", p.monitor.ID) }
		}},
	}
	for _, engine := range []string{"sqlite", "mariadb"} {
		t.Run(engine, func(t *testing.T) {
			p := newReviewPipeline(t, engine, true)
			other := localMonitor(t, p.f)
			expectRegionRuns(t, p, other)
			for _, change := range edits {
				t.Run(change.name, func(t *testing.T) {
					defer change.apply(t, p)()
					expectRegionRuns(t, p, other)
				})
			}
		})
	}
}

// expectRegionRuns applies the stored settings and records a check of a monitor
// that the change did not touch.
func expectRegionRuns(t *testing.T, p reviewPipeline, monitorID int64) {
	t.Helper()
	ctx := t.Context()
	refresh := refreshService(t, p.f, p.f.db)
	active, err := refresh.Refresh(ctx)
	if err != nil {
		t.Fatalf("apply stored settings: %v", err)
	}
	applied, err := p.active.(ports.LocalAppliedConfigReader).ReadAppliedLocal(ctx)
	if err != nil || applied == nil || applied.Revision != active.Revision {
		t.Fatalf("read applied settings: %v", err)
	}
	monitor, err := p.repos.MonitorRepo.GetByID(ctx, monitorID)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.heartbeats.Record(ctx, monitor, ports.CheckResult{Status: domain.StatusUp, AssignmentGeneration: 1, ConfigRevision: active.Revision}); err != nil {
		t.Fatalf("record a check: %v", err)
	}
	again, err := refresh.Refresh(ctx)
	if err != nil || again.Revision != active.Revision {
		t.Fatalf("a quiet refresh moved revision %d to %+v: %v", active.Revision, again, err)
	}
}

func TestEscalationContinuesAfterAStepLosesItsOnlyChannel(t *testing.T) {
	for _, engine := range []string{"sqlite", "mariadb"} {
		t.Run(engine, func(t *testing.T) {
			p, svc, policy, _ := dueEscalationPipeline(t, engine)
			ctx := t.Context()
			kept := policy.Steps[0].NotificationIDs
			removed := p.f.notification(t, p.monitor.UserID)
			policy.Steps = []domain.EscalationStep{
				{StepOrder: 1, NotificationIDs: kept},
				{StepOrder: 2, WaitMinutes: 1, NotificationIDs: []int64{removed}},
				{StepOrder: 3, WaitMinutes: 1, NotificationIDs: kept},
			}
			if err := p.repos.EscalationPolicyRepo.Update(ctx, policy); err != nil {
				t.Fatal(err)
			}
			if err := p.repos.NotificationRepo.Delete(ctx, removed); err != nil {
				t.Fatal(err)
			}
			other := localMonitor(t, p.f)
			expectRegionRuns(t, p, other)

			// The outage is still open, so its ladder must reach the last step.
			for _, want := range []struct{ step, deliveries int }{{2, 2}, {3, 2}, {3, 3}} {
				p.f.mustExec(t, "UPDATE alert_escalations SET next_run_at = ?", time.Now().UTC().Add(-time.Second))
				if steps, err := svc.RunDue(ctx); err != nil || steps != 1 {
					t.Fatalf("run a step: %d %v", steps, err)
				}
				var step int
				if err := p.f.db.QueryRowContext(ctx, "SELECT next_step FROM alert_escalations").Scan(&step); err != nil || step != want.step {
					t.Fatalf("next step = %d, want %d: %v", step, want.step, err)
				}
				assertTableCount(t, p.f, "probe_delivery_intents", want.deliveries)
			}
		})
	}
}

func TestRemoteSettingsLeaveOutAStepWithoutChannels(t *testing.T) {
	for _, engine := range []string{"sqlite", "mariadb"} {
		t.Run(engine, func(t *testing.T) {
			f := newProbeRegistryFixture(t, engine)
			store, protector, monitor, channel := remoteSyncFixture(t, f)
			ctx, at := t.Context(), time.Now().UTC().Truncate(time.Second)
			policy := &repository.EscalationPolicyModel{UserID: f.user(t), Name: "ladder", Enabled: true, CreatedAt: at, UpdatedAt: at}
			insertConfigModel(t, f.db, policy)
			for order, linked := range []bool{true, false, true} {
				step := &repository.EscalationStepModel{PolicyID: policy.ID, StepOrder: order + 1, WaitMinutes: 5 * (order + 1)}
				insertConfigModel(t, f.db, step)
				if linked {
					insertConfigModel(t, f.db, &repository.EscalationStepNotificationModel{StepID: step.ID, NotificationID: channel})
				}
			}
			insertConfigModel(t, f.db, &repository.EscalationPolicyMonitorModel{MonitorID: monitor, PolicyID: policy.ID})
			f.mustExec(t, "UPDATE monitors SET name = ? WHERE id = ?", strings.Repeat("ก", 200), monitor)

			meta, err := store.RefreshRemote(ctx, syncTarget(), at)
			if err != nil {
				t.Fatalf("publish stored settings: %v", err)
			}
			stored, err := repository.NewProbeConfigStore(f.db).Latest(ctx, probeRegistryID1)
			if err != nil {
				t.Fatal(err)
			}
			plain, err := protector.Open(ctx, meta, stored.ProtectedPayload)
			if err != nil {
				t.Fatal(err)
			}
			snapshot, err := probe.DecodeConfigSnapshot(plain)
			if err != nil {
				t.Fatal(err)
			}
			steps := snapshot.EscalationPolicies[0].Steps
			// The wait of the step left out goes to the one after it: 10 + 15 minutes.
			if len(steps) != 2 || steps[0].Step != 1 || steps[0].DelaySeconds != 300 || steps[1].Step != 2 || steps[1].DelaySeconds != 1500 {
				t.Fatalf("steps = %+v", steps)
			}
			if name := snapshot.Assignments[0].Monitor.Name; len(name) > 255 || !strings.HasPrefix(name, "กก") || strings.Contains(name, "\uFFFD") {
				t.Fatalf("name was not cut at a character: %d bytes", len(name))
			}
		})
	}
}

func TestRefusedSettingsAreStoredOnce(t *testing.T) {
	for _, engine := range []string{"sqlite", "mariadb"} {
		t.Run(engine, func(t *testing.T) {
			p := newReviewPipeline(t, engine, true)
			ctx := t.Context()
			// No repair can invent an address to check.
			p.f.mustExec(t, "UPDATE monitors SET config = ? WHERE id = ?", `{}`, p.monitor.ID)
			refresh := refreshService(t, p.f, p.f.db)
			for range 4 {
				if _, err := refresh.Refresh(ctx); err == nil {
					t.Fatal("settings without an address were applied")
				}
			}
			assertTableCount(t, p.f, "probe_config_snapshots", 2)

			p.f.mustExec(t, "UPDATE monitors SET config = ? WHERE id = ?", `{"url":"https://example.com/fixed"}`, p.monitor.ID)
			active, err := refresh.Refresh(ctx)
			if err != nil || active.Revision != 3 {
				t.Fatalf("corrected settings: %+v %v", active, err)
			}
		})
	}
}
