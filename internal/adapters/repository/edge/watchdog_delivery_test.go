package edge

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

// A failed alert was at least tried. If the cleanup forgot that, it would look as if all
// alerts had been dropped, and each cleanup would raise the alert again for all channels.
func TestEdgeWatchdogCleanupKeepsOutcomes(t *testing.T) {
	s, _, a := watchdogFixture(t)
	s.retention = RetentionPolicy{MaxBytes: 1 << 20, MaxAge: time.Hour}
	r := watchdogOpening()
	second := r.DeliveryIntents[0]
	second.DeliveryID, second.NotificationID = "e4c93199-1731-4c64-9345-c6eebf9babd3", second.NotificationID+1
	r.DeliveryIntents = append(r.DeliveryIntents, second)
	if _, err := s.CommitWatchdog(t.Context(), a, r); err != nil {
		t.Fatal(err)
	}
	for id, status := range map[string]string{r.DeliveryIntents[0].DeliveryID: domain.DeliveryStatusFailed, second.DeliveryID: domain.DeliveryStatusSuperseded} {
		if _, err := s.db.ExecContext(t.Context(), "UPDATE edge_delivery_outbox SET status = ?, attempt = 1, outcome_at = available_at WHERE delivery_id = ?", status, id); err != nil {
			t.Fatal(err)
		}
	}
	for _, days := range []int{0, 8, 16} {
		if err := s.SweepRetention(t.Context(), time.Now().UTC().AddDate(0, 0, days)); err != nil {
			t.Fatal(err)
		}
		state, err := s.ReadWatchdog(t.Context(), a)
		if err != nil || !slices.Equal(state.DroppedChannels, []int64{second.NotificationID}) || state.NobodyTold {
			t.Fatalf("after %d days: %+v %v", days, state, err)
		}
	}
	// Nobody needs them after the incident.
	if _, err := s.db.ExecContext(t.Context(), "UPDATE edge_alerts SET status = ?, resolved_at = started_at", domain.AlertStatusResolved); err != nil {
		t.Fatal(err)
	}
	if err := s.SweepRetention(t.Context(), time.Now().UTC().AddDate(0, 0, 16)); err != nil {
		t.Fatal(err)
	}
	if left, err := s.db.NewSelect().Table("edge_delivery_outbox").Count(t.Context()); err != nil || left != 0 {
		t.Fatalf("%d alerts of an ended incident are left: %v", left, err)
	}
}

// A dropped alert reached nobody, so the source must know its channel.
func TestEdgeWatchdogDroppedChannels(t *testing.T) {
	s, _, a := watchdogFixture(t)
	r := watchdogOpening()
	second := r.DeliveryIntents[0]
	second.DeliveryID, second.NotificationID = "e4c93199-1731-4c64-9345-c6eebf9babd3", second.NotificationID+1
	r.DeliveryIntents = append(r.DeliveryIntents, second)
	state, err := s.CommitWatchdog(t.Context(), a, r)
	if err != nil || state.DroppedChannels != nil || state.NobodyTold {
		t.Fatalf("waiting alerts count as dropped: %+v %v", state, err)
	}
	items, err := s.ClaimDeliveries(t.Context(), a.ProbeID, time.Now().UTC(), time.Minute, 2)
	if err != nil || len(items) != 2 {
		t.Fatalf("claim: %+v %v", items, err)
	}
	dropped := make([]int64, 0, len(items))
	for _, item := range items {
		claim := domain.DeliveryClaim{ProbeID: item.ProbeID, DeliveryID: item.DeliveryID, Attempt: item.Attempt, LeaseToken: item.LeaseToken}
		if err := s.FinishDelivery(t.Context(), claim, domain.DeliveryResult{Status: domain.DeliveryStatusSuperseded, At: time.Now().UTC()}); err != nil {
			t.Fatal(err)
		}
		dropped = append(dropped, item.NotificationID)
		slices.Sort(dropped)
		state, err = s.ReadWatchdog(t.Context(), a)
		slices.Sort(state.DroppedChannels)
		if err != nil || !slices.Equal(state.DroppedChannels, dropped) || state.NobodyTold != (len(dropped) == len(items)) {
			t.Fatalf("dropped channels: %+v %v, want %v", state, err, dropped)
		}
	}
	ack, at := *state.Incident, time.Now().UTC().Truncate(time.Microsecond)
	ack.Status, ack.TransitionVersion, ack.AckedAt, ack.AckCommandID, ack.AckActorDisplayName = domain.AlertStatusAcked, 2, &at, "44444444-4444-4444-8444-444444444444", "Operator"
	r.ExpectedVersion, r.Incident, r.DeliveryIntents = state.Version, &ack, nil
	if state, err = s.CommitWatchdog(t.Context(), a, r); err != nil || state.DroppedChannels != nil || state.NobodyTold {
		t.Fatalf("an acknowledged alert is due again: %+v %v", state, err)
	}
}

func TestEdgeWatchdogSendAuthorization(t *testing.T) {
	s, _, a := watchdogFixture(t)
	ctx := t.Context()
	r := watchdogOpening()
	state, err := s.CommitWatchdog(ctx, a, r)
	if err != nil {
		t.Fatal(err)
	}
	a.HealthGeneration = 0
	active, err := s.ReadActiveConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	meta := active.Snapshot.ProbeConfigMetadata
	items, err := s.ClaimDeliveries(ctx, a.ProbeID, time.Now().UTC(), time.Minute, 1)
	if err != nil || len(items) != 1 {
		t.Fatal("claim", err)
	}
	item := items[0]
	claim := domain.DeliveryClaim{ProbeID: item.ProbeID, DeliveryID: item.DeliveryID, Attempt: item.Attempt, LeaseToken: item.LeaseToken}
	if got, err := s.AuthorizeWatchdogDelivery(ctx, a, claim, meta, 10*time.Second); err != nil || got == nil || got.SourceAlertID != item.SourceAlertID {
		t.Fatal("valid send rejected", err)
	}
	bad := claim
	bad.LeaseToken = "old"
	if _, err := s.AuthorizeWatchdogDelivery(ctx, a, bad, meta, 10*time.Second); !errors.Is(err, ports.ErrConflict) {
		t.Fatal("stale claim authorized", err)
	}
	old := meta
	old.Revision++
	if got, err := s.AuthorizeWatchdogDelivery(ctx, a, claim, old, 10*time.Second); !errors.Is(err, ports.ErrStaleLocalState) || got != nil {
		t.Fatal("config change authorized stale I/O", err)
	}
	if _, err := s.db.ExecContext(ctx, "UPDATE edge_delivery_outbox SET lease_until=? WHERE delivery_id=?", time.Now().UTC().Add(5*time.Second).UnixMicro(), claim.DeliveryID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AuthorizeWatchdogDelivery(ctx, a, claim, meta, 10*time.Second); !errors.Is(err, ports.ErrConflict) {
		t.Fatal("claim did not cover I/O", err)
	}
	if _, err := s.db.ExecContext(ctx, "UPDATE edge_delivery_outbox SET lease_until=? WHERE delivery_id=?", time.Now().UTC().Add(time.Minute).UnixMicro(), claim.DeliveryID); err != nil {
		t.Fatal(err)
	}
	ack := *state.Incident
	at := time.Now().UTC().Truncate(time.Microsecond)
	ack.Status, ack.TransitionVersion, ack.AckedAt, ack.AckCommandID, ack.AckActorDisplayName = domain.AlertStatusAcked, 2, &at, "44444444-4444-4444-8444-444444444444", "Operator"
	r.ExpectedVersion, r.Incident, r.DeliveryIntents = state.Version, &ack, nil
	state, err = s.CommitWatchdog(ctx, a, r)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := s.AuthorizeWatchdogDelivery(ctx, a, claim, meta, 10*time.Second); err != nil || got != nil {
		t.Fatal("ACK did not suppress DOWN", err)
	}
	up := *state.Incident
	up.Status, up.TransitionVersion, up.ResolvedAt = domain.AlertStatusResolved, 3, &at
	r.ExpectedVersion, r.Status, r.Checkpoint, r.Incident, r.At = state.Version, domain.ProbeWatchdogHealthy, domain.ProbeWatchdogCheckpoint{Armed: true}, &up, at
	intent := item.DeliveryIntent
	intent.DeliveryID = "55555555-5555-4555-8555-555555555555"
	intent.SourceTransitionVersion = 3
	intent.AvailableAt = at
	r.DeliveryIntents = []domain.DeliveryIntent{intent}
	if _, err := s.CommitWatchdog(ctx, a, r); err != nil {
		t.Fatal(err)
	}
	items, err = s.ClaimDeliveries(ctx, a.ProbeID, time.Now().UTC(), time.Minute, 1)
	if err != nil || len(items) != 1 {
		t.Fatal("recovery claim", err)
	}
	item = items[0]
	claim = domain.DeliveryClaim{ProbeID: item.ProbeID, DeliveryID: item.DeliveryID, Attempt: item.Attempt, LeaseToken: item.LeaseToken}
	if got, err := s.AuthorizeWatchdogDelivery(ctx, a, claim, meta, 10*time.Second); err != nil || got == nil || got.CheckStatus != domain.StatusUp {
		t.Fatal("ACK suppressed recovery", err)
	}
}

// A later configuration alone does not make a queued connection alert obsolete.
// The service compares its channel; storage fences the exact current graph.
func TestEdgeWatchdogSendAuthorizationAfterConfigChange(t *testing.T) {
	s, _, a := watchdogFixture(t)
	ctx := t.Context()
	if _, err := s.CommitWatchdog(ctx, a, watchdogOpening()); err != nil {
		t.Fatal(err)
	}
	a.HealthGeneration = 0
	before, err := s.ReadActiveConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	next := protectedConfig(t, 2)
	if err := s.ActivateConfig(ctx, next); err != nil {
		t.Fatal(err)
	}
	items, err := s.ClaimDeliveries(ctx, a.ProbeID, time.Now().UTC(), time.Minute, 1)
	if err != nil || len(items) != 1 {
		t.Fatal("claim", err)
	}
	claim := domain.DeliveryClaim{ProbeID: items[0].ProbeID, DeliveryID: items[0].DeliveryID, Attempt: items[0].Attempt, LeaseToken: items[0].LeaseToken}
	if got, err := s.AuthorizeWatchdogDelivery(ctx, a, claim, before.Snapshot.ProbeConfigMetadata, 10*time.Second); !errors.Is(err, ports.ErrStaleLocalState) || got != nil {
		t.Fatal("replaced graph authorized I/O", err)
	}
	if got, err := s.AuthorizeWatchdogDelivery(ctx, a, claim, next.Snapshot.ProbeConfigMetadata, 10*time.Second); err != nil || got == nil || got.NotificationVersion != 1 || got.ConfigRevision != 1 {
		t.Fatal("config change retired queued watchdog alert", err)
	}
}
