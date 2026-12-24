package repository_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/checker"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/notifier"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/probe"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository/edge"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

func TestProbeAlertChannelsContract(t *testing.T) {
	for _, engine := range []string{"sqlite", "mariadb"} {
		t.Run(engine, func(t *testing.T) {
			for name, test := range map[string]func(*testing.T, probeRegistryFixture){
				"ProbeAlertsOwnListWithoutHub": testAlertChannelsOffline,
				"WaitingAlertAfterListChange":  testAlertChannelsWaitingAlert,
				"SnapshotScope":                testAlertChannelsSnapshot,
				"NoListKeepsDocument":          testAlertChannelsNoList,
				"DeletedChannelFallsBack":      testAlertChannelsDeletion,
				"ConcurrentCASAndRestart":      testAlertChannelsCAS,
				"LateRollbackAndBounds":        testAlertChannelsRollback,
				"MigrationRoundTrip":           testAlertChannelsMigration,
			} {
				t.Run(name, func(t *testing.T) { test(t, newProbeRegistryFixture(t, engine)) })
			}
		})
	}
}

// webhookChannel inserts an active webhook whose URL identifies it to a test sender.
func webhookChannel(t *testing.T, f probeRegistryFixture, name string) int64 {
	t.Helper()
	at := time.Now().UTC()
	n := &repository.NotificationModel{UserID: f.user(t), Name: name, Type: "webhook", Active: true, Config: repository.JSONField{"url": "https://example.test/" + name}, CreatedAt: at, UpdatedAt: at}
	insertConfigModel(t, f.db, n)
	return n.ID
}

// publishedDocument prepares the probe's current saved graph and returns the
// exact document the hub would send.
func publishedDocument(t *testing.T, f probeRegistryFixture, syncer *repository.RemoteProbeConfigSyncStore, protector ports.ProbeConfigProtector, probeID string, at time.Time) ([]byte, domain.ProbeConfigMetadata) {
	t.Helper()
	meta, err := syncer.RefreshRemote(t.Context(), domain.ProbeConfigTarget{HubID: probeRegistryID2, ProbeID: probeID}, at)
	if err != nil {
		t.Fatal(err)
	}
	stored, err := repository.NewProbeConfigStore(f.db).Latest(t.Context(), probeID)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := protector.Open(t.Context(), meta, stored.ProtectedPayload)
	if err != nil {
		t.Fatal(err)
	}
	return plain, meta
}

func decodedSnapshot(t *testing.T, document []byte) probe.ConfigSnapshot {
	t.Helper()
	snapshot, err := probe.DecodeConfigSnapshot(document)
	if err != nil {
		t.Fatal(err)
	}
	return snapshot
}

type channelSender struct{ sent []string }

func (*channelSender) Type() string                  { return "webhook" }
func (*channelSender) Validate(map[string]any) error { return nil }
func (s *channelSender) Send(_ context.Context, config map[string]any, alert domain.AlertContext) error {
	url, _ := config["url"].(string)
	line := strings.TrimPrefix(url, "https://example.test/")
	if alert.MonitorTarget == "" {
		line += " without target"
	}
	s.sent = append(s.sent, line)
	return nil
}

// newEnrolledProbe creates probe storage that trusts this hub and returns a
// function that opens it. Only one handle can be open at a time.
func newEnrolledProbe(t *testing.T, at time.Time) func() *edge.Store {
	t.Helper()
	ctx, dir := t.Context(), t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	identity := domain.EdgeIdentity{ProbeID: probeRegistryID1, StreamID: uuid.NewString(), Fingerprint: strings.Repeat("a", 64)}
	open := func() *edge.Store {
		t.Helper()
		store, err := edge.Open(ctx, dir, identity, edge.WithTelemetryEncoder(probe.EdgeTelemetryEncoder{}))
		if err != nil {
			t.Fatal(err)
		}
		return store
	}
	store := open()
	enrollment := services.NewEdgeEnrollmentService(store)
	token, err := enrollment.Issue(ctx, at)
	if err != nil {
		t.Fatal(err)
	}
	runtimeToken := "phx_probe_" + base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{1}, 32))
	if err := enrollment.Accept(ctx, token, runtimeToken, domain.EdgeEnrollment{HubID: probeRegistryID2, ProbeID: probeRegistryID1, EnrollmentID: uuid.NewString(), CredentialVersion: 1}, at); err != nil {
		t.Fatal(err)
	}
	if err := store.AcceptConnectionGeneration(ctx, probeRegistryID2, 1); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	return open
}

// The document the hub publishes is all an edge needs: after a cold restart and
// with no hub, the probe's down, reminder, certificate and recovery alerts use
// its own list, while escalation keeps the policy's channels.
func testAlertChannelsOffline(t *testing.T, f probeRegistryFixture) {
	syncer, protector, monitor, _ := remoteSyncFixture(t, f)
	ctx := t.Context()
	at := time.Now().UTC().Add(-10 * time.Minute)
	if _, err := f.db.ExecContext(ctx, "UPDATE monitors SET cert_expiry_notify = ?, max_retries = 0, resend_interval = 1 WHERE id = ?", true, monitor); err != nil {
		t.Fatal(err)
	}
	team, backup, ladder := webhookChannel(t, f, "team"), webhookChannel(t, f, "backup"), webhookChannel(t, f, "ladder")
	policy := &repository.EscalationPolicyModel{UserID: f.user(t), Name: "on call", Enabled: true, CreatedAt: at, UpdatedAt: at}
	insertConfigModel(t, f.db, policy)
	step := &repository.EscalationStepModel{PolicyID: policy.ID, StepOrder: 1, WaitMinutes: 1}
	insertConfigModel(t, f.db, step)
	insertConfigModel(t, f.db, &repository.EscalationStepNotificationModel{StepID: step.ID, NotificationID: ladder})
	insertConfigModel(t, f.db, &repository.EscalationPolicyMonitorModel{MonitorID: monitor, PolicyID: policy.ID})
	if _, err := repository.NewProbeAlertChannelStore(f.db).Replace(ctx, probeRegistryID1, 0, []domain.ProbeAlertChannel{{NotificationID: team}, {NotificationID: backup, IncludeTarget: true}}); err != nil {
		t.Fatal(err)
	}
	document, _ := publishedDocument(t, f, syncer, protector, probeRegistryID1, at)
	defer clear(document)

	open := newEnrolledProbe(t, at)
	configs := func(store *edge.Store) *services.EdgeConfigService {
		return services.NewEdgeConfigService(store, store, probe.NewEdgeConfigDecoder(checker.Get, notifier.Get), protector)
	}
	store := open()
	if _, err := configs(store).Apply(ctx, document, 1, at); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store = open()
	t.Cleanup(func() { _ = store.Close() })

	saved := configs(store)
	config, err := saved.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	sender := &channelSender{}
	recorder := services.NewEdgeRecordingService(store, store, nil)
	delivery := services.NewEdgeDeliveryService(store, saved, store, nil, func(kind string) (ports.NotificationSender, bool) { return sender, kind == "webhook" })
	expect := func(what string, result ports.CheckResult, when time.Time, want ...string) {
		t.Helper()
		sender.sent = nil
		if _, err := recorder.Record(ctx, config, config.Assignments[0], result, when); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		for {
			worked, err := delivery.ProcessNext(ctx, probeRegistryID1)
			if err != nil {
				t.Fatalf("%s: %v", what, err)
			}
			if !worked {
				break
			}
		}
		slices.Sort(sender.sent)
		if !slices.Equal(sender.sent, want) {
			t.Fatalf("%s alerted %q; want %q", what, sender.sent, want)
		}
	}
	down := ports.CheckResult{Status: domain.StatusDown, Message: "controlled failure"}
	expect("down with its first escalation step", down, at, "backup", "ladder", "team without target")
	expect("reminder", down, at.Add(2*time.Minute), "backup", "team without target")
	notAfter := at.Add(5 * 24 * time.Hour)
	expect("recovery with an expiring certificate", ports.CheckResult{Status: domain.StatusUp, Metadata: map[string]string{
		"tls_not_after": notAfter.Format(time.RFC3339Nano), "tls_days_remaining": "5", "tls_issuer": "Phoenix Test CA",
	}}, at.Add(4*time.Minute), "backup", "backup", "team without target", "team without target")
}

// An alert that is still waiting follows the list the probe has when it sends:
// a channel that stays is alerted with its current target setting, a removed one
// is not, and an added one gets only the alerts raised after it was added.
func testAlertChannelsWaitingAlert(t *testing.T, f probeRegistryFixture) {
	syncer, protector, monitor, own := remoteSyncFixture(t, f)
	ctx := t.Context()
	at := time.Now().UTC().Add(-10 * time.Minute)
	if _, err := f.db.ExecContext(ctx, "UPDATE monitors SET max_retries = 0, resend_interval = 1 WHERE id = ?", monitor); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(ctx, "UPDATE notifications SET type = 'webhook', config = ? WHERE id = ?", repository.JSONField{"url": "https://example.test/own"}, own); err != nil {
		t.Fatal(err)
	}
	stays, removed, added := webhookChannel(t, f, "stays"), webhookChannel(t, f, "removed"), webhookChannel(t, f, "added")
	lists := repository.NewProbeAlertChannelStore(f.db)
	store := newEnrolledProbe(t, at)()
	t.Cleanup(func() { _ = store.Close() })
	saved := services.NewEdgeConfigService(store, store, probe.NewEdgeConfigDecoder(checker.Get, notifier.Get), protector)
	revision := int64(0)
	save := func(channels ...domain.ProbeAlertChannel) *domain.EdgeResolvedConfig {
		t.Helper()
		list, err := lists.Replace(ctx, probeRegistryID1, revision, channels)
		if err != nil {
			t.Fatal(err)
		}
		revision = list.Revision
		document, _ := publishedDocument(t, f, syncer, protector, probeRegistryID1, at)
		defer clear(document)
		config, err := saved.Apply(ctx, document, 1, at)
		if err != nil {
			t.Fatal(err)
		}
		return config
	}
	recorder := services.NewEdgeRecordingService(store, store, nil)
	down := func(config *domain.EdgeResolvedConfig, when time.Time) {
		t.Helper()
		if _, err := recorder.Record(ctx, config, config.Assignments[0], ports.CheckResult{Status: domain.StatusDown, Message: "controlled failure"}, when); err != nil {
			t.Fatal(err)
		}
	}
	sender := &channelSender{}
	delivery := services.NewEdgeDeliveryService(store, saved, store, nil, func(kind string) (ports.NotificationSender, bool) { return sender, kind == "webhook" })
	expect := func(what string, want ...string) {
		t.Helper()
		sender.sent = nil
		for worked := true; worked; {
			var err error
			if worked, err = delivery.ProcessNext(ctx, probeRegistryID1); err != nil {
				t.Fatalf("%s: %v", what, err)
			}
		}
		slices.Sort(sender.sent)
		if !slices.Equal(sender.sent, want) {
			t.Fatalf("%s alerted %q; want %q", what, sender.sent, want)
		}
	}

	down(save(domain.ProbeAlertChannel{NotificationID: stays, IncludeTarget: true}, domain.ProbeAlertChannel{NotificationID: removed}), at)
	changed := save(domain.ProbeAlertChannel{NotificationID: stays}, domain.ProbeAlertChannel{NotificationID: added})
	expect("alert waiting while the list changed", "stays without target")
	down(changed, at.Add(2*time.Minute))
	expect("reminder on the new list", "added without target", "stays without target")

	down(changed, at.Add(4*time.Minute))
	cleared := save()
	expect("alert waiting while the list was cleared")
	down(cleared, at.Add(6*time.Minute))
	expect("reminder on the monitor's own channels", "own without target")
}

// jsonPaths collects every object key path, ignoring array positions.
func jsonPaths(value any, prefix string, out map[string]bool) {
	switch v := value.(type) {
	case map[string]any:
		for key, child := range v {
			out[prefix+"."+key] = true
			jsonPaths(child, prefix+"."+key, out)
		}
	case []any:
		for _, child := range v {
			jsonPaths(child, prefix+"[]", out)
		}
	}
}

// Only the probe with a list changes, only for monitors that have channels, and
// its document needs nothing an older probe does not already understand.
func testAlertChannelsSnapshot(t *testing.T, f probeRegistryFixture) {
	syncer, protector, monitor, channel := remoteSyncFixture(t, f)
	ctx := t.Context()
	at := time.Now().UTC()
	f.remote(t, probeRegistryID3, "second-edge")
	quiet := f.monitor(t)
	if _, err := f.assignments.InitializeLocal(ctx, quiet); err != nil {
		t.Fatal(err)
	}
	for id, revision := range map[int64]int64{monitor: 2, quiet: 1} {
		if _, err := f.assignments.Replace(ctx, id, revision, []string{domain.LocalProbeID, probeRegistryID1, probeRegistryID3}, domain.HealthPolicyAnyDown); err != nil {
			t.Fatal(err)
		}
	}
	before, _ := publishedDocument(t, f, syncer, protector, probeRegistryID1, at)
	own := webhookChannel(t, f, "own")
	if _, err := repository.NewProbeAlertChannelStore(f.db).Replace(ctx, probeRegistryID1, 0, []domain.ProbeAlertChannel{{NotificationID: own, IncludeTarget: true}}); err != nil {
		t.Fatal(err)
	}
	links := func(assignments []probe.ConfigAssignment, id int64) []probe.ConfigNotificationLink {
		t.Helper()
		for _, a := range assignments {
			if a.MonitorID == id {
				return a.NotificationLinks
			}
		}
		t.Fatalf("monitor %d is not assigned", id)
		return nil
	}
	after, _ := publishedDocument(t, f, syncer, protector, probeRegistryID1, at.Add(time.Second))
	changed := decodedSnapshot(t, after)
	if got := links(changed.Assignments, monitor); !reflect.DeepEqual(got, []probe.ConfigNotificationLink{{NotificationID: own, IncludeTarget: true}}) {
		t.Fatalf("probe with a list links %+v", got)
	}
	if got := links(changed.Assignments, quiet); len(got) != 0 {
		t.Fatalf("list started alerts for a monitor without channels: %+v", got)
	}
	if len(changed.NotificationChannels) != 1 || changed.NotificationChannels[0].ID != own || bytes.Contains(after, []byte("private-sync-fixture")) {
		t.Fatal("replaced channel or its credential still reaches the probe")
	}

	var beforeJSON, afterJSON any
	if err := errors.Join(json.Unmarshal(before, &beforeJSON), json.Unmarshal(after, &afterJSON)); err != nil {
		t.Fatal(err)
	}
	known, used := map[string]bool{}, map[string]bool{}
	jsonPaths(beforeJSON, "", known)
	jsonPaths(afterJSON, "", used)
	for path := range used {
		// The two fixture channels hold different provider settings.
		if !known[path] && !strings.HasPrefix(path, ".notification_channels[].config.") {
			t.Fatalf("list adds wire field %s", path)
		}
	}
	original := decodedSnapshot(t, before)
	if changed.SchemaVersion != original.SchemaVersion || len(changed.Assignments) != len(original.Assignments) {
		t.Fatal("list changed the document schema or assignments")
	}
	for i := range changed.Assignments {
		if !slices.Equal(changed.Assignments[i].RequiredCapabilities, original.Assignments[i].RequiredCapabilities) {
			t.Fatal("list needs a new probe capability")
		}
	}

	other, _ := publishedDocument(t, f, syncer, protector, probeRegistryID3, at)
	monitorLinks := []probe.ConfigNotificationLink{{NotificationID: channel}}
	if got := links(decodedSnapshot(t, other).Assignments, monitor); !reflect.DeepEqual(got, monitorLinks) {
		t.Fatalf("second probe links %+v; want the monitor's %+v", got, monitorLinks)
	}
	local, err := repository.NewLocalProbeConfigSourceStore(f.db).ReadLocal(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range local.Assignments {
		if a.Monitor.ID == monitor && (len(a.NotificationLinks) != 1 || a.NotificationLinks[0].NotificationID != channel) {
			t.Fatalf("hub check links %+v; want the monitor's channel", a.NotificationLinks)
		}
	}
}

// A probe without a list, or with a cleared one, publishes exactly the same
// bytes, so upgrading the hub or clearing the list creates no new revision.
func testAlertChannelsNoList(t *testing.T, f probeRegistryFixture) {
	syncer, protector, _, channel := remoteSyncFixture(t, f)
	ctx := t.Context()
	at := time.Now().UTC()
	store := repository.NewProbeAlertChannelStore(f.db)
	initial, err := store.Get(ctx, probeRegistryID1)
	if err != nil || initial.Revision != 0 || len(initial.Channels) != 0 {
		t.Fatalf("default list: %+v %v", initial, err)
	}
	document, meta := publishedDocument(t, f, syncer, protector, probeRegistryID1, at)
	if got := decodedSnapshot(t, document).Assignments[0].NotificationLinks; !reflect.DeepEqual(got, []probe.ConfigNotificationLink{{NotificationID: channel}}) {
		t.Fatalf("probe without a list links %+v", got)
	}
	if unchanged, err := store.Replace(ctx, probeRegistryID1, 0, nil); err != nil || unchanged.Revision != 0 {
		t.Fatalf("saving no list created an edit: %+v %v", unchanged, err)
	}
	saved, err := store.Replace(ctx, probeRegistryID1, 0, []domain.ProbeAlertChannel{{NotificationID: webhookChannel(t, f, "own")}})
	if err != nil {
		t.Fatal(err)
	}
	if cleared, err := store.Replace(ctx, probeRegistryID1, saved.Revision, nil); err != nil || cleared.Revision != 2 || len(cleared.Channels) != 0 {
		t.Fatalf("clear: %+v %v", cleared, err)
	}
	again, next := publishedDocument(t, f, syncer, protector, probeRegistryID1, at.Add(time.Second))
	if !domain.SameProbeConfigMetadata(meta, next) || !bytes.Equal(document, again) {
		t.Fatal("cleared list still changes the probe's document")
	}
}

func testAlertChannelsDeletion(t *testing.T, f probeRegistryFixture) {
	syncer, protector, _, channel := remoteSyncFixture(t, f)
	ctx := t.Context()
	at := time.Now().UTC()
	store := repository.NewProbeAlertChannelStore(f.db)
	own := webhookChannel(t, f, "own")
	if _, err := store.Replace(ctx, probeRegistryID1, 0, []domain.ProbeAlertChannel{{NotificationID: own}}); err != nil {
		t.Fatal(err)
	}
	uses, err := store.ListProbesByChannel(ctx, own)
	if err != nil || !reflect.DeepEqual(uses, []domain.ProbeAlertChannelUse{{ProbeID: probeRegistryID1, Name: "sync-edge"}}) {
		t.Fatalf("probes using the channel: %+v %v", uses, err)
	}
	if uses, err := store.ListProbesByChannel(ctx, channel); err != nil || len(uses) != 0 {
		t.Fatalf("monitor channel reported as a probe list: %+v %v", uses, err)
	}
	document, _ := publishedDocument(t, f, syncer, protector, probeRegistryID1, at)
	if got := decodedSnapshot(t, document).NotificationChannels; len(got) != 1 || got[0].ID != own {
		t.Fatalf("own channel not published: %+v", got)
	}
	if _, err := f.db.NewDelete().Table("notifications").Where("id = ?", own).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	saved, err := store.Get(ctx, probeRegistryID1)
	if err != nil || len(saved.Channels) != 0 {
		t.Fatalf("dangling channel: %+v %v", saved, err)
	}
	document, _ = publishedDocument(t, f, syncer, protector, probeRegistryID1, at.Add(time.Second))
	if got := decodedSnapshot(t, document).Assignments[0].NotificationLinks; !reflect.DeepEqual(got, []probe.ConfigNotificationLink{{NotificationID: channel}}) {
		t.Fatalf("emptied list silenced the probe: %+v", got)
	}
	if _, err := store.Replace(ctx, probeRegistryID1, saved.Revision, []domain.ProbeAlertChannel{{NotificationID: channel}}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(ctx, "UPDATE probes SET deleted_at = ? WHERE id = ?", at, probeRegistryID1); err != nil {
		t.Fatal(err)
	}
	if uses, err := store.ListProbesByChannel(ctx, channel); err != nil || len(uses) != 0 {
		t.Fatalf("deleted probe still listed: %+v %v", uses, err)
	}
}

func testAlertChannelsCAS(t *testing.T, f probeRegistryFixture) {
	f.remote(t, probeRegistryID1, "list-edge")
	one, two := webhookChannel(t, f, "one"), webhookChannel(t, f, "two")
	store := repository.NewProbeAlertChannelStore(f.db)
	peer := repository.NewProbeAlertChannelStore(reopenConfigDB(t, f))
	start := make(chan struct{})
	errs := make(chan error, 2)
	var group sync.WaitGroup
	for adapter, channel := range map[*repository.ProbeAlertChannelStore]int64{store: one, peer: two} {
		group.Go(func() {
			<-start
			_, err := adapter.Replace(t.Context(), probeRegistryID1, 0, []domain.ProbeAlertChannel{{NotificationID: channel}})
			errs <- err
		})
	}
	close(start)
	group.Wait()
	close(errs)
	wins, conflicts := 0, 0
	for err := range errs {
		switch {
		case err == nil:
			wins++
		case errors.Is(err, ports.ErrConflict):
			conflicts++
		default:
			t.Fatal(err)
		}
	}
	if wins != 1 || conflicts != 1 {
		t.Fatalf("concurrent saves: %d won, %d conflicted; want 1 and 1", wins, conflicts)
	}
	saved, err := repository.NewProbeAlertChannelStore(reopenConfigDB(t, f)).Get(t.Context(), probeRegistryID1)
	if err != nil || saved.Revision != 1 || len(saved.Channels) != 1 {
		t.Fatalf("restart: %+v %v", saved, err)
	}
	if again, err := store.Replace(t.Context(), probeRegistryID1, 1, saved.Channels); err != nil || !reflect.DeepEqual(again, saved) {
		t.Fatalf("same-value retry: %+v %v", again, err)
	}
	// Order does not matter and is stored canonically.
	both := []domain.ProbeAlertChannel{{NotificationID: two, IncludeTarget: true}, {NotificationID: one}}
	next, err := store.Replace(t.Context(), probeRegistryID1, 1, both)
	if err != nil || next.Revision != 2 || next.Channels[0].NotificationID != one || !next.Channels[1].IncludeTarget {
		t.Fatalf("ordered list: %+v %v", next, err)
	}
}

func testAlertChannelsRollback(t *testing.T, f probeRegistryFixture) {
	f.remote(t, probeRegistryID1, "list-edge")
	first, second := webhookChannel(t, f, "first"), webhookChannel(t, f, "second")
	store := repository.NewProbeAlertChannelStore(f.db)
	original, err := store.Replace(t.Context(), probeRegistryID1, 0, []domain.ProbeAlertChannel{{NotificationID: first}})
	if err != nil {
		t.Fatal(err)
	}
	trigger := "CREATE TRIGGER fail_alert_channels BEFORE INSERT ON probe_alert_channels BEGIN SELECT RAISE(ABORT,'list fault'); END"
	if f.engine == "mariadb" {
		trigger = "CREATE TRIGGER fail_alert_channels BEFORE INSERT ON probe_alert_channels FOR EACH ROW SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='list fault'"
	}
	if _, err := f.db.ExecContext(t.Context(), trigger); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = f.db.ExecContext(context.Background(), "DROP TRIGGER IF EXISTS fail_alert_channels")
	})
	unchanged := func(what string) {
		t.Helper()
		if after, err := store.Get(t.Context(), probeRegistryID1); err != nil || !reflect.DeepEqual(after, original) {
			t.Fatalf("%s changed the list: %+v %v", what, after, err)
		}
	}
	if _, err := store.Replace(t.Context(), probeRegistryID1, 1, []domain.ProbeAlertChannel{{NotificationID: second}}); err == nil {
		t.Fatal("late failure committed")
	}
	unchanged("late failure")
	for name, bad := range map[string][]domain.ProbeAlertChannel{
		"duplicate channel": {{NotificationID: first}, {NotificationID: first}},
		"unknown channel":   {{NotificationID: second + 100000}},
		"zero channel":      {{}},
	} {
		if _, err := store.Replace(t.Context(), probeRegistryID1, 1, bad); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("%s: %v", name, err)
		}
		unchanged(name)
	}
	if _, err := store.Replace(t.Context(), probeRegistryID1, 0, nil); !errors.Is(err, ports.ErrConflict) {
		t.Fatal("stale revision accepted", err)
	}
	if _, err := store.Get(t.Context(), domain.LocalProbeID); !errors.Is(err, domain.ErrValidation) {
		t.Fatal("the hub's own checks got a list", err)
	}
	if _, err := store.Get(t.Context(), probeRegistryID2); !errors.Is(err, ports.ErrNotFound) {
		t.Fatal("missing probe defaulted", err)
	}
	p, err := f.registry.GetByID(t.Context(), probeRegistryID1)
	if err != nil {
		t.Fatal(err)
	}
	p.Enabled = false
	if err := f.registry.Update(t.Context(), p, p.Revision); err != nil {
		t.Fatal(err)
	}
	unchanged("disabling the probe")
	if _, err := store.Replace(t.Context(), probeRegistryID1, 1, nil); !errors.Is(err, ports.ErrConflict) {
		t.Fatal("disabled registration allowed write", err)
	}
}

func testAlertChannelsMigration(t *testing.T, f probeRegistryFixture) {
	name := "112_probe_alert_channels"
	if f.engine == "mariadb" {
		name = "111_probe_alert_channels"
	}
	for _, direction := range []string{"down", "up", "up"} {
		if err := runEngineMigration(t, f.db, f.engine, name, direction); err != nil {
			t.Fatal(err)
		}
	}
	f.remote(t, probeRegistryID1, "list-edge")
	if _, err := repository.NewProbeAlertChannelStore(f.db).Replace(t.Context(), probeRegistryID1, 0, []domain.ProbeAlertChannel{{NotificationID: webhookChannel(t, f, "own")}}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(t.Context(), "INSERT INTO probe_alert_channel_settings (probe_id, revision) VALUES (?, 1)", domain.LocalProbeID); err == nil {
		t.Fatal("schema accepted a list for the hub's own checks")
	}
	if _, err := f.db.ExecContext(t.Context(), "UPDATE probe_alert_channel_settings SET revision = 0 WHERE probe_id = ?", probeRegistryID1); err == nil {
		t.Fatal("schema accepted revision zero")
	}
}
