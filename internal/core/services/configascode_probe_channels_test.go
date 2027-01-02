package services_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

// cfgProbeChannels keeps the store's contract: Replace compares the revision and
// refuses a disabled probe, Restore only saves a first list, and a channel has
// to exist.
type cfgProbeChannels struct {
	registry *cfgProbeRegistry
	notifs   *cfgNotifRepo
	lists    map[string]domain.ProbeAlertChannels
	writes   int
	// beforeWrite plays another admin who saves between read and write.
	beforeWrite func()
}

func (r *cfgProbeChannels) Get(ctx context.Context, probeID string) (domain.ProbeAlertChannels, error) {
	if _, err := r.registry.GetByID(ctx, probeID); err != nil {
		return domain.ProbeAlertChannels{}, err
	}
	return r.lists[probeID], nil
}

func (r *cfgProbeChannels) Replace(ctx context.Context, probeID string, expected int64, channels []domain.ProbeAlertChannel) (domain.ProbeAlertChannels, error) {
	p, err := r.registry.GetByID(ctx, probeID)
	if err != nil {
		return domain.ProbeAlertChannels{}, err
	}
	if !p.Enabled {
		return domain.ProbeAlertChannels{}, ports.ErrConflict
	}
	return r.save(ctx, probeID, expected, channels)
}

func (r *cfgProbeChannels) Restore(ctx context.Context, probeID string, channels []domain.ProbeAlertChannel) (domain.ProbeAlertChannels, error) {
	return r.save(ctx, probeID, 0, channels)
}

func (r *cfgProbeChannels) save(ctx context.Context, probeID string, expected int64, channels []domain.ProbeAlertChannel) (domain.ProbeAlertChannels, error) {
	if r.beforeWrite != nil {
		r.beforeWrite()
	}
	if r.lists[probeID].Revision != expected {
		return domain.ProbeAlertChannels{}, ports.ErrConflict
	}
	for _, c := range channels {
		if _, err := r.notifs.GetByID(ctx, c.NotificationID); err != nil {
			return domain.ProbeAlertChannels{}, domain.ErrValidation
		}
	}
	r.writes++
	r.lists[probeID] = domain.ProbeAlertChannels{Revision: expected + 1, Channels: slices.Clone(channels)}
	return r.lists[probeID], nil
}

// named returns the saved list of a probe as channel name -> include target.
func (r *cfgProbeChannels) named(t *testing.T, probeKey string) map[string]bool {
	t.Helper()
	p, err := r.registry.GetByKey(t.Context(), probeKey)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]bool{}
	for _, c := range r.lists[p.ID].Channels {
		n, err := r.notifs.GetByID(t.Context(), c.NotificationID)
		if err != nil {
			t.Fatal(err)
		}
		out[n.Name] = c.IncludeTarget
	}
	return out
}

func newConfigProbeChannelSvc(t *testing.T) (*services.ConfigService, *cfgProbeChannels) {
	t.Helper()
	svc, _, _, notifs, _ := newConfigSvc(t)
	registry := newCfgProbeRegistry()
	store := &cfgProbeChannels{registry: registry, notifs: notifs, lists: map[string]domain.ProbeAlertChannels{}}
	svc.SetProbeRegistry(registry)
	svc.SetProbeAssignments(newCfgAssignmentRepo(registry))
	svc.SetProbeAlertChannels(store)
	svc.SetFleetActivationGate(services.NewFleetActivationGate(&configFleetReadiness{}, time.Minute))
	return svc, store
}

func channelList(channels ...services.ConfigProbeAlertChannel) *[]services.ConfigProbeAlertChannel {
	list := append([]services.ConfigProbeAlertChannel{}, channels...)
	return &list
}

// probeChannelDoc declares two channels, and both on the probe's own list. The
// second one hides the target.
func probeChannelDoc() *services.ConfigDocument {
	doc := probeDoc()
	hide := false
	for _, key := range []string{"team-us", "pager"} {
		doc.Spec.Notifications = append(doc.Spec.Notifications, services.ConfigNotification{
			Key: key, Name: key, Type: "webhook", Config: map[string]any{"url": "https://example.test/" + key},
		})
	}
	doc.Spec.Probes[0].AlertChannels = channelList(
		services.ConfigProbeAlertChannel{Notification: "team-us"},
		services.ConfigProbeAlertChannel{Notification: "pager", IncludeTarget: &hide},
	)
	return doc
}

func mustApply(t *testing.T, svc *services.ConfigService, doc *services.ConfigDocument, opts services.ConfigApplyOptions) *services.ConfigApplyResult {
	t.Helper()
	res, err := svc.Apply(t.Context(), 1, doc, opts)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	return res
}

func assertNoChanges(t *testing.T, res *services.ConfigApplyResult) {
	t.Helper()
	if len(res.Applied) != 0 || res.Plan.Creates+res.Plan.Updates+res.Plan.Deletes != 0 {
		t.Fatalf("expected no change: applied=%+v plan=%+v", res.Applied, res.Plan)
	}
}

func changeOf(changes []services.ConfigChange, kind, key string) services.ConfigChangeAction {
	for _, c := range changes {
		if c.Kind == kind && c.Key == key {
			return c.Action
		}
	}
	return ""
}

func assertNamed(t *testing.T, store *cfgProbeChannels, want map[string]bool) {
	t.Helper()
	got := store.named(t, "us-east")
	if len(got) != len(want) {
		t.Fatalf("saved list = %v, want %v", got, want)
	}
	for name, include := range want {
		if have, ok := got[name]; !ok || have != include {
			t.Fatalf("saved list = %v, want %v", got, want)
		}
	}
}

func TestConfigProbeChannels_ApplyIsIdempotentAndExportIsFixedPoint(t *testing.T) {
	svc, store := newConfigProbeChannelSvc(t)
	doc := probeChannelDoc()

	plan, err := svc.Plan(t.Context(), 1, doc, services.ConfigApplyOptions{})
	if err != nil || !plan.Valid || changeOf(plan.Changes, "probe_alert_channels", "us-east") != services.ConfigActionCreate {
		t.Fatalf("plan = %+v %v", plan, err)
	}
	if store.writes != 0 {
		t.Fatal("plan saved a list")
	}
	res := mustApply(t, svc, doc, services.ConfigApplyOptions{})
	if changeOf(res.Applied, "probe_alert_channels", "us-east") != services.ConfigActionCreate {
		t.Fatalf("applied = %+v", res.Applied)
	}
	assertNamed(t, store, map[string]bool{"team-us": true, "pager": false})
	assertNoChanges(t, mustApply(t, svc, doc, services.ConfigApplyOptions{}))

	// The order of a list has no meaning.
	slices.Reverse(*doc.Spec.Probes[0].AlertChannels)
	assertNoChanges(t, mustApply(t, svc, doc, services.ConfigApplyOptions{}))

	exported, err := svc.Export(t.Context(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(exported.Spec.Probes) != 1 || exported.Spec.Probes[0].AlertChannels == nil || len(*exported.Spec.Probes[0].AlertChannels) != 2 {
		t.Fatalf("exported probes = %+v", exported.Spec.Probes)
	}
	assertNoChanges(t, mustApply(t, svc, exported, services.ConfigApplyOptions{Prune: true}))
	if store.writes != 1 {
		t.Fatalf("the list was saved %d times, want once", store.writes)
	}
}

func TestConfigProbeChannels_OmittedKeepsExplicitReplacesEmptyClears(t *testing.T) {
	svc, store := newConfigProbeChannelSvc(t)
	mustApply(t, svc, probeChannelDoc(), services.ConfigApplyOptions{})

	omitted := probeChannelDoc()
	omitted.Spec.Probes[0].AlertChannels = nil
	assertNoChanges(t, mustApply(t, svc, omitted, services.ConfigApplyOptions{}))
	assertNamed(t, store, map[string]bool{"team-us": true, "pager": false})

	one := probeChannelDoc()
	one.Spec.Probes[0].AlertChannels = channelList(services.ConfigProbeAlertChannel{Notification: "pager"})
	res := mustApply(t, svc, one, services.ConfigApplyOptions{})
	if changeOf(res.Applied, "probe_alert_channels", "us-east") != services.ConfigActionUpdate {
		t.Fatalf("applied = %+v", res.Applied)
	}
	assertNamed(t, store, map[string]bool{"pager": true})

	empty := probeChannelDoc()
	empty.Spec.Probes[0].AlertChannels = channelList()
	mustApply(t, svc, empty, services.ConfigApplyOptions{})
	assertNamed(t, store, map[string]bool{})
	assertNoChanges(t, mustApply(t, svc, empty, services.ConfigApplyOptions{}))

	// A probe without a list stays unmanaged in an export.
	exported, err := svc.Export(t.Context(), 1)
	if err != nil || exported.Spec.Probes[0].AlertChannels != nil {
		t.Fatalf("exported probes = %+v %v", exported.Spec.Probes, err)
	}
}

func TestConfigProbeChannels_Validate(t *testing.T) {
	svc, _ := newConfigProbeChannelSvc(t)
	tooMany := make([]services.ConfigProbeAlertChannel, domain.MaxProbeAlertChannels+1)
	for i := range tooMany {
		tooMany[i].Notification = "pager"
	}
	for name, tc := range map[string]struct {
		list *[]services.ConfigProbeAlertChannel
		want string
	}{
		"unknown":   {channelList(services.ConfigProbeAlertChannel{Notification: "nobody"}), "probe us-east: unknown notification key nobody"},
		"missing":   {channelList(services.ConfigProbeAlertChannel{}), "probe us-east: alert channel without a notification key"},
		"duplicate": {channelList(services.ConfigProbeAlertChannel{Notification: "pager"}, services.ConfigProbeAlertChannel{Notification: "pager"}), "probe us-east: duplicate alert channel pager"},
		"too many":  {&tooMany, "probe us-east: more than 1000 alert channels"},
	} {
		t.Run(name, func(t *testing.T) {
			doc := probeChannelDoc()
			doc.Spec.Probes[0].AlertChannels = tc.list
			if errs := svc.Validate(t.Context(), doc); !slices.Contains(errs, tc.want) {
				t.Fatalf("errors = %v, want %q", errs[:min(3, len(errs))], tc.want)
			}
		})
	}
	for name, list := range map[string]*[]services.ConfigProbeAlertChannel{"omitted": nil, "empty": channelList()} {
		doc := probeChannelDoc()
		doc.Spec.Probes[0].AlertChannels = list
		if errs := svc.Validate(t.Context(), doc); len(errs) != 0 {
			t.Fatalf("%s list refused: %v", name, errs)
		}
	}
}

func TestConfigProbeChannels_DisabledProbe(t *testing.T) {
	svc, store := newConfigProbeChannelSvc(t)
	off, on := false, true
	disabled := func() *services.ConfigDocument {
		doc := probeChannelDoc()
		doc.Spec.Probes[0].Enabled = &off
		doc.Spec.Monitors[0].ProbeAssignments = nil
		return doc
	}
	// A new hub gets the first list together with the registration, which waits
	// for its enrollment.
	mustApply(t, svc, disabled(), services.ConfigApplyOptions{})
	assertNamed(t, store, map[string]bool{"team-us": true, "pager": false})
	assertNoChanges(t, mustApply(t, svc, disabled(), services.ConfigApplyOptions{}))

	// Changing it is refused, as on the probe's page, and nothing else is written.
	changed := disabled()
	changed.Spec.Probes[0].AlertChannels = channelList()
	changed.Spec.Probes[0].Name = "Renamed"
	plan, err := svc.Plan(t.Context(), 1, changed, services.ConfigApplyOptions{})
	if err != nil || plan.Valid || !containsSubstring(plan.Errors, "probe us-east is disabled") {
		t.Fatalf("plan = %+v %v", plan, err)
	}
	if _, err := svc.Apply(t.Context(), 1, changed, services.ConfigApplyOptions{}); !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("apply = %v", err)
	}
	if p, _ := store.registry.GetByKey(t.Context(), "us-east"); p.Name != "US East" {
		t.Fatal("a refused document renamed the probe")
	}
	assertNamed(t, store, map[string]bool{"team-us": true, "pager": false})

	// The same document may enable the probe and change its list.
	changed.Spec.Probes[0].Enabled = &on
	mustApply(t, svc, changed, services.ConfigApplyOptions{})
	assertNamed(t, store, map[string]bool{})
}

func TestConfigProbeChannels_ExportNeverDeclaresPartOfAList(t *testing.T) {
	svc, store := newConfigProbeChannelSvc(t)
	mustApply(t, svc, probeChannelDoc(), services.ConfigApplyOptions{})
	p, err := store.registry.GetByKey(t.Context(), "us-east")
	if err != nil {
		t.Fatal(err)
	}
	// A channel from the web pages has no key, so a file cannot name it.
	unkeyed := &domain.Notification{UserID: 1, Name: "from-web", Type: "webhook"}
	if err := store.notifs.Create(t.Context(), unkeyed); err != nil {
		t.Fatal(err)
	}
	saved := store.lists[p.ID]
	if _, err := store.Replace(t.Context(), p.ID, saved.Revision, append(slices.Clone(saved.Channels), domain.ProbeAlertChannel{NotificationID: unkeyed.ID, IncludeTarget: true})); err != nil {
		t.Fatal(err)
	}
	exported, err := svc.Export(t.Context(), 1)
	if err != nil || len(exported.Spec.Probes) != 1 || exported.Spec.Probes[0].AlertChannels != nil {
		t.Fatalf("exported probes = %+v %v", exported.Spec.Probes, err)
	}
	assertNoChanges(t, mustApply(t, svc, exported, services.ConfigApplyOptions{Prune: true}))
	assertNamed(t, store, map[string]bool{"team-us": true, "pager": false, "from-web": true})
}

func TestConfigProbeChannels_RecreatesDeletedChannel(t *testing.T) {
	svc, store := newConfigProbeChannelSvc(t)
	doc := probeChannelDoc()
	mustApply(t, svc, doc, services.ConfigApplyOptions{})
	p, _ := store.registry.GetByKey(t.Context(), "us-east")
	saved := store.lists[p.ID]
	// Deleting a channel in the web pages takes it off the list.
	gone := saved.Channels[0].NotificationID
	if err := store.notifs.Delete(t.Context(), gone); err != nil {
		t.Fatal(err)
	}
	saved.Channels = saved.Channels[1:]
	store.lists[p.ID] = saved

	mustApply(t, svc, doc, services.ConfigApplyOptions{})
	assertNamed(t, store, map[string]bool{"team-us": true, "pager": false})
	assertNoChanges(t, mustApply(t, svc, doc, services.ConfigApplyOptions{}))
}

func TestConfigProbeChannels_ConcurrentSaveIsReported(t *testing.T) {
	svc, store := newConfigProbeChannelSvc(t)
	mustApply(t, svc, probeChannelDoc(), services.ConfigApplyOptions{})
	p, _ := store.registry.GetByKey(t.Context(), "us-east")
	doc := probeChannelDoc()
	doc.Spec.Probes[0].AlertChannels = channelList()
	store.beforeWrite = func() {
		saved := store.lists[p.ID]
		saved.Revision++
		store.lists[p.ID] = saved
	}
	if _, err := svc.Apply(t.Context(), 1, doc, services.ConfigApplyOptions{}); !errors.Is(err, services.ErrConfigProbeChannelsChanged) {
		t.Fatalf("apply = %v", err)
	}
	assertNamed(t, store, map[string]bool{"team-us": true, "pager": false})
	store.beforeWrite = nil
	mustApply(t, svc, doc, services.ConfigApplyOptions{})
	assertNamed(t, store, map[string]bool{})
}

func TestConfigProbeChannels_RefusedWithoutStore(t *testing.T) {
	svc, registry, _, _ := newConfigProbeSvc(t)
	_, err := svc.Apply(t.Context(), 1, probeChannelDoc(), services.ConfigApplyOptions{})
	if !errors.Is(err, domain.ErrValidation) || !strings.Contains(err.Error(), "probe alert channels are not available") {
		t.Fatalf("apply = %v", err)
	}
	if len(registry.byID) != 0 {
		t.Fatal("a refused document created the probe")
	}
}
