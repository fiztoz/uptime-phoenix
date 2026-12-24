package services

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

// deliveryHistoryFake keeps applied configurations the way a probe does: only
// the ones it accepted, so revisions may have gaps.
type deliveryHistoryFake struct {
	edgeDeliveryFake
	history     []*domain.EdgeResolvedConfig
	historyErr  error
	reads       int
	onAuthorize func(*deliveryHistoryFake) error
	finished    int
}

func (f *deliveryHistoryFake) LoadFrom(_ context.Context, revision int64) (*domain.EdgeResolvedConfig, error) {
	f.reads++
	if f.historyErr != nil {
		return nil, f.historyErr
	}
	for _, config := range f.history {
		if config.Metadata.Revision >= revision {
			return config, nil
		}
	}
	return nil, ports.ErrNotFound
}

func (f *deliveryHistoryFake) AuthorizeEdgeDelivery(ctx context.Context, claim domain.DeliveryClaim, config domain.ProbeConfigMetadata, budget time.Duration) (*domain.QueuedDelivery, error) {
	if f.onAuthorize != nil {
		if err := f.onAuthorize(f); err != nil {
			return nil, err
		}
	}
	if config.Revision != f.config.Metadata.Revision {
		return nil, ports.ErrStaleLocalState
	}
	return f.edgeDeliveryFake.AuthorizeEdgeDelivery(ctx, claim, config, budget)
}

func (f *deliveryHistoryFake) FinishDelivery(ctx context.Context, claim domain.DeliveryClaim, result domain.DeliveryResult) error {
	f.finished++
	return f.edgeDeliveryFake.FinishDelivery(ctx, claim, result)
}

// apply accepts a later configuration. Every dependency version follows the
// document revision, exactly as the hub encodes it.
func (f *deliveryHistoryFake) apply(revision int64, edit func(*domain.EdgeResolvedConfig)) {
	next := deliveryChangeConfig(revision)
	if edit != nil {
		edit(next)
	}
	f.config = next
	f.history = append(f.history, next)
}

func deliveryChangeConfig(revision int64) *domain.EdgeResolvedConfig {
	template := int64(8)
	channel := func(id int64, template *int64) domain.EdgeResolvedChannel {
		return domain.EdgeResolvedChannel{Version: revision, Notification: &domain.Notification{ID: id, Name: "Operations", Type: "webhook", Active: true, TemplateID: template, Config: map[string]any{"url": "https://hooks.example.test/a"}}}
	}
	assignment := func(id int64) domain.EdgeResolvedAssignment {
		return domain.EdgeResolvedAssignment{Monitor: &domain.Monitor{ID: id, Name: "API", Type: "http", Active: true}, Generation: 2, NotificationLinks: []domain.MonitorNotification{{MonitorID: id, NotificationID: 7}}}
	}
	return &domain.EdgeResolvedConfig{
		Metadata:    domain.ProbeConfigMetadata{ProbeConfigTarget: domain.ProbeConfigTarget{HubID: "hub", ProbeID: "probe"}, Revision: revision},
		Assignments: []domain.EdgeResolvedAssignment{assignment(1), assignment(2)},
		Channels:    map[int64]domain.EdgeResolvedChannel{7: channel(7, &template), 9: channel(9, nil)},
		Templates:   map[int64]*domain.NotificationTemplate{8: {ID: 8, Name: "JSON", Provider: "webhook", BodyTemplate: "body"}},
		Maintenance: map[int64]*domain.MaintenanceWindow{},
	}
}

func deliveryChangeFixture(t *testing.T) (*deliveryHistoryFake, *edgeSourceFake, *EdgeDeliveryService) {
	t.Helper()
	at := time.Now().UTC()
	until := at.Add(time.Minute)
	source := &edgeSourceFake{}
	source.e.Incident = &domain.RegionalIncident{SourceAlertID: "incident", Status: domain.AlertStatusFiring, TransitionVersion: 1}
	f := &deliveryHistoryFake{}
	f.apply(3, nil)
	f.item = domain.QueuedDelivery{DeliveryIntent: domain.DeliveryIntent{DeliveryID: "delivery", ProbeID: "probe", SourceAlertID: "incident", SourceTransitionVersion: 1, NotificationID: 7, NotificationVersion: 3}, ConfigRevision: 3, MonitorID: 1, AssignmentGeneration: 2, CheckStatus: domain.StatusDown, Status: domain.DeliveryStatusLeased, Attempt: 2, LeaseToken: "claim", LeaseUntil: &until, StartedAt: at.Add(-time.Minute)}
	svc := NewEdgeDeliveryService(f, f, source, nil, func(string) (ports.NotificationSender, bool) { return f, true })
	svc.now = func() time.Time { return at }
	return f, source, svc
}

func editChannel(edit func(*domain.Notification)) func(*domain.EdgeResolvedConfig) {
	return func(c *domain.EdgeResolvedConfig) { edit(c.Channels[7].Notification) }
}

// TestEdgeDeliveryAcrossConfigChange pins the waiting-alert contract. Any saved
// change on a probe creates a new revision of its whole configuration, and that
// used to retire every alert still waiting to send or retry.
func TestEdgeDeliveryAcrossConfigChange(t *testing.T) {
	url := editChannel(func(n *domain.Notification) { n.Config["url"] = "https://hooks.example.test/b" })
	disabled := editChannel(func(n *domain.Notification) { n.Active = false })
	for _, tc := range []struct {
		name   string
		change func(*deliveryHistoryFake, *edgeSourceFake)
		sent   bool
	}{
		{"this monitor edited", func(f *deliveryHistoryFake, _ *edgeSourceFake) {
			f.apply(4, func(c *domain.EdgeResolvedConfig) { c.Assignments[0].Monitor.Description = "edited" })
		}, true},
		{"other monitor removed", func(f *deliveryHistoryFake, _ *edgeSourceFake) {
			f.apply(4, func(c *domain.EdgeResolvedConfig) { c.Assignments = c.Assignments[:1] })
		}, true},
		{"other channel edited", func(f *deliveryHistoryFake, _ *edgeSourceFake) {
			f.apply(4, func(c *domain.EdgeResolvedConfig) {
				c.Channels[9].Notification.Config["url"] = "https://changed.example.test"
			})
		}, true},
		{"channel and template renamed", func(f *deliveryHistoryFake, _ *edgeSourceFake) {
			f.apply(4, func(c *domain.EdgeResolvedConfig) {
				c.Channels[7].Notification.Name = "On call"
				c.Templates[8].Name = "Page"
			})
		}, true},
		{"channel added to the monitor", func(f *deliveryHistoryFake, _ *edgeSourceFake) {
			f.apply(4, func(c *domain.EdgeResolvedConfig) {
				c.Assignments[0].NotificationLinks = append(c.Assignments[0].NotificationLinks, domain.MonitorNotification{MonitorID: 1, NotificationID: 9})
			})
		}, true},
		{"several edits with revisions the probe never applied", func(f *deliveryHistoryFake, _ *edgeSourceFake) {
			f.apply(4, nil)
			f.apply(9, nil)
			f.apply(12, nil)
		}, true},
		{"channel address edited", func(f *deliveryHistoryFake, _ *edgeSourceFake) { f.apply(4, url) }, false},
		{"channel address edited and restored", func(f *deliveryHistoryFake, _ *edgeSourceFake) { f.apply(4, url); f.apply(5, nil) }, false},
		{"channel disabled", func(f *deliveryHistoryFake, _ *edgeSourceFake) { f.apply(4, disabled) }, false},
		{"channel disabled and restored", func(f *deliveryHistoryFake, _ *edgeSourceFake) { f.apply(4, disabled); f.apply(5, nil) }, false},
		{"template edited", func(f *deliveryHistoryFake, _ *edgeSourceFake) {
			f.apply(4, func(c *domain.EdgeResolvedConfig) { c.Templates[8].BodyTemplate = "edited" })
		}, false},
		{"channel removed", func(f *deliveryHistoryFake, _ *edgeSourceFake) {
			f.apply(4, func(c *domain.EdgeResolvedConfig) { delete(c.Channels, 7) })
		}, false},
		{"channel replaced on the monitor", func(f *deliveryHistoryFake, _ *edgeSourceFake) {
			f.apply(4, func(c *domain.EdgeResolvedConfig) { c.Assignments[0].NotificationLinks[0].NotificationID = 9 })
		}, false},
		{"monitor paused", func(f *deliveryHistoryFake, _ *edgeSourceFake) {
			f.apply(4, func(c *domain.EdgeResolvedConfig) { c.Assignments[0].Monitor.Active = false })
		}, false},
		{"monitor removed", func(f *deliveryHistoryFake, _ *edgeSourceFake) {
			f.apply(4, func(c *domain.EdgeResolvedConfig) { c.Assignments = c.Assignments[1:] })
		}, false},
		{"monitor recovered", func(f *deliveryHistoryFake, s *edgeSourceFake) {
			f.apply(4, nil)
			s.e.Incident.Status = domain.AlertStatusResolved
		}, false},
		{"alert acknowledged", func(f *deliveryHistoryFake, s *edgeSourceFake) {
			f.apply(4, nil)
			s.e.Incident.Status = domain.AlertStatusAcked
		}, false},
		{"original settings missing", func(f *deliveryHistoryFake, _ *edgeSourceFake) { f.apply(4, nil); f.history = f.history[1:] }, false},
		{"original settings unreadable", func(f *deliveryHistoryFake, _ *edgeSourceFake) { f.apply(4, nil); f.historyErr = domain.ErrValidation }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, source, svc := deliveryChangeFixture(t)
			tc.change(f, source)
			if worked, err := svc.ProcessNext(t.Context(), "probe"); err != nil || !worked {
				t.Fatalf("worked=%v err=%v", worked, err)
			}
			wantSends, wantStatus := 0, domain.DeliveryStatusSuperseded
			if tc.sent {
				wantSends, wantStatus = 1, domain.DeliveryStatusSent
			}
			if len(f.sent) != wantSends || f.result.Status != wantStatus || f.finished != 1 {
				t.Fatalf("sends=%d outcome=%q finished=%d; want %d %q once", len(f.sent), f.result.Status, f.finished, wantSends, wantStatus)
			}
		})
	}
}

func certificateItem(notAfter time.Time) func(*domain.QueuedDelivery) {
	return func(item *domain.QueuedDelivery) {
		item.EventKind, item.CheckStatus = domain.DeliveryEventCertificateExpiry, domain.StatusUp
		item.Certificate = &domain.EdgeCertAlertContent{NotAfter: notAfter, Message: "certificate expires soon", DaysRemaining: 5, Threshold: 7}
	}
}

func capacityItem(item *domain.QueuedDelivery) {
	item.EventKind, item.CheckStatus = domain.DeliveryEventCapacityCondition, domain.StatusUp
	item.Condition = &domain.EdgeConditionAlertContent{Kind: domain.MonitorConditionStorage, State: domain.ConditionStateWarning, PreviousState: domain.ConditionStateOK, Message: "storage is nearly full", ObservedAt: item.StartedAt}
}

func capacityMonitor(kind, setting string, enabled bool) func(*domain.Monitor) {
	return func(m *domain.Monitor) { m.Type, m.Config = kind, map[string]any{setting: enabled} }
}

// Certificate and capacity alerts have their own switch on the monitor, and
// neither incident closes at the moment that switch is turned off.
func TestEdgeDeliveryAlertKindTurnedOff(t *testing.T) {
	expiry := time.Now().UTC().Add(5 * 24 * time.Hour)
	for _, tc := range []struct {
		name   string
		item   func(*domain.QueuedDelivery)
		config func(*domain.Monitor)
		sent   bool
	}{
		{"certificate alerts on", certificateItem(expiry), func(m *domain.Monitor) { m.CertExpiryNotify = true }, true},
		{"certificate alerts off", certificateItem(expiry), func(*domain.Monitor) {}, false},
		{"capacity check on", capacityItem, capacityMonitor("database", "check_storage", true), true},
		{"capacity check off", capacityItem, capacityMonitor("database", "check_storage", false), false},
		{"only the other capacity check on", capacityItem, capacityMonitor("database", "check_session_pool", true), false},
		{"no longer a database monitor", capacityItem, capacityMonitor("http", "check_storage", true), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _, svc := deliveryChangeFixture(t)
			tc.item(&f.item)
			f.apply(4, func(c *domain.EdgeResolvedConfig) { tc.config(c.Assignments[0].Monitor) })
			if _, err := svc.ProcessNext(t.Context(), "probe"); err != nil {
				t.Fatal(err)
			}
			wantSends, wantStatus := 0, domain.DeliveryStatusSuperseded
			if tc.sent {
				wantSends, wantStatus = 1, domain.DeliveryStatusSent
			}
			if len(f.sent) != wantSends || f.result.Status != wantStatus || f.finished != 1 {
				t.Fatalf("sends=%d outcome=%q finished=%d; want %d %q once", len(f.sent), f.result.Status, f.finished, wantSends, wantStatus)
			}
		})
	}
}

// An escalation step names its own channel, so the monitor's channel list says
// nothing about it. Only the policy the monitor uses now can still allow it.
func TestEdgeDeliveryEscalationPolicyChanged(t *testing.T) {
	const policyID, stepChannel = int64(30), int64(9)
	for _, tc := range []struct {
		name string
		edit func(*domain.EdgeResolvedConfig)
		sent bool
	}{
		{"other settings edited", func(c *domain.EdgeResolvedConfig) { c.Assignments[1].Monitor.Description = "edited" }, true},
		{"later step edited", func(c *domain.EdgeResolvedConfig) { c.Policies[policyID].Steps[1].WaitMinutes = 60 }, true},
		{"policy turned off", func(c *domain.EdgeResolvedConfig) { c.Policies[policyID].Enabled = false }, false},
		{"policy taken off the monitor", func(c *domain.EdgeResolvedConfig) { c.Assignments[0].EscalationPolicyID = nil }, false},
		{"policy replaced on the monitor", func(c *domain.EdgeResolvedConfig) {
			other := *c.Policies[policyID]
			other.ID = 31
			c.Policies[other.ID], c.Assignments[0].EscalationPolicyID = &other, &other.ID
		}, false},
		{"step removed", func(c *domain.EdgeResolvedConfig) { c.Policies[policyID].Steps = c.Policies[policyID].Steps[1:] }, false},
		{"channel taken off the step", func(c *domain.EdgeResolvedConfig) { c.Policies[policyID].Steps[0].NotificationIDs = []int64{7} }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _, svc := deliveryChangeFixture(t)
			f.item.NotificationID, f.item.EscalationPolicyID, f.item.EscalationStep = stepChannel, policyID, 1
			f.apply(4, func(c *domain.EdgeResolvedConfig) {
				id := policyID
				c.Assignments[0].EscalationPolicyID = &id
				c.Policies = map[int64]*domain.EscalationPolicy{policyID: {ID: policyID, Enabled: true, Steps: []domain.EscalationStep{
					{StepOrder: 1, WaitMinutes: 5, NotificationIDs: []int64{stepChannel}},
					{StepOrder: 2, WaitMinutes: 5, NotificationIDs: []int64{7, stepChannel}},
				}}}
				tc.edit(c)
			})
			if _, err := svc.ProcessNext(t.Context(), "probe"); err != nil {
				t.Fatal(err)
			}
			wantSends, wantStatus := 0, domain.DeliveryStatusSuperseded
			if tc.sent {
				wantSends, wantStatus = 1, domain.DeliveryStatusSent
			}
			if len(f.sent) != wantSends || f.result.Status != wantStatus || f.finished != 1 {
				t.Fatalf("sends=%d outcome=%q finished=%d; want %d %q once", len(f.sent), f.result.Status, f.finished, wantSends, wantStatus)
			}
		})
	}
}

func TestEdgeDeliveryUnchangedRevisionReadsNoHistory(t *testing.T) {
	f, _, svc := deliveryChangeFixture(t)
	if _, err := svc.ProcessNext(t.Context(), "probe"); err != nil || len(f.sent) != 1 || f.reads != 0 {
		t.Fatalf("sends=%d history reads=%d err=%v", len(f.sent), f.reads, err)
	}
}

func TestEdgeDeliveryHistoryFailureKeepsAlert(t *testing.T) {
	f, _, svc := deliveryChangeFixture(t)
	f.apply(4, nil)
	f.historyErr = errors.New("storage unavailable")
	if _, err := svc.ProcessNext(t.Context(), "probe"); !errors.Is(err, f.historyErr) || f.finished != 0 || len(f.sent) != 0 {
		t.Fatalf("temporary read failure decided the alert: err=%v finished=%d sends=%d", err, f.finished, len(f.sent))
	}
}

// Settings can be applied after an alert was checked but before it is authorized.
func TestEdgeDeliveryConfigAppliedDuringAuthorization(t *testing.T) {
	t.Run("sent once under the new settings", func(t *testing.T) {
		f, _, svc := deliveryChangeFixture(t)
		calls := 0
		f.onAuthorize = func(f *deliveryHistoryFake) error {
			if calls++; calls == 1 {
				f.apply(4, nil)
			}
			return nil
		}
		if _, err := svc.ProcessNext(t.Context(), "probe"); err != nil || len(f.sent) != 1 || f.finished != 1 || f.result.Status != domain.DeliveryStatusSent {
			t.Fatalf("sends=%d finished=%d outcome=%q err=%v", len(f.sent), f.finished, f.result.Status, err)
		}
	})
	t.Run("channel edited", func(t *testing.T) {
		f, _, svc := deliveryChangeFixture(t)
		f.onAuthorize = func(f *deliveryHistoryFake) error {
			f.apply(f.config.Metadata.Revision+1, editChannel(func(n *domain.Notification) { n.Config["url"] = "https://hooks.example.test/b" }))
			return nil
		}
		if _, err := svc.ProcessNext(t.Context(), "probe"); err != nil || len(f.sent) != 0 || f.result.Status != domain.DeliveryStatusSuperseded {
			t.Fatalf("sends=%d outcome=%q err=%v", len(f.sent), f.result.Status, err)
		}
	})
	t.Run("settings that keep changing leave the alert queued", func(t *testing.T) {
		f, _, svc := deliveryChangeFixture(t)
		f.onAuthorize = func(f *deliveryHistoryFake) error { f.apply(f.config.Metadata.Revision+1, nil); return nil }
		if _, err := svc.ProcessNext(t.Context(), "probe"); !errors.Is(err, errDeliveryConfigMoved) || len(f.sent) != 0 || f.finished != 0 {
			t.Fatalf("sends=%d finished=%d err=%v", len(f.sent), f.finished, err)
		}
	})
}

type watchdogHistoryFake struct {
	watchdogDeliveryFake
	history []*domain.EdgeResolvedConfig
	stale   int
}

func (f *watchdogHistoryFake) LoadFrom(_ context.Context, revision int64) (*domain.EdgeResolvedConfig, error) {
	for _, config := range f.history {
		if config.Metadata.Revision >= revision {
			return config, nil
		}
	}
	return nil, ports.ErrNotFound
}

func (f *watchdogHistoryFake) AuthorizeWatchdogDelivery(ctx context.Context, a domain.ProbeWatchdogAuthority, claim domain.DeliveryClaim, config domain.ProbeConfigMetadata, budget time.Duration) (*domain.QueuedDelivery, error) {
	if f.stale > 0 {
		f.stale--
		return nil, ports.ErrStaleLocalState
	}
	return f.watchdogDeliveryFake.AuthorizeWatchdogDelivery(ctx, a, claim, config, budget)
}

func TestProbeWatchdogDeliveryAcrossConfigChange(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status domain.Status
		edit   func(*domain.EdgeResolvedConfig)
		stale  int
		sent   bool
	}{
		{"connection lost, unrelated change", domain.StatusDown, func(*domain.EdgeResolvedConfig) {}, 0, true},
		{"connection back, unrelated change", domain.StatusUp, func(*domain.EdgeResolvedConfig) {}, 0, true},
		{"applied during authorization", domain.StatusUp, func(*domain.EdgeResolvedConfig) {}, 1, true},
		{"channel edited", domain.StatusUp, func(c *domain.EdgeResolvedConfig) {
			c.Channels[1].Notification.Config = map[string]any{"url": "https://changed.example.test"}
		}, 0, false},
		{"channel no longer chosen", domain.StatusUp, func(c *domain.EdgeResolvedConfig) { c.Watchdog.NotificationIDs = nil }, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, authority, before := watchdogSourceFixture(t)
			_, _, _, after := watchdogSourceFixture(t)
			authority.HealthGeneration = 0
			for _, config := range []*domain.EdgeResolvedConfig{before, after} {
				config.Probe = domain.ProbeDisplay{Name: "Bangkok edge"}
				config.Channels[1].Notification.Type = "webhook"
			}
			after.Metadata.Revision = 2
			after.Channels[1] = domain.EdgeResolvedChannel{Notification: after.Channels[1].Notification, Version: 2}
			tc.edit(after)
			f := &watchdogHistoryFake{history: []*domain.EdgeResolvedConfig{before, after}, stale: tc.stale}
			f.config = after
			f.item = domain.QueuedDelivery{DeliveryIntent: domain.DeliveryIntent{DeliveryID: "delivery", ProbeID: authority.ProbeID, NotificationID: 1, NotificationVersion: 1, EventKind: domain.DeliveryEventProbeConnection}, Attempt: 1, LeaseToken: "claim", CheckStatus: tc.status}
			svc, err := NewProbeWatchdogDeliveryService(f, f, f, func(context.Context) (domain.ProbeWatchdogAuthority, error) { return authority, nil }, func(string) (ports.NotificationSender, bool) { return f, true })
			if err != nil {
				t.Fatal(err)
			}
			if err := svc.Process(t.Context(), f.item); err != nil {
				t.Fatal(err)
			}
			if tc.sent != (len(f.sent) == 1) || tc.sent != (f.result.Status == domain.DeliveryStatusSent) || !tc.sent && f.result.Status != domain.DeliveryStatusSuperseded {
				t.Fatalf("sends=%d outcome=%q", len(f.sent), f.result.Status)
			}
		})
	}
}

type configHistoryStoreFake struct {
	cutoverConfigOnlyFake
	snapshot domain.ProtectedProbeConfig
	err      error
}

func (f configHistoryStoreFake) ReadConfigFrom(context.Context, int64) (domain.ProtectedProbeConfig, error) {
	return f.snapshot, f.err
}

func TestEdgeConfigServiceLoadFrom(t *testing.T) {
	metadata := domain.ProbeConfigMetadata{ProbeConfigTarget: domain.ProbeConfigTarget{HubID: "hub", ProbeID: "probe"}, Revision: 4}
	resolved := &domain.EdgeResolvedConfig{Metadata: metadata}
	snapshot := domain.ProtectedProbeConfig{ProbeConfigMetadata: metadata, KeyConfirmation: cutoverProtectorFake{}.KeyHash("hub")}
	service := func(store ports.EdgeConfigRepository, config *domain.EdgeResolvedConfig) *EdgeConfigService {
		return &EdgeConfigService{store: store, decoder: cutoverDecoderFake{config}, protector: cutoverProtectorFake{}}
	}
	if got, err := service(configHistoryStoreFake{snapshot: snapshot}, resolved).LoadFrom(t.Context(), 4); err != nil || !reflect.DeepEqual(got, resolved) {
		t.Fatalf("retained configuration: %+v %v", got, err)
	}
	foreign := snapshot
	foreign.KeyConfirmation = "foreign"
	if _, err := service(configHistoryStoreFake{snapshot: foreign}, resolved).LoadFrom(t.Context(), 4); !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("foreign key accepted: %v", err)
	}
	other := *resolved
	other.Metadata.Revision++
	if _, err := service(configHistoryStoreFake{snapshot: snapshot}, &other).LoadFrom(t.Context(), 4); !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("mismatched document accepted: %v", err)
	}
	failed := errors.New("storage unavailable")
	if _, err := service(configHistoryStoreFake{err: failed}, resolved).LoadFrom(t.Context(), 4); !errors.Is(err, failed) {
		t.Fatalf("storage failure hidden: %v", err)
	}
	if _, err := service(cutoverConfigOnlyFake{}, resolved).LoadFrom(t.Context(), 4); !errors.Is(err, ports.ErrNotFound) {
		t.Fatalf("store without history: %v", err)
	}
}
