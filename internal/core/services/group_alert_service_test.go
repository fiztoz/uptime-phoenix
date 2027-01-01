package services

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

// --- fakes ----------------------------------------------------------------

// galertGroupNotifRepo is an in-memory GroupNotificationRepository.
type galertGroupNotifRepo struct {
	mu    sync.Mutex
	next  int64
	links []*domain.GroupNotification
	notif *fakeNotifRepo // resolves ListNotificationsByGroup, as the SQL join does
}

func newGalertGroupNotifRepo(notif *fakeNotifRepo) *galertGroupNotifRepo {
	return &galertGroupNotifRepo{notif: notif}
}

func (r *galertGroupNotifRepo) Attach(_ context.Context, groupID, notificationID int64) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, l := range r.links {
		if l.GroupID == groupID && l.NotificationID == notificationID {
			return nil // idempotent, per the port contract
		}
	}
	r.next++
	r.links = append(r.links, &domain.GroupNotification{ID: r.next, GroupID: groupID, NotificationID: notificationID})
	return nil
}

func (r *galertGroupNotifRepo) Detach(_ context.Context, groupID, notificationID int64) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := r.links[:0]
	for _, l := range r.links {
		if l.GroupID == groupID && l.NotificationID == notificationID {
			continue
		}
		out = append(out, l)
	}
	r.links = out
	return nil
}

func (r *galertGroupNotifRepo) ListByGroup(_ context.Context, groupID int64) ([]*domain.GroupNotification, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []*domain.GroupNotification
	for _, l := range r.links {
		if l.GroupID == groupID {
			cp := *l
			out = append(out, &cp)
		}
	}
	return out, nil
}

func (r *galertGroupNotifRepo) ListByNotification(_ context.Context, notificationID int64) ([]*domain.GroupNotification, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []*domain.GroupNotification
	for _, l := range r.links {
		if l.NotificationID == notificationID {
			cp := *l
			out = append(out, &cp)
		}
	}
	return out, nil
}

func (r *galertGroupNotifRepo) ListNotificationsByGroup(ctx context.Context, groupID int64) ([]*domain.Notification, error) {
	links, err := r.ListByGroup(ctx, groupID)
	if err != nil {
		return nil, err
	}
	out := make([]*domain.Notification, 0, len(links))
	for _, l := range links {
		n, err := r.notif.GetByID(ctx, l.NotificationID)
		if err != nil {
			continue
		}
		out = append(out, n)
	}
	return out, nil
}

// galertSender records every alert actually handed to a provider. The tests
// assert on THIS — the message that would leave the building — not on a return
// value, so a dispatch path that quietly stops sending fails them.
type galertSender struct {
	mu   sync.Mutex
	sent []domain.AlertContext
}

func (s *galertSender) Type() string                    { return "recorder" }
func (s *galertSender) Validate(_ map[string]any) error { return nil }
func (s *galertSender) Send(_ context.Context, cfg map[string]any, alert domain.AlertContext) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	// Stamp which provider received it, so a test can prove an alert went to the
	// folder's provider and NOT to a sibling folder's.
	alert.CheckOutput, _ = cfg["tag"].(string)
	s.sent = append(s.sent, alert)
	return nil
}

func (s *galertSender) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.sent)
}

func (s *galertSender) tags() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.sent))
	for _, a := range s.sent {
		out = append(out, a.CheckOutput)
	}
	return out
}

// galertHarness wires the real NotificationService (with a recording sender) to a
// GroupAlertService over in-memory repos.
type galertHarness struct {
	groups     *grpFakeGroupRepo
	groupNotif *galertGroupNotifRepo
	notifs     *fakeNotifRepo
	monitors   *fakeMonitorRepo
	heartbeats *fakeHeartbeatRepo
	sender     *galertSender
	svc        *GroupAlertService
	notifSvc   *NotificationService
}

func newGalertHarness(t *testing.T) *galertHarness {
	t.Helper()
	notifs := newFakeNotifRepo()
	groupNotif := newGalertGroupNotifRepo(notifs)
	sender := &galertSender{}

	notifSvc := NewNotificationService(notifs, &fakeMonitorNotifLinkRepo{})
	notifSvc.SetGroupNotificationRepo(groupNotif)
	notifSvc.RegisterSender(sender)

	h := &galertHarness{
		groups:     newGrpFakeGroupRepo(),
		groupNotif: groupNotif,
		notifs:     notifs,
		monitors:   &fakeMonitorRepo{},
		heartbeats: newFakeHeartbeatRepo(),
		sender:     sender,
		notifSvc:   notifSvc,
	}
	h.svc = NewGroupAlertService(h.groups, h.groupNotif, h.monitors, h.heartbeats, notifSvc)
	return h
}

// addGroup creates a folder with the given condition and returns it.
func (h *galertHarness) addGroup(t *testing.T, name string, condition domain.GroupCondition, parent *int64) *domain.MonitorGroup {
	t.Helper()
	g := &domain.MonitorGroup{UserID: 1, Name: name, Condition: condition, ParentID: parent}
	if err := h.groups.Create(context.Background(), g); err != nil {
		t.Fatalf("create group %s: %v", name, err)
	}
	return g
}

// addMonitor files a monitor under a folder and returns it.
func (h *galertHarness) addMonitor(id int64, groupID int64) *domain.Monitor {
	m := &domain.Monitor{ID: id, UserID: 1, Name: "m", Active: true, GroupID: &groupID}
	h.monitors.monitors = append(h.monitors.monitors, m)
	return m
}

// addProvider creates a notification and attaches it to a folder. `tag`
// identifies it in the recorded alerts.
func (h *galertHarness) addProvider(t *testing.T, tag string, groupID int64) {
	t.Helper()
	ctx := context.Background()
	n := &domain.Notification{UserID: 1, Name: tag, Type: "recorder", Active: true, Config: map[string]any{"tag": tag}}
	if err := h.notifs.Create(ctx, n); err != nil {
		t.Fatalf("create notification: %v", err)
	}
	if err := h.groupNotif.Attach(ctx, groupID, n.ID); err != nil {
		t.Fatalf("attach notification: %v", err)
	}
}

// beat records a heartbeat for a monitor and runs the folder evaluation, exactly
// as the dispatcher does on the heartbeat path.
func (h *galertHarness) beat(t *testing.T, m *domain.Monitor, status domain.Status) {
	t.Helper()
	ctx := context.Background()
	if err := h.heartbeats.Save(ctx, &domain.Heartbeat{MonitorID: m.ID, Status: status, Time: time.Now().UTC()}); err != nil {
		t.Fatalf("save heartbeat: %v", err)
	}
	h.svc.OnHeartbeat(ctx, m)
}

// --- tests ----------------------------------------------------------------

// A folder whose rollup trips DOWN alerts its own providers exactly once — and
// does not alert a sibling folder's provider.
func TestGroupAlert_TripsDownAlertsOnceToItsOwnProviders(t *testing.T) {
	h := newGalertHarness(t)
	payments := h.addGroup(t, "payments", domain.GroupConditionWorstOfChildren, nil)
	billing := h.addGroup(t, "billing", domain.GroupConditionWorstOfChildren, nil)
	h.addProvider(t, "payments-pager", payments.ID)
	h.addProvider(t, "billing-pager", billing.ID)

	api := h.addMonitor(1, payments.ID)
	h.addMonitor(2, billing.ID)

	h.beat(t, api, domain.StatusUp)
	if got := h.sender.count(); got != 0 {
		t.Fatalf("healthy folder alerted %d times, want 0", got)
	}

	h.beat(t, api, domain.StatusDown)

	if got := h.sender.count(); got != 1 {
		t.Fatalf("folder trip sent %d alerts, want exactly 1 (tags: %v)", got, h.sender.tags())
	}
	if tags := h.sender.tags(); tags[0] != "payments-pager" {
		t.Errorf("alert went to %q, want the tripped folder's own provider %q", tags[0], "payments-pager")
	}
	alert := h.sender.sent[0]
	if alert.Status != domain.StatusDown || alert.MonitorType != "group" || alert.MonitorName != "payments" {
		t.Errorf("alert = {name:%q type:%q status:%v}, want the folder's identity and DOWN",
			alert.MonitorName, alert.MonitorType, alert.Status)
	}

	// Still down: a folder has no resend interval, so it must not re-alert.
	h.beat(t, api, domain.StatusDown)
	if got := h.sender.count(); got != 1 {
		t.Errorf("still-DOWN folder re-alerted (total %d), want no resend", got)
	}
}

// Recovery alerts once, and only after an actual DOWN.
func TestGroupAlert_RecoveryAlertsOnce(t *testing.T) {
	h := newGalertHarness(t)
	g := h.addGroup(t, "payments", domain.GroupConditionWorstOfChildren, nil)
	h.addProvider(t, "pager", g.ID)
	api := h.addMonitor(1, g.ID)

	h.beat(t, api, domain.StatusDown)
	h.beat(t, api, domain.StatusUp)

	if got := h.sender.count(); got != 2 {
		t.Fatalf("got %d alerts, want 2 (trip + recovery)", got)
	}
	recovery := h.sender.sent[1]
	if recovery.Status != domain.StatusUp || recovery.PreviousStatus != domain.StatusDown {
		t.Errorf("recovery alert = %v <- %v, want UP <- DOWN", recovery.Status, recovery.PreviousStatus)
	}

	// Staying up must not alert again.
	h.beat(t, api, domain.StatusUp)
	if got := h.sender.count(); got != 2 {
		t.Errorf("steady-UP folder alerted again (total %d)", got)
	}
}

// A folder whose only provider is off or was removed has told nobody about its outage.
func TestGroupAlert_OutageWithoutActiveProviderStaysDue(t *testing.T) {
	const down, up = domain.StatusDown, domain.StatusUp
	for _, tc := range []struct {
		name        string
		before, off []domain.Status // with the provider on, then off
		after       domain.Status   // with the provider on again
		want        []domain.Status
	}{
		{"turned on during the outage", []domain.Status{up}, []domain.Status{down, down}, down, []domain.Status{down}},
		{"first check ever", nil, []domain.Status{down}, down, []domain.Status{down}},
		{"recovered first", []domain.Status{up}, []domain.Status{down, up}, up, nil},
		{"alerted before", []domain.Status{down}, []domain.Status{down}, down, []domain.Status{down}},
		{"down again", []domain.Status{down}, []domain.Status{up, down}, down, []domain.Status{down, down}},
		{"recovered after an alert", []domain.Status{down}, []domain.Status{up}, up, []domain.Status{down}},
	} {
		for _, removed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/removed=%t", tc.name, removed), func(t *testing.T) {
				h := newGalertHarness(t)
				g := h.addGroup(t, "payments", domain.GroupConditionWorstOfChildren, nil)
				h.addProvider(t, "pager", g.ID)
				api := h.addMonitor(1, g.ID)
				turn := func(on bool) {
					provider, err := h.notifs.GetByID(t.Context(), 1)
					if err != nil {
						t.Fatal(err)
					}
					switch {
					case removed && on:
						err = h.groupNotif.Attach(t.Context(), g.ID, provider.ID)
					case removed:
						err = h.groupNotif.Detach(t.Context(), g.ID, provider.ID)
					default:
						provider.Active = on
						err = h.notifs.Update(t.Context(), provider)
					}
					if err != nil {
						t.Fatal(err)
					}
				}
				for _, status := range tc.before {
					h.beat(t, api, status)
				}
				turn(false)
				for _, status := range tc.off {
					h.beat(t, api, status)
				}
				turn(true)
				h.beat(t, api, tc.after)
				h.beat(t, api, tc.after)
				got := make([]domain.Status, 0, len(h.sender.sent))
				for _, alert := range h.sender.sent {
					got = append(got, alert.Status)
				}
				if !slices.Equal(got, tc.want) {
					t.Fatalf("sent %v; want %v", got, tc.want)
				}
			})
		}
	}
}

// A monitor that is not checked in a folder anymore must not hide the next outage there.
func TestGroupAlert_OutageAfterADownMonitorLeft(t *testing.T) {
	for _, tc := range []struct {
		name  string
		leave func(h *galertHarness, m *domain.Monitor, other int64)
	}{
		{"paused", func(_ *galertHarness, m *domain.Monitor, _ int64) { m.Active = false }},
		{"moved", func(_ *galertHarness, m *domain.Monitor, other int64) { m.GroupID = &other }},
		{"deleted", func(h *galertHarness, m *domain.Monitor, _ int64) {
			h.monitors.monitors = slices.DeleteFunc(h.monitors.monitors, func(o *domain.Monitor) bool { return o == m })
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newGalertHarness(t)
			g := h.addGroup(t, "payments", domain.GroupConditionWorstOfChildren, nil)
			other := h.addGroup(t, "archive", domain.GroupConditionWorstOfChildren, nil)
			h.addProvider(t, "pager", g.ID)
			api, web := h.addMonitor(1, g.ID), h.addMonitor(2, g.ID)
			h.beat(t, web, domain.StatusUp)
			h.beat(t, api, domain.StatusDown)
			tc.leave(h, api, other.ID)
			h.beat(t, web, domain.StatusUp)
			h.beat(t, web, domain.StatusDown)
			got := make([]domain.Status, 0, len(h.sender.sent))
			for _, alert := range h.sender.sent {
				got = append(got, alert.Status)
			}
			if want := []domain.Status{domain.StatusDown, domain.StatusUp, domain.StatusDown}; !slices.Equal(got, want) {
				t.Fatalf("sent %v; want %v", got, want)
			}
		})
	}
}

// PENDING is the retry window and MAINTENANCE is deliberate downtime: neither
// alerts, whatever the folder does.
func TestGroupAlert_PendingAndMaintenanceNeverAlert(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status domain.Status
	}{
		{"pending", domain.StatusPending},
		{"maintenance", domain.StatusMaintenance},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newGalertHarness(t)
			g := h.addGroup(t, "payments", domain.GroupConditionWorstOfChildren, nil)
			h.addProvider(t, "pager", g.ID)
			api := h.addMonitor(1, g.ID)

			h.beat(t, api, domain.StatusUp)
			h.beat(t, api, tc.status)

			if got := h.sender.count(); got != 0 {
				t.Errorf("%s transition sent %d alerts, want 0", tc.name, got)
			}
		})
	}
}

// An "ignore" folder derives no status at all, so it can never alert — even with
// a provider attached to it.
func TestGroupAlert_IgnoreConditionNeverAlerts(t *testing.T) {
	h := newGalertHarness(t)
	g := h.addGroup(t, "archive", domain.GroupConditionIgnore, nil)
	h.addProvider(t, "pager", g.ID)
	api := h.addMonitor(1, g.ID)

	h.beat(t, api, domain.StatusUp)
	h.beat(t, api, domain.StatusDown)

	if got := h.sender.count(); got != 0 {
		t.Errorf("ignore-condition folder alerted %d times, want 0", got)
	}
}

type staticAggregate map[int64]domain.Status

func (s staticAggregate) StatusForMonitors(_ context.Context, ids []int64, now time.Time) (map[int64]domain.Status, error) {
	if now.Location() != time.UTC {
		return nil, errors.New("overall status requires UTC")
	}
	out := make(map[int64]domain.Status, len(ids))
	for _, id := range ids {
		if status, ok := s[id]; ok {
			out[id] = status
		}
	}
	return out, nil
}

// A local UP does not recover the folder while overall policy is still DOWN,
// and UNKNOWN keeps the confirmed incident until a later fresh UP.
func TestGroupAlert_OverallPolicyGovernsRecovery(t *testing.T) {
	h := newGalertHarness(t)
	g := h.addGroup(t, "edge", domain.GroupConditionWorstOfChildren, nil)
	h.addProvider(t, "pager", g.ID)
	api := h.addMonitor(7, g.ID)

	h.beat(t, api, domain.StatusDown)
	if got := h.sender.count(); got != 1 {
		t.Fatalf("trip alerts = %d, want 1", got)
	}

	h.svc.SetAggregateStatus(staticAggregate{api.ID: domain.StatusDown})
	h.beat(t, api, domain.StatusUp)
	if got := h.sender.count(); got != 1 {
		t.Fatalf("regional UP closed the folder (%d alerts)", got)
	}
	if got := h.groups.byID[g.ID].LastStatus; got == nil || *got != domain.StatusDown {
		t.Fatalf("last status = %v, want DOWN kept through the regional UP", got)
	}

	h.svc.SetAggregateStatus(staticAggregate{api.ID: domain.StatusUnknown})
	h.beat(t, api, domain.StatusUp)
	if got := h.sender.count(); got != 1 {
		t.Fatalf("UNKNOWN sent an alert (%d)", got)
	}
	if got := h.groups.byID[g.ID].LastStatus; got == nil || *got != domain.StatusDown {
		t.Fatalf("last status = %v, want DOWN kept through UNKNOWN", got)
	}

	h.svc.SetAggregateStatus(staticAggregate{api.ID: domain.StatusUp})
	h.beat(t, api, domain.StatusUp)
	if got := h.sender.count(); got != 2 {
		t.Fatalf("fresh overall UP alerts = %d, want the recovery", got)
	}
	recovery := h.sender.sent[1]
	if recovery.Status != domain.StatusUp || recovery.PreviousStatus != domain.StatusDown {
		t.Fatalf("recovery = %v <- %v, want UP <- DOWN", recovery.Status, recovery.PreviousStatus)
	}
}

// The folder's condition — not "any monitor is down" — decides the alert. An
// all_down folder with one surviving child stays quiet.
func TestGroupAlert_RespectsCondition(t *testing.T) {
	h := newGalertHarness(t)
	g := h.addGroup(t, "pool", domain.GroupConditionAllDown, nil)
	h.addProvider(t, "pager", g.ID)
	a := h.addMonitor(1, g.ID)
	b := h.addMonitor(2, g.ID)

	h.beat(t, a, domain.StatusUp)
	h.beat(t, b, domain.StatusUp)
	h.beat(t, a, domain.StatusDown) // one down, one up — the pool survives

	if got := h.sender.count(); got != 0 {
		t.Fatalf("all_down folder alerted with a survivor still UP (%d alerts)", got)
	}

	h.beat(t, b, domain.StatusDown) // now the whole pool is down

	if got := h.sender.count(); got != 1 {
		t.Errorf("all_down folder sent %d alerts once every child was DOWN, want 1", got)
	}
}

// A monitor deep in a subfolder trips its ancestors too: the parent's rollup sees
// the subfolder's derived status.
func TestGroupAlert_NestedSubfolderTripsAncestor(t *testing.T) {
	h := newGalertHarness(t)
	parent := h.addGroup(t, "platform", domain.GroupConditionWorstOfChildren, nil)
	child := h.addGroup(t, "payments", domain.GroupConditionWorstOfChildren, &parent.ID)
	h.addProvider(t, "platform-pager", parent.ID)
	h.addProvider(t, "payments-pager", child.ID)

	api := h.addMonitor(1, child.ID)
	h.beat(t, api, domain.StatusUp)
	h.beat(t, api, domain.StatusDown)

	tags := h.sender.tags()
	if len(tags) != 2 {
		t.Fatalf("got %d alerts (%v), want 2 — the subfolder and its parent", len(tags), tags)
	}
	seen := map[string]bool{tags[0]: true, tags[1]: true}
	if !seen["payments-pager"] || !seen["platform-pager"] {
		t.Errorf("alerts went to %v, want both the subfolder's and the parent's provider", tags)
	}
}

// THE RACE. Two monitors in one folder are checked by two workers at the same
// instant; both recompute the rollup as DOWN. Exactly one alert may leave the
// building — the compare-and-set decides which worker sends.
func TestGroupAlert_ConcurrentHeartbeatsAlertOnce(t *testing.T) {
	h := newGalertHarness(t)
	g := h.addGroup(t, "payments", domain.GroupConditionWorstOfChildren, nil)
	h.addProvider(t, "pager", g.ID)
	a := h.addMonitor(1, g.ID)
	b := h.addMonitor(2, g.ID)

	ctx := context.Background()
	for _, m := range []*domain.Monitor{a, b} {
		if err := h.heartbeats.Save(ctx, &domain.Heartbeat{MonitorID: m.ID, Status: domain.StatusDown, Time: time.Now().UTC()}); err != nil {
			t.Fatalf("save heartbeat: %v", err)
		}
	}

	var wg sync.WaitGroup
	for _, m := range []*domain.Monitor{a, b} {
		wg.Add(1)
		go func(m *domain.Monitor) {
			defer wg.Done()
			h.svc.OnHeartbeat(ctx, m)
		}(m)
	}
	wg.Wait()

	if got := h.sender.count(); got != 1 {
		t.Errorf("concurrent heartbeats in one folder sent %d alerts, want exactly 1 "+
			"(the compare-and-set on last_status is what makes this 1, not 2)", got)
	}
}

// A monitor filed in no folder must not blow up — or reach for a folder.
func TestGroupAlert_MonitorWithoutGroupIsNoOp(t *testing.T) {
	h := newGalertHarness(t)
	m := &domain.Monitor{ID: 1, UserID: 1, Name: "loose"}

	h.svc.OnHeartbeat(context.Background(), m)

	if got := h.sender.count(); got != 0 {
		t.Errorf("ungrouped monitor produced %d folder alerts, want 0", got)
	}
}

// Remote evidence pages the folder's own channel from overall policy. It does
// not send the monitor's direct notification, and a second sample of the same
// overall status does not page again.
func TestGroupAlert_RegionalEvidencePagesGroupChannelOnly(t *testing.T) {
	h := newGalertHarness(t)
	g := h.addGroup(t, "edge", domain.GroupConditionWorstOfChildren, nil)
	h.addProvider(t, "folder-pager", g.ID)
	remote := h.addMonitor(7, g.ID)
	direct := &domain.Notification{UserID: 1, Name: "direct", Type: "recorder", Active: true, Config: map[string]any{"tag": "monitor-direct"}}
	if err := h.notifs.Create(context.Background(), direct); err != nil {
		t.Fatal(err)
	}
	h.svc.SetAggregateStatus(staticAggregate{remote.ID: domain.StatusDown})

	h.svc.OnRegionalEvidence(context.Background(), []int64{remote.ID, remote.ID, 0})
	if got := h.sender.tags(); len(got) != 1 || got[0] != "folder-pager" {
		t.Fatalf("folder pages = %v, want [folder-pager]", got)
	}
	sent := h.sender.sent[0]
	if sent.AlertScope != domain.AlertScopeGroup || sent.GroupName != "edge" || sent.MonitorID != 0 || sent.Status != domain.StatusDown {
		t.Fatalf("folder alert became a monitor alert: %+v", sent)
	}

	h.svc.OnRegionalEvidence(context.Background(), []int64{remote.ID})
	if got := h.sender.count(); got != 1 {
		t.Fatalf("unchanged overall status paged again (%d)", got)
	}

	h.svc.SetAggregateStatus(staticAggregate{remote.ID: domain.StatusUnknown})
	h.svc.OnRegionalEvidence(context.Background(), []int64{remote.ID})
	if got := h.sender.count(); got != 1 {
		t.Fatalf("UNKNOWN cleared the folder incident (%d)", got)
	}

	h.svc.SetAggregateStatus(staticAggregate{remote.ID: domain.StatusUp})
	h.svc.OnRegionalEvidence(context.Background(), []int64{remote.ID})
	if got := h.sender.count(); got != 2 || h.sender.sent[1].Status != domain.StatusUp || h.sender.sent[1].PreviousStatus != domain.StatusDown {
		t.Fatalf("fresh overall UP did not recover the folder: %+v", h.sender.sent)
	}
}

// THE ASK. A notification flagged is_default ("auto-attach to new monitors") must
// attach to a new MONITOR and never to a new FOLDER.
//
// This is the test that would catch the feature being wrong: a version that
// pre-ticked default providers on folders would still create the group, still
// return 201, and still pass every other test in this file.
func TestGroupCreate_DefaultNotificationNeverAutoAttaches(t *testing.T) {
	ctx := context.Background()
	notifs := newFakeNotifRepo()
	groupNotif := newGalertGroupNotifRepo(notifs)
	monitorNotif := &fakeMonitorNotifLinkRepo{}

	def := &domain.Notification{UserID: 1, Name: "default-pager", Type: "recorder", Active: true, IsDefault: true}
	if err := notifs.Create(ctx, def); err != nil {
		t.Fatalf("create notification: %v", err)
	}

	groupRepo := newGrpFakeGroupRepo()
	groupSvc := NewMonitorGroupService(groupRepo, &fakeMonitorRepo{}, newFakeHeartbeatRepo(), testLogger())

	g := &domain.MonitorGroup{UserID: 1, Name: "payments", Condition: domain.GroupConditionWorstOfChildren}
	if err := groupSvc.Create(ctx, g); err != nil {
		t.Fatalf("create group: %v", err)
	}

	links, err := groupNotif.ListByGroup(ctx, g.ID)
	if err != nil {
		t.Fatalf("list group notifications: %v", err)
	}
	if len(links) != 0 {
		t.Errorf("creating a folder auto-attached %d default notification(s); folders must never auto-attach — "+
			"is_default means 'attach to new MONITORS'", len(links))
	}

	// The same flag must still do its job on a monitor — this is the control, and
	// it is what keeps the fix from being "delete the auto-attach feature".
	monitorSvc := NewMonitorService(newCloneFakeMonitorRepo(), newFakeBus())
	monitorSvc.SetDefaultNotificationLinker(notifs, monitorNotif)
	m := &domain.Monitor{UserID: 1, Name: "api", Type: "http", Interval: 60}
	if err := monitorSvc.Create(ctx, m); err != nil {
		t.Fatalf("create monitor: %v", err)
	}
	monLinks, err := monitorNotif.ListByMonitor(ctx, m.ID)
	if err != nil {
		t.Fatalf("list monitor notifications: %v", err)
	}
	if len(monLinks) != 1 {
		t.Errorf("creating a monitor attached %d default notifications, want 1 — "+
			"the monitor auto-attach must keep working", len(monLinks))
	}
}

// scopedMonitorRepo honors MonitorFilter.RestrictToIDs like the real
// repositories and counts how many monitor rows each List call returned.
type scopedMonitorRepo struct {
	fakeMonitorRepo
	filters  []ports.MonitorFilter
	returned int
}

func (r *scopedMonitorRepo) List(_ context.Context, filter ports.MonitorFilter) ([]*domain.Monitor, error) {
	r.filters = append(r.filters, filter)
	out := r.monitors
	if filter.RestrictToIDs {
		allowed := make(map[int64]bool, len(filter.MonitorIDs))
		for _, id := range filter.MonitorIDs {
			allowed[id] = true
		}
		out = nil
		for _, m := range r.monitors {
			if allowed[m.ID] {
				out = append(out, m)
			}
		}
	}
	r.returned += len(out)
	return out, nil
}

// Remote evidence arrives for every committed replay batch, so it must load
// only the monitors it names. Reading the whole inventory per batch made each
// observation O(all monitors) and dominated database reads at 1000 monitors.
// (A folder that has providers still reads its children for the rollup; that
// is covered by TestGroupAlert_RegionalEvidencePagesGroupChannelOnly.)
func TestGroupAlert_RegionalEvidenceLoadsOnlyAffectedMonitors(t *testing.T) {
	h := newGalertHarness(t)
	repo := &scopedMonitorRepo{}
	h.svc = NewGroupAlertService(h.groups, h.groupNotif, repo, h.heartbeats, h.notifSvc)
	g := h.addGroup(t, "quiet", domain.GroupConditionWorstOfChildren, nil)
	for id := int64(1); id <= 1000; id++ {
		groupID := g.ID
		repo.monitors = append(repo.monitors, &domain.Monitor{ID: id, UserID: 1, Name: "m", Active: true, GroupID: &groupID})
	}
	h.svc.SetAggregateStatus(staticAggregate{7: domain.StatusDown})

	h.svc.OnRegionalEvidence(context.Background(), []int64{7, 7, 0, -3})

	if len(repo.filters) != 1 {
		t.Fatalf("List calls = %d, want 1", len(repo.filters))
	}
	f := repo.filters[0]
	if !f.RestrictToIDs || len(f.MonitorIDs) != 1 || f.MonitorIDs[0] != 7 {
		t.Fatalf("filter = %+v, want RestrictToIDs with exactly [7]", f)
	}
	if repo.returned != 1 {
		t.Fatalf("monitor rows loaded = %d, want 1 (not the whole inventory)", repo.returned)
	}
	if got := h.sender.count(); got != 0 {
		t.Fatalf("folder without providers paged %d times, want 0", got)
	}
}

// Evidence for monitors in no folder must not even load the folder tree.
func TestGroupAlert_RegionalEvidenceForUnfiledMonitorsSkipsFolderTree(t *testing.T) {
	h := newGalertHarness(t)
	groups := &countingGroupRepo{grpFakeGroupRepo: h.groups}
	h.svc = NewGroupAlertService(groups, h.groupNotif, h.monitors, h.heartbeats, h.notifSvc)
	h.monitors.monitors = append(h.monitors.monitors, &domain.Monitor{ID: 9, UserID: 1, Name: "loose"})

	h.svc.OnRegionalEvidence(context.Background(), []int64{9})

	if groups.listAll != 0 {
		t.Fatalf("folder tree loaded %d times for an unfiled monitor, want 0", groups.listAll)
	}
	if got := h.sender.count(); got != 0 {
		t.Fatalf("unfiled monitor produced %d folder alerts, want 0", got)
	}
}

type countingGroupRepo struct {
	*grpFakeGroupRepo
	listAll int
}

func (r *countingGroupRepo) ListAll(ctx context.Context) ([]*domain.MonitorGroup, error) {
	r.listAll++
	return r.grpFakeGroupRepo.ListAll(ctx)
}
