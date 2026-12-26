package repository_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/checker"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/notifier"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/probe"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

func TestHubWatchdogSendAuthorization(t *testing.T) {
	for _, engine := range []string{"sqlite", "mariadb"} {
		t.Run(engine, func(t *testing.T) {
			h := newHubWatchdogFixture(t, engine)
			ctx := t.Context()
			r := h.opening()
			state, err := h.store.CommitWatchdog(ctx, h.authority, r)
			if err != nil {
				t.Fatal(err)
			}
			outbox := repository.NewRegionalCommitStore(h.f.db)
			items, err := outbox.ClaimDeliveries(ctx, h.authority.ProbeID, time.Now().UTC().Add(time.Hour), time.Minute, 1)
			if err != nil || len(items) != 1 {
				t.Fatal("claim", err)
			}
			item := items[0]
			claim := domain.DeliveryClaim{ProbeID: item.ProbeID, DeliveryID: item.DeliveryID, Attempt: item.Attempt, LeaseToken: item.LeaseToken}
			snapshot, err := repository.NewProbeConfigStore(h.f.db).Latest(ctx, item.ProbeID)
			if err != nil {
				t.Fatal(err)
			}
			meta := snapshot.ProbeConfigMetadata
			a := h.authority
			a.HealthGeneration = 0
			if got, err := h.store.AuthorizeWatchdogDelivery(ctx, a, claim, meta, 10*time.Second); err != nil || got == nil || got.SourceAlertID != item.SourceAlertID {
				t.Fatal("valid send rejected", err)
			}
			if reclaimed, err := outbox.ClaimDeliveries(ctx, a.ProbeID, time.Now().UTC().Add(2*time.Hour), time.Minute, 1); err != nil || len(reclaimed) != 0 {
				t.Fatal("caller clock reclaimed live DB lease", err)
			}
			for _, mutate := range []func(*domain.ProbeWatchdogAuthority, *domain.DeliveryClaim){
				func(a *domain.ProbeWatchdogAuthority, _ *domain.DeliveryClaim) { a.RuntimeOwner.Epoch++ },
				func(a *domain.ProbeWatchdogAuthority, _ *domain.DeliveryClaim) { a.StreamID = a.ProbeID },
				func(_ *domain.ProbeWatchdogAuthority, c *domain.DeliveryClaim) { c.LeaseToken = "stale" },
				func(_ *domain.ProbeWatchdogAuthority, c *domain.DeliveryClaim) { c.Attempt++ },
			} {
				aa, cc := a, claim
				mutate(&aa, &cc)
				if _, err := h.store.AuthorizeWatchdogDelivery(ctx, aa, cc, meta, 10*time.Second); !errors.Is(err, ports.ErrConflict) {
					t.Fatal("stale authority authorized provider", err)
				}
			}
			bad := meta
			bad.SHA256 = strings.Repeat("f", 64)
			if got, err := h.store.AuthorizeWatchdogDelivery(ctx, a, claim, bad, 10*time.Second); !errors.Is(err, ports.ErrStaleLocalState) || got != nil {
				t.Fatal("different applied hash allowed", err)
			}
			if _, err := h.f.db.ExecContext(ctx, "UPDATE probe_runtime_owners SET lease_until=? WHERE probe_id=?", time.Now().UTC().Add(5*time.Second).Unix(), a.ProbeID); err != nil {
				t.Fatal(err)
			}
			if _, err := h.store.AuthorizeWatchdogDelivery(ctx, a, claim, meta, 10*time.Second); !errors.Is(err, ports.ErrConflict) {
				t.Fatal("parent did not cover I/O budget", err)
			}
			if _, err := h.f.db.ExecContext(ctx, "UPDATE probe_runtime_owners SET lease_until=? WHERE probe_id=?", time.Now().UTC().Add(time.Minute).Unix(), a.ProbeID); err != nil {
				t.Fatal(err)
			}
			if _, err := h.f.db.ExecContext(ctx, "UPDATE probe_delivery_intents SET lease_until=? WHERE delivery_id=?", time.Now().UTC().Add(5*time.Second), claim.DeliveryID); err != nil {
				t.Fatal(err)
			}
			if _, err := h.store.AuthorizeWatchdogDelivery(ctx, a, claim, meta, 10*time.Second); !errors.Is(err, ports.ErrConflict) {
				t.Fatal("claim did not cover I/O budget", err)
			}
			if _, err := h.f.db.ExecContext(ctx, "UPDATE probe_delivery_intents SET lease_until=? WHERE delivery_id=?", time.Now().UTC().Add(time.Minute), claim.DeliveryID); err != nil {
				t.Fatal(err)
			}
			ack := *state.Incident
			at := time.Now().UTC().Truncate(time.Microsecond)
			ack.Status, ack.TransitionVersion, ack.AckedAt, ack.AckCommandID, ack.AckActorDisplayName = domain.AlertStatusAcked, 2, &at, "44444444-4444-4444-8444-444444444444", "Operator"
			r.ExpectedVersion, r.Incident, r.DeliveryIntents = state.Version, &ack, nil
			state, err = h.store.CommitWatchdog(ctx, a, r)
			if err != nil {
				t.Fatal(err)
			}
			if got, err := h.store.AuthorizeWatchdogDelivery(ctx, a, claim, meta, 10*time.Second); err != nil || got != nil {
				t.Fatal("ACK did not suppress DOWN", err)
			}
			up := *state.Incident
			up.Status, up.TransitionVersion, up.ResolvedAt = domain.AlertStatusResolved, 3, &at
			r.ExpectedVersion, r.Status, r.Checkpoint, r.Incident, r.At = state.Version, domain.ProbeWatchdogHealthy, domain.ProbeWatchdogCheckpoint{Armed: true}, &up, at
			intent := item.DeliveryIntent
			intent.DeliveryID = "55555555-5555-4555-8555-555555555555"
			intent.SourceTransitionVersion = 3
			intent.AvailableAt = at.Add(-time.Second)
			r.DeliveryIntents = []domain.DeliveryIntent{intent}
			if _, err := h.store.CommitWatchdog(ctx, a, r); err != nil {
				t.Fatal(err)
			}
			items, err = outbox.ClaimDeliveries(ctx, a.ProbeID, time.Now().UTC(), time.Minute, 1)
			if err != nil || len(items) != 1 {
				t.Fatal("recovery claim", err)
			}
			item = items[0]
			claim = domain.DeliveryClaim{ProbeID: item.ProbeID, DeliveryID: item.DeliveryID, Attempt: item.Attempt, LeaseToken: item.LeaseToken}
			if got, err := h.store.AuthorizeWatchdogDelivery(ctx, a, claim, meta, 10*time.Second); err != nil || got == nil || got.CheckStatus != domain.StatusUp || got.SourceTransitionVersion != 3 {
				t.Fatal("ACK suppressed recovery", err)
			}
			if err := outbox.FinishDelivery(ctx, claim, domain.DeliveryResult{Status: domain.DeliveryStatusSent, At: time.Now().UTC().Add(-time.Minute)}); err != nil {
				t.Fatal("source clock used as claim authority", err)
			}
		})
	}
}

// hubWatchdogSender keeps the address of every alert that it sent.
type hubWatchdogSender struct{ sent []string }

func (*hubWatchdogSender) Type() string                  { return "webhook" }
func (*hubWatchdogSender) Validate(map[string]any) error { return nil }
func (s *hubWatchdogSender) Send(_ context.Context, config map[string]any, _ domain.AlertContext) error {
	url, _ := config["url"].(string)
	s.sent = append(s.sent, url)
	return nil
}

// lostProbe is a probe that the hub cannot reach, so it confirms no settings anymore. The
// hub still prepares new settings for it.
type lostProbe struct {
	hubWatchdogFixture
	source   *services.ProbeWatchdogSource
	configs  *repository.ProbeWatchdogConfigReader
	outbox   *repository.RegionalCommitStore
	delivery *services.ProbeWatchdogDeliveryService
	sender   *hubWatchdogSender
	settings domain.ProbeWatchdogSettings
	start    time.Time
}

func newLostProbe(t *testing.T, engine string) *lostProbe {
	t.Helper()
	p := &lostProbe{hubWatchdogFixture: newHubWatchdogFixture(t, engine), sender: &hubWatchdogSender{}, settings: domain.DefaultProbeWatchdogSettings(), start: time.Now().UTC().Add(-time.Hour)}
	p.authority.HealthGeneration = 0
	p.outbox = repository.NewRegionalCommitStore(p.f.db)
	p.configs = repository.NewProbeWatchdogConfigReader(p.store, p.authority, probe.NewHubConfigDecoder(checker.Get, notifier.Get))
	var err error
	if p.source, err = services.NewProbeWatchdogSource(p.store, "probe"); err != nil {
		t.Fatal(err)
	}
	p.delivery, err = services.NewProbeWatchdogDeliveryService(p.outbox, p.configs, p.store, func(context.Context) (domain.ProbeWatchdogAuthority, error) { return p.authority, nil }, func(string) (ports.NotificationSender, bool) { return p.sender, true })
	if err != nil {
		t.Fatal(err)
	}
	p.change(t, func(s *domain.ProbeWatchdogSettings) { s.Enabled, s.NotificationIDs = true, []int64{p.channel} })
	return p
}

func (p *lostProbe) prepare(t *testing.T) {
	t.Helper()
	if _, err := p.syncer.RefreshRemote(t.Context(), domain.ProbeConfigTarget{HubID: p.authority.HubID, ProbeID: p.authority.ProbeID}, p.at); err != nil {
		t.Fatal(err)
	}
}

// change saves new settings of the connection alert.
func (p *lostProbe) change(t *testing.T, change func(*domain.ProbeWatchdogSettings)) {
	t.Helper()
	change(&p.settings)
	saved, err := repository.NewProbeWatchdogSettingsStore(p.f.db).Replace(t.Context(), p.authority.ProbeID, p.settings.Revision, p.settings)
	if err != nil {
		t.Fatal(err)
	}
	p.settings = saved
	p.prepare(t)
}

func (p *lostProbe) edit(t *testing.T, query string, args ...any) {
	t.Helper()
	if _, err := p.f.db.ExecContext(t.Context(), query, args...); err != nil {
		t.Fatal(err)
	}
}

func (p *lostProbe) setURL(t *testing.T, url string) {
	t.Helper()
	p.edit(t, "UPDATE notifications SET config=? WHERE id=?", `{"url":"`+url+`"}`, p.channel)
	p.prepare(t)
}

func (p *lostProbe) turn(t *testing.T, on bool) {
	t.Helper()
	p.edit(t, "UPDATE notifications SET active=? WHERE id=?", on, p.channel)
	p.prepare(t)
}

// step evaluates the connection alert some seconds after the hub started to watch.
func (p *lostProbe) step(t *testing.T, seconds int) domain.ProbeWatchdogState {
	t.Helper()
	config, err := p.configs.Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	elapsed := time.Duration(seconds) * time.Second
	state, err := p.source.Step(t.Context(), p.authority, config, services.ProbeWatchdogInput{Elapsed: elapsed, At: p.start.Add(elapsed)})
	if err != nil {
		t.Fatal(err)
	}
	return state
}

// told sends everything that waits and checks who got it.
func (p *lostProbe) told(t *testing.T, want ...string) {
	t.Helper()
	p.sender.sent = nil
	for {
		items, err := p.outbox.ClaimDeliveries(t.Context(), p.authority.ProbeID, time.Now().UTC(), time.Minute, 1)
		if err != nil {
			t.Fatal(err)
		}
		if len(items) == 0 {
			break
		}
		if err := p.delivery.Process(t.Context(), items[0]); err != nil {
			t.Fatal(err)
		}
	}
	if !slices.Equal(p.sender.sent, want) {
		t.Fatalf("told %q; want %q", p.sender.sent, want)
	}
}

// Somebody can save settings while a probe is offline. The hub's own alert about it must
// not wait until the probe confirms them.
func TestHubWatchdogUsesNewSettingsOfALostProbe(t *testing.T) {
	const original, edited = "https://example.test/hook", "https://example.test/edited"
	for _, engine := range []string{"sqlite", "mariadb"} {
		for _, tc := range []struct {
			name string
			run  func(t *testing.T, p *lostProbe)
		}{
			{"channel turned on", func(t *testing.T, p *lostProbe) {
				p.turn(t, false)
				p.step(t, 90)
				p.told(t)
				p.turn(t, true)
				p.step(t, 95)
				p.told(t, original)
				p.step(t, 100)
				p.told(t)
			}},
			{"channel turned off", func(t *testing.T, p *lostProbe) {
				p.change(t, func(s *domain.ProbeWatchdogSettings) { s.ResendInterval = 1 })
				p.step(t, 90)
				p.told(t, original)
				p.turn(t, false)
				p.step(t, 200)
				p.told(t)
				p.turn(t, true)
				p.step(t, 205)
				p.told(t, original)
			}},
			{"other settings saved", func(t *testing.T, p *lostProbe) {
				queued := p.step(t, 90).ConfigRevision
				p.edit(t, "UPDATE monitors SET description=? WHERE id=?", "edited", p.monitor)
				p.prepare(t)
				p.told(t, original)
				if config, err := p.configs.Load(t.Context()); err != nil || config.Metadata.Revision <= queued {
					t.Fatalf("nothing was prepared: %v", err)
				}
				var alerts, asQueued int
				if err := p.f.db.NewRaw("SELECT COUNT(*), SUM(notification_version = ? AND config_revision = ?) FROM probe_delivery_intents", queued, queued).Scan(t.Context(), &alerts, &asQueued); err != nil || alerts != 1 || asQueued != 1 {
					t.Fatalf("alert identity was rewritten: %d of %d, %v", asQueued, alerts, err)
				}
				p.step(t, 95)
				p.told(t)
			}},
			{"channel edited while the alert waits", func(t *testing.T, p *lostProbe) {
				p.step(t, 90)
				p.setURL(t, edited)
				p.told(t)
				p.step(t, 95)
				p.told(t, edited)
				p.step(t, 100)
				p.told(t)
			}},
			{"channel edited and changed back", func(t *testing.T, p *lostProbe) {
				p.step(t, 90)
				p.setURL(t, edited)
				p.setURL(t, original)
				p.told(t)
				p.step(t, 95)
				p.told(t, original)
			}},
			{"channel edited but not prepared", func(t *testing.T, p *lostProbe) {
				p.step(t, 90)
				p.edit(t, "UPDATE notifications SET config=? WHERE id=?", `{"url":"`+edited+`"}`, p.channel)
				p.told(t, original)
			}},
			{"channel edited during the evaluation", func(t *testing.T, p *lostProbe) {
				older, err := p.configs.Load(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				p.setURL(t, edited)
				input := services.ProbeWatchdogInput{Elapsed: 90 * time.Second, At: p.start.Add(90 * time.Second)}
				if state, err := p.source.Step(t.Context(), p.authority, older, input); !errors.Is(err, ports.ErrConflict) {
					t.Fatalf("outdated settings were used: %+v %v", state, err)
				}
				p.step(t, 90)
				p.told(t, edited)
			}},
			{"channel replaced while the alert waits", func(t *testing.T, p *lostProbe) {
				p.step(t, 90)
				other := p.f.notification(t, p.f.user(t))
				p.edit(t, "UPDATE notifications SET config=? WHERE id=?", `{"url":"`+edited+`"}`, other)
				p.change(t, func(s *domain.ProbeWatchdogSettings) { s.NotificationIDs = []int64{other} })
				p.told(t)
				p.step(t, 95)
				p.told(t, edited)
				p.step(t, 100)
				p.told(t)
			}},
			{"one of two channels edited while the alerts wait", func(t *testing.T, p *lostProbe) {
				other := p.f.notification(t, p.f.user(t))
				p.change(t, func(s *domain.ProbeWatchdogSettings) { s.NotificationIDs = append(s.NotificationIDs, other) })
				p.step(t, 90)
				p.edit(t, "UPDATE notifications SET config=? WHERE id=?", `{"url":"`+edited+`"}`, other)
				p.prepare(t)
				p.told(t, original)
				p.step(t, 95)
				p.told(t, edited)
				p.step(t, 100)
				p.told(t)
			}},
			{"alert switched off", func(t *testing.T, p *lostProbe) {
				p.step(t, 90)
				p.change(t, func(s *domain.ProbeWatchdogSettings) { s.Enabled = false })
				if state := p.step(t, 95); state.Incident.Status != domain.AlertStatusResolved {
					t.Fatalf("the alert is still open: %+v", state.Incident)
				}
				p.told(t)
			}},
		} {
			t.Run(engine+"/"+tc.name, func(t *testing.T) {
				p := newLostProbe(t, engine)
				if state := p.step(t, 0); state.Incident != nil {
					t.Fatalf("lost at once: %+v", state.Incident)
				}
				tc.run(t, p)
				config, err := p.configs.Load(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				if _, err := p.configs.LoadFrom(t.Context(), config.Metadata.Revision+1); !errors.Is(err, ports.ErrNotFound) {
					t.Fatalf("future configuration: %v", err)
				}
			})
		}
	}
}
