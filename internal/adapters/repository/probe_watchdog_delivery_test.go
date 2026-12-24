package repository_test

import (
	"context"
	"errors"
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

type hubWatchdogSender struct{ alerts []domain.AlertContext }

func (*hubWatchdogSender) Type() string                  { return "webhook" }
func (*hubWatchdogSender) Validate(map[string]any) error { return nil }
func (s *hubWatchdogSender) Send(_ context.Context, _ map[string]any, alert domain.AlertContext) error {
	s.alerts = append(s.alerts, alert)
	return nil
}

// TestHubWatchdogAlertAcrossConfigChange covers the hub's own alerts about a
// probe's connection: a settings change the probe applies while one is waiting
// retires it only when that alert's channel changed.
func TestHubWatchdogAlertAcrossConfigChange(t *testing.T) {
	const original, edited = `{"url":"https://example.test/hook","token":"private-sync-fixture"}`, `{"url":"https://example.test/edited"}`
	for _, engine := range []string{"sqlite", "mariadb"} {
		t.Run(engine, func(t *testing.T) {
			for _, scenario := range []string{"UnrelatedEdit", "RevisionNeverApplied", "PreparedOnly", "ChannelEdited", "ChannelEditedAndRestored"} {
				t.Run(scenario, func(t *testing.T) {
					h := newHubWatchdogFixture(t, engine)
					ctx := t.Context()
					settings := domain.DefaultProbeWatchdogSettings()
					settings.Enabled, settings.NotificationIDs = true, []int64{h.channel}
					if _, err := repository.NewProbeWatchdogSettingsStore(h.f.db).Replace(ctx, h.authority.ProbeID, 0, settings); err != nil {
						t.Fatal(err)
					}
					prepare := func() domain.ProbeConfigMetadata {
						t.Helper()
						next, err := h.syncer.RefreshRemote(ctx, domain.ProbeConfigTarget{HubID: h.authority.HubID, ProbeID: h.authority.ProbeID}, h.at)
						if err != nil {
							t.Fatal(err)
						}
						return next
					}
					apply := func() int64 {
						t.Helper()
						next := prepare()
						lease := domain.ProbeConnectorLease{ProbeID: h.authority.ProbeID, OwnerID: h.authority.RuntimeOwner.OwnerID, Generation: h.authority.HealthGeneration}
						if err := h.syncer.RecordRemoteApplied(ctx, lease, domain.ProbeActiveConfig{ProbeConfigTarget: next.ProbeConfigTarget, Revision: next.Revision, SHA256: next.SHA256, AppliedAt: h.at, AssignmentCount: 1}); err != nil {
							t.Fatal(err)
						}
						return next.Revision
					}
					edit := func(query string, args ...any) {
						t.Helper()
						if _, err := h.f.db.ExecContext(ctx, query, args...); err != nil {
							t.Fatal(err)
						}
					}
					origin := apply()
					opening := h.opening()
					opening.ConfigRevision, opening.Incident.ConfigRevision, opening.DeliveryIntents[0].NotificationVersion = origin, origin, origin
					if _, err := h.store.CommitWatchdog(ctx, h.authority, opening); err != nil {
						t.Fatal(err)
					}
					current := origin
					switch scenario {
					case "UnrelatedEdit":
						edit("UPDATE monitors SET description=? WHERE id=?", "edited", h.monitor)
						current = apply()
					case "RevisionNeverApplied":
						edit("UPDATE notifications SET config=? WHERE id=?", edited, h.channel)
						prepare()
						edit("UPDATE notifications SET config=? WHERE id=?", original, h.channel)
						current = apply()
						if current != origin+2 {
							t.Fatalf("fixture skipped no revision: %d then %d", origin, current)
						}
					case "PreparedOnly":
						edit("UPDATE notifications SET config=? WHERE id=?", edited, h.channel)
						prepare()
					case "ChannelEdited":
						edit("UPDATE notifications SET config=? WHERE id=?", edited, h.channel)
						current = apply()
					case "ChannelEditedAndRestored":
						edit("UPDATE notifications SET config=? WHERE id=?", edited, h.channel)
						apply()
						edit("UPDATE notifications SET config=? WHERE id=?", original, h.channel)
						current = apply()
					}
					if (current > origin) == (scenario == "PreparedOnly") {
						t.Fatalf("fixture applied revision %d after %d", current, origin)
					}
					authority := h.authority
					authority.HealthGeneration = 0
					outbox, sender := repository.NewRegionalCommitStore(h.f.db), &hubWatchdogSender{}
					reader := repository.NewProbeWatchdogConfigReader(h.store, authority, probe.NewHubConfigDecoder(checker.Get, notifier.Get))
					delivery, err := services.NewProbeWatchdogDeliveryService(outbox, reader, h.store, func(context.Context) (domain.ProbeWatchdogAuthority, error) { return authority, nil }, func(string) (ports.NotificationSender, bool) { return sender, true })
					if err != nil {
						t.Fatal(err)
					}
					items, err := outbox.ClaimDeliveries(ctx, authority.ProbeID, time.Now().UTC(), time.Minute, 1)
					if err != nil || len(items) != 1 {
						t.Fatalf("claim: %v %+v", err, items)
					}
					if err := delivery.Process(ctx, items[0]); err != nil {
						t.Fatal(err)
					}
					want, sends := domain.DeliveryStatusSent, 1
					if strings.HasPrefix(scenario, "ChannelEdited") {
						want, sends = domain.DeliveryStatusSuperseded, 0
					}
					stored, err := outbox.GetDeliveryIntent(ctx, authority.ProbeID, items[0].DeliveryID)
					if err != nil || stored.Status != want || len(sender.alerts) != sends {
						t.Fatalf("outcome %+v sends=%d err=%v; want %s sends=%d", stored, len(sender.alerts), err, want, sends)
					}
					if stored.NotificationVersion != origin || stored.ConfigRevision != origin {
						t.Fatalf("alert identity was rewritten: %+v", stored)
					}
					if _, err := reader.LoadFrom(ctx, current+1); !errors.Is(err, ports.ErrNotFound) {
						t.Fatalf("future configuration: %v", err)
					}
				})
			}
		})
	}
}
