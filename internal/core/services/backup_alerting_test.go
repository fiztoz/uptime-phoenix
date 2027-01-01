package services

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

// bkProbeChannels and bkProbeWatchdog keep the store contract: the first
// settings of a probe are revision 1 and Restore never replaces them.
type bkProbeChannels map[string]domain.ProbeAlertChannels

func (r bkProbeChannels) Get(_ context.Context, id string) (domain.ProbeAlertChannels, error) {
	return r[id], nil
}

func (r bkProbeChannels) Restore(_ context.Context, id string, channels []domain.ProbeAlertChannel) (domain.ProbeAlertChannels, error) {
	if r[id].Revision > 0 {
		return domain.ProbeAlertChannels{}, ports.ErrConflict
	}
	r[id] = domain.ProbeAlertChannels{Revision: 1, Channels: channels}
	return r[id], nil
}

type bkProbeWatchdog map[string]domain.ProbeWatchdogSettings

func (r bkProbeWatchdog) Get(_ context.Context, id string) (domain.ProbeWatchdogSettings, error) {
	if s, ok := r[id]; ok {
		return s, nil
	}
	return domain.DefaultProbeWatchdogSettings(), nil
}

func (r bkProbeWatchdog) Restore(_ context.Context, id string, s domain.ProbeWatchdogSettings) (domain.ProbeWatchdogSettings, error) {
	if r[id].Revision > 0 {
		return domain.ProbeWatchdogSettings{}, ports.ErrConflict
	}
	if err := domain.ValidateProbeWatchdogSettings(s); err != nil {
		return domain.ProbeWatchdogSettings{}, err
	}
	s.Revision = 1
	r[id] = s
	return s, nil
}

// bkAlerting is the backup harness with every alerting store attached.
type bkAlerting struct {
	*backupHarness
	registry    *backupFakeProbeRegistry
	sets        *backupFakeAssignmentRepo
	policies    *escFakePolicyRepo
	assignments *escFakeAssignRepo
	channels    bkProbeChannels
	watchdog    bkProbeWatchdog
	timeline    *fakeIncidentUpdateRepo
}

func newBkAlerting() *bkAlerting {
	h, registry, sets := newBackupProbeHarness()
	a := &bkAlerting{
		backupHarness: h, registry: registry, sets: sets,
		policies:    newEscFakePolicyRepo(),
		assignments: newEscFakeAssignRepo(),
		channels:    bkProbeChannels{}, watchdog: bkProbeWatchdog{},
		timeline: newFakeIncidentUpdateRepo(),
	}
	// By name, so that this file also builds where the service has no such
	// stores and the tests can report what is missing.
	attach(h.svc, "SetEscalationRepos", a.policies, a.assignments)
	attach(h.svc, "SetProbeAlertSettings", a.channels, a.watchdog)
	attach(h.svc, "SetIncidentUpdateRepo", a.timeline)
	attach(h.svc, "SetCronEvaluator", &scheduleChecker{starts: false})
	return a
}

func attach(svc *BackupService, method string, args ...any) {
	m := reflect.ValueOf(svc).MethodByName(method)
	if !m.IsValid() {
		return
	}
	in := make([]reflect.Value, 0, len(args))
	for _, arg := range args {
		in = append(in, reflect.ValueOf(arg))
	}
	m.Call(in)
}

// exportJSON goes through the file format, as a download and an upload do.
func (a *bkAlerting) exportJSON(t *testing.T, userID int64) map[string]any {
	t.Helper()
	doc, err := a.svc.Export(context.Background(), userID)
	if err != nil {
		t.Fatalf("export: %v", err)
	}
	return jsonMap(t, doc)
}

func jsonMap(t *testing.T, value any) map[string]any {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]any{}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func (a *bkAlerting) importJSON(t *testing.T, userID int64, file map[string]any) map[string]any {
	t.Helper()
	raw, err := json.Marshal(file)
	if err != nil {
		t.Fatal(err)
	}
	var doc BackupDocument
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	summary, err := a.svc.Import(context.Background(), userID, &doc)
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	return jsonMap(t, summary)
}

// reported returns the entries of one list of the file or the summary as
// "kind name: reason".
func reported(doc map[string]any, list string) []string {
	rows, _ := doc[list].([]any)
	out := make([]string, 0, len(rows))
	for _, row := range rows {
		entry, _ := row.(map[string]any)
		name, _ := entry["name"].(string)
		out = append(out, entry["kind"].(string)+" "+name+": "+entry["reason"].(string))
	}
	return out
}

func wantReported(t *testing.T, doc map[string]any, list, prefix string) {
	t.Helper()
	for _, line := range reported(doc, list) {
		if strings.HasPrefix(line, prefix) {
			return
		}
	}
	t.Errorf("%s has no entry %q: %v", list, prefix, reported(doc, list))
}

// seedAlerting stores one monitor in a folder with everything that decides who
// is alerted and when.
func (a *bkAlerting) seedAlerting(t *testing.T, userID int64) {
	t.Helper()
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	probe := seedProbe(t, a.registry, backupProbeTestID)
	// The first channel only moves the IDs, so that remapping matters.
	for _, name := range []string{"spare", "primary", "on-call"} {
		must(a.notifs.Create(ctx, &domain.Notification{UserID: userID, Name: name, Type: "webhook", Active: true, Config: map[string]any{"url": "https://example.test/" + name}}))
	}
	group := &domain.MonitorGroup{UserID: userID, Name: "Shop", Condition: domain.GroupConditionWorstOfChildren}
	must(a.groups.Create(ctx, group))
	seedMonitorWithSet(t, a.backupHarness, a.sets, userID, []string{probe.ID}, domain.HealthPolicyAnyDown)
	policy := &domain.EscalationPolicy{UserID: userID, Name: "Ladder", Enabled: true, Steps: []domain.EscalationStep{
		{StepOrder: 1, WaitMinutes: 5, NotificationIDs: []int64{2}},
		{StepOrder: 2, WaitMinutes: 10, NotificationIDs: []int64{2, 3}},
	}}
	must(a.policies.Create(ctx, policy))
	must(a.assignments.AssignMonitor(ctx, 1, policy.ID))
	must(a.assignments.AssignGroup(ctx, group.ID, policy.ID))
	a.channels[probe.ID] = domain.ProbeAlertChannels{Revision: 4, Channels: []domain.ProbeAlertChannel{{NotificationID: 3, IncludeTarget: true}}}
	a.watchdog[probe.ID] = domain.ProbeWatchdogSettings{Revision: 2, Enabled: true, LostAfterSeconds: 120, RecoverAfterSeconds: 60, ResendInterval: 15, NotificationIDs: []int64{2, 3}}

	page := &domain.StatusPage{Slug: "shop", Title: "Shop"}
	must(a.statusPages.Create(ctx, page))
	must(a.spMonitors.AddMonitor(ctx, page.ID, 1, 0))
	started := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	incident := &domain.Incident{StatusPageID: page.ID, Title: "Outage", CreatedAt: started}
	must(a.incidents.Create(ctx, incident))
	for i, status := range []domain.IncidentStatus{domain.IncidentStatusInvestigating, domain.IncidentStatusResolved} {
		must(a.timeline.Create(ctx, &domain.IncidentUpdate{IncidentID: incident.ID, StatusPageID: page.ID, Status: status, Content: string(status), CreatedAt: started.Add(time.Duration(i) * time.Hour)}))
	}
}

func TestBackupRestoresAlertSettings(t *testing.T) {
	ctx := context.Background()
	src := newBkAlerting()
	src.seedAlerting(t, 1)
	file := src.exportJSON(t, 1)
	if left := reported(file, "not_included"); len(left) != 0 {
		t.Errorf("a complete export names missing parts: %v", left)
	}

	dst := newBkAlerting()
	// The new install already has a channel, so every channel gets another ID.
	if err := dst.notifs.Create(ctx, &domain.Notification{UserID: 7, Name: "existing", Type: "webhook"}); err != nil {
		t.Fatal(err)
	}
	summary := dst.importJSON(t, 7, file)
	if skipped := reported(summary, "skipped"); len(skipped) != 0 {
		t.Fatalf("skipped: %v", skipped)
	}

	// The order of import decides the new IDs, so channels are compared by name.
	names := func(ids ...int64) string {
		out := make([]string, 0, len(ids))
		for _, id := range ids {
			n, err := dst.notifs.GetByID(ctx, id)
			if err != nil {
				t.Fatalf("channel %d: %v", id, err)
			}
			out = append(out, n.Name)
		}
		return strings.Join(out, ",")
	}

	policies, _ := dst.policies.List(ctx)
	if len(policies) != 1 {
		t.Fatalf("escalation policies = %+v, want the ladder", policies)
	}
	ladder := policies[0]
	if ladder.Name != "Ladder" || !ladder.Enabled || ladder.UserID != 7 || len(ladder.Steps) != 2 ||
		ladder.Steps[0].WaitMinutes != 5 || names(ladder.Steps[0].NotificationIDs...) != "primary" ||
		ladder.Steps[1].WaitMinutes != 10 || names(ladder.Steps[1].NotificationIDs...) != "primary,on-call" {
		t.Errorf("restored ladder = %+v", ladder)
	}
	if id, err := dst.assignments.PolicyIDForMonitor(ctx, 1); err != nil || id != ladder.ID {
		t.Errorf("monitor policy = %d, %v", id, err)
	}
	if id, err := dst.assignments.PolicyIDForGroup(ctx, 1); err != nil || id != ladder.ID {
		t.Errorf("group policy = %d, %v", id, err)
	}

	probe, err := dst.registry.GetByKey(ctx, "us-east")
	if err != nil || probe.Enabled {
		t.Fatalf("restored probe = %+v, %v", probe, err)
	}
	if got := dst.channels[probe.ID].Channels; len(got) != 1 || !got[0].IncludeTarget || names(got[0].NotificationID) != "on-call" {
		t.Errorf("probe alert channels = %+v", got)
	}
	got := dst.watchdog[probe.ID]
	if !got.Enabled || got.LostAfterSeconds != 120 || got.RecoverAfterSeconds != 60 || got.ResendInterval != 15 || names(got.NotificationIDs...) != "primary,on-call" {
		t.Errorf("lost-connection settings = %+v", got)
	}

	incident, err := dst.incidents.GetByID(ctx, 1)
	if err != nil || !incident.CreatedAt.Equal(time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)) {
		t.Errorf("incident = %+v, %v", incident, err)
	}
	updates, _ := dst.timeline.ListByIncident(ctx, 1)
	if len(updates) != 2 || updates[1].Status != domain.IncidentStatusResolved || updates[1].StatusPageID != 1 ||
		!updates[1].CreatedAt.Equal(time.Date(2026, 3, 4, 6, 6, 7, 0, time.UTC)) {
		t.Errorf("timeline = %+v", updates)
	}
}

func TestBackupWithoutAlertSettingsStillRestores(t *testing.T) {
	src := newBkAlerting()
	src.seedAlerting(t, 1)
	file := src.exportJSON(t, 1)
	for _, section := range []string{"escalation_policies", "monitor_escalations", "group_escalations", "probe_alert_channels", "probe_connection_alerts", "not_included"} {
		delete(file, section)
	}
	for _, row := range file["incidents"].([]any) {
		delete(row.(map[string]any), "updates")
		delete(row.(map[string]any), "created_at")
	}
	dst := newBkAlerting()
	summary := dst.importJSON(t, 1, file)
	if len(reported(summary, "skipped")) != 0 || summary["monitors_created"] != 1.0 || summary["incidents_created"] != 1.0 {
		t.Fatalf("summary = %v", summary)
	}
	if policies, _ := dst.policies.List(context.Background()); len(policies) != 0 {
		t.Fatalf("policies = %+v", policies)
	}
}

// Settings of a probe are found by key. What cannot be placed is reported and
// never stops the rest.
func TestBackupReportsAlertSettingsItCannotPlace(t *testing.T) {
	ctx := context.Background()
	dst := newBkAlerting()
	known := seedProbe(t, dst.registry, backupProbeTestID)
	dst.channels[known.ID] = domain.ProbeAlertChannels{Revision: 3, Channels: []domain.ProbeAlertChannel{{NotificationID: 99}}}
	summary := dst.importJSON(t, 1, map[string]any{
		"version":       2,
		"notifications": []any{map[string]any{"id": 5, "name": "kept", "type": "webhook"}},
		"escalation_policies": []any{
			map[string]any{"id": 1, "name": "Partly", "enabled": true, "steps": []any{
				map[string]any{"step_order": 1, "wait_minutes": 5, "notification_ids": []any{404}},
				map[string]any{"step_order": 2, "wait_minutes": 10, "notification_ids": []any{5, 404}},
			}},
		},
		"monitor_escalations": []any{map[string]any{"monitor_id": 12, "policy_id": 1}},
		"probe_alert_channels": []any{
			map[string]any{"probe_key": "gone", "channels": []any{map[string]any{"notification_id": 5}}},
			map[string]any{"probe_key": "us-east", "channels": []any{map[string]any{"notification_id": 5}}},
		},
		"probe_connection_alerts": []any{
			map[string]any{"probe_key": "gone", "lost_after_seconds": 90, "recover_after_seconds": 30},
			map[string]any{"probe_key": "us-east", "enabled": true, "lost_after_seconds": 10, "recover_after_seconds": 30, "notification_ids": []any{5, 404}},
		},
	})
	for _, prefix := range []string{
		"escalation_step_channel Partly: 2 channel(s)",
		"monitor_escalation ",
		"probe_alert_channels gone: no probe with this key",
		"probe_alert_channels us-east: the probe already has its own settings",
		"probe_connection_alert gone: no probe with this key",
		"probe_connection_alert us-east: 1 channel(s)",
	} {
		wantReported(t, summary, "skipped", prefix)
	}
	wantReported(t, summary, "adjusted", "probe_connection_alert us-east: ")

	policies, _ := dst.policies.List(ctx)
	if len(policies) != 1 || len(policies[0].Steps) != 1 || policies[0].Steps[0].StepOrder != 1 || policies[0].Steps[0].WaitMinutes != 15 {
		t.Errorf("policy = %+v, want one step after 15 minutes", policies)
	}
	if got := dst.channels[known.ID]; got.Revision != 3 || got.Channels[0].NotificationID != 99 {
		t.Errorf("the saved list was replaced: %+v", got)
	}
	if got := dst.watchdog[known.ID]; got.LostAfterSeconds != domain.MinProbeLostAfterSeconds || !reflect.DeepEqual(got.NotificationIDs, []int64{1}) {
		t.Errorf("lost-connection settings = %+v", got)
	}
}

// Two administrators share folders and channels. Every monitor of the one who
// exports must come back, and the file must name what it does not hold.
func TestBackupWithTwoAdministrators(t *testing.T) {
	ctx := context.Background()
	src := newBkAlerting()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	top := &domain.MonitorGroup{UserID: 2, Name: "Production", Condition: domain.GroupConditionWorstOfChildren}
	must(src.groups.Create(ctx, top))
	sub := &domain.MonitorGroup{UserID: 2, Name: "API", Condition: domain.GroupConditionWorstOfChildren, ParentID: &top.ID}
	must(src.groups.Create(ctx, sub))
	must(src.groups.Create(ctx, &domain.MonitorGroup{UserID: 2, Name: "Unrelated", Condition: domain.GroupConditionWorstOfChildren}))
	foreign := &domain.Notification{UserID: 2, Name: "ops", Type: "webhook", Config: map[string]any{"url": "https://example.test/private"}}
	must(src.notifs.Create(ctx, foreign))
	must(src.monitors.Create(ctx, &domain.Monitor{UserID: 1, Name: "api", Type: "http", GroupID: &sub.ID}))
	must(src.monitors.Create(ctx, &domain.Monitor{UserID: 1, Name: "db", Type: "http"}))
	must(src.monitors.Create(ctx, &domain.Monitor{UserID: 2, Name: "theirs", Type: "http"}))
	must(src.monitorNotifs.Attach(ctx, 2, foreign.ID, true))
	must(src.statusPages.Create(ctx, &domain.StatusPage{Slug: "theirs", Title: "Theirs"}))

	file := src.exportJSON(t, 1)
	raw, _ := json.Marshal(file)
	if strings.Contains(string(raw), "example.test/private") || strings.Contains(string(raw), "Unrelated") {
		t.Fatalf("the file holds items of the other administrator: %s", raw)
	}
	wantReported(t, file, "not_included", "notification ops: belongs to another administrator")
	wantReported(t, file, "not_included", "monitor : belong to other users")
	wantReported(t, file, "not_included", "status_page theirs: ")

	dst := newBkAlerting()
	summary := dst.importJSON(t, 1, file)
	if summary["monitors_created"] != 2.0 || summary["monitor_groups_created"] != 2.0 {
		t.Fatalf("summary = %v", summary)
	}
	wantReported(t, summary, "not_included", "notification ops: ")
	mons, _ := dst.monitors.List(ctx, ports.MonitorFilter{UserID: 1})
	for _, m := range mons {
		if m.Name != "api" {
			continue
		}
		if m.GroupID == nil {
			t.Fatal("api lost its folder")
		}
		g, err := dst.groups.GetByID(ctx, *m.GroupID)
		if err != nil || g.Name != "API" || g.ParentID == nil {
			t.Fatalf("api is in %+v, %v", g, err)
		}
	}
}

// A file written before shared folders were exported still has to bring every
// monitor back.
func TestBackupMissingFolderOrProxyKeepsMonitor(t *testing.T) {
	h := newBackupHarness()
	missing := int64(50)
	summary, err := h.svc.Import(context.Background(), 1, &BackupDocument{Version: 2,
		Monitors: []BackupMonitor{{ID: 1, Name: "api", Type: "http", GroupID: &missing, ProxyID: &missing}}})
	if err != nil {
		t.Fatal(err)
	}
	if summary.MonitorsCreated != 1 {
		t.Fatalf("created %d monitors: %+v", summary.MonitorsCreated, summary.Skipped)
	}
	report := jsonMap(t, summary)
	wantReported(t, report, "skipped", "monitor_group_link api: ")
	wantReported(t, report, "skipped", "monitor_proxy api: ")
}

func TestBackupRestoreRepairsOldValues(t *testing.T) {
	ctx := context.Background()
	dst := newBkAlerting()
	long := strings.Repeat("ก", 300)
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	doc := &BackupDocument{Version: 2,
		Proxies:       []BackupProxy{{ID: 1, Protocol: "http", Host: "http://proxy.local:3128", Port: 3128}, {ID: 2, Protocol: "http", Host: "no such host", Port: 1}},
		Notifications: []BackupNotification{{ID: 1, Name: long, Type: "webhook"}},
		Monitors: []BackupMonitor{
			{ID: 1, Name: long, Type: "http", MaxRetries: -1, RetryInterval: 20, AcceptedStatusCodes: []string{"200", "200"}},
			{ID: 2, Name: "fine", Type: "http", Interval: 30, Timeout: 5},
			{ID: 3, Name: "huge", Type: "http", Config: map[string]any{"body": strings.Repeat("x", 70<<10)}},
		},
		MaintenanceWindows: []BackupMaintenance{
			{ID: 1, Title: "zone", Strategy: "single", StartDate: start, EndDate: start.Add(time.Hour), Timezone: "SAME_AS_SERVER"},
			{ID: 2, Title: "no length", Strategy: "cron", CronExpr: "0 2 * * *"},
			{ID: 3, Title: "typo", Strategy: "cron", CronExpr: "0 2 * *", Duration: 60},
		},
	}
	result, err := dst.svc.Import(ctx, 1, doc)
	if err != nil {
		t.Fatal(err)
	}
	summary := jsonMap(t, result)
	proxies, _ := dst.proxies.List(ctx, 1)
	if len(proxies) != 1 || proxies[0].Host != "proxy.local" {
		t.Errorf("proxies = %+v", proxies)
	}
	mons, _ := dst.monitors.List(ctx, ports.MonitorFilter{UserID: 1})
	if len(mons) != 2 {
		t.Fatalf("monitors = %+v", mons)
	}
	for _, m := range mons {
		if m.Name != "fine" && (len([]rune(m.Name)) != domain.MaxConfigNameLength || m.MaxRetries != 0 || m.RetryInterval != 20 || len(m.AcceptedStatusCodes) != 1) {
			t.Errorf("monitor was not repaired: %+v", m)
		}
	}
	windows, _ := dst.maint.List(ctx, 1)
	if len(windows) != 1 || windows[0].Title != "zone" || windows[0].Timezone != "UTC" {
		t.Errorf("windows = %+v", windows)
	}
	for _, prefix := range []string{"proxy proxy.local: ", "notification ", "monitor ", "maintenance zone: "} {
		wantReported(t, summary, "adjusted", prefix)
	}
	for _, line := range reported(summary, "adjusted") {
		if strings.HasPrefix(line, "monitor fine") {
			t.Errorf("an unchanged monitor is reported: %s", line)
		}
	}
	for _, prefix := range []string{"proxy no such host: ", "monitor huge: ", "maintenance no length: ", "maintenance typo: "} {
		wantReported(t, summary, "skipped", prefix)
	}
	if doc.Monitors[0].Name != long || doc.MaintenanceWindows[0].Timezone != "SAME_AS_SERVER" {
		t.Error("the import changed the caller's document")
	}
}

// Order 0 is the first place on a page.
func TestBackupRestoreKeepsFirstMonitorFirst(t *testing.T) {
	h := newBackupHarness()
	if _, err := h.svc.Import(context.Background(), 1, &BackupDocument{Version: 2,
		Monitors:           []BackupMonitor{{ID: 1, Name: "first", Type: "http"}, {ID: 2, Name: "second", Type: "http"}},
		StatusPages:        []BackupStatusPage{{ID: 1, Slug: "s", Title: "S"}},
		StatusPageMonitors: []BackupStatusPageMonitor{{StatusPageID: 1, MonitorID: 1, DisplayOrder: 0}, {StatusPageID: 1, MonitorID: 2, DisplayOrder: 1}},
	}); err != nil {
		t.Fatal(err)
	}
	links, _ := h.spMonitors.ListByStatusPage(context.Background(), 1)
	for _, link := range links {
		if link.MonitorID == 1 && link.DisplayOrder != 0 {
			t.Fatalf("the first monitor got order %d", link.DisplayOrder)
		}
	}
}
