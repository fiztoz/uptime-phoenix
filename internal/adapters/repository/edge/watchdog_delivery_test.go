package edge

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

// A probe can lose its hub for longer than it keeps old alerts. After the clean-up it must
// still know which channels were told, or it would tell them again.
func TestEdgeWatchdogCleanupKeepsOutcomes(t *testing.T) {
	const one, two, sent, failed, dropped = 10, 11, domain.DeliveryStatusSent, domain.DeliveryStatusFailed, domain.DeliveryStatusSuperseded
	type alert struct {
		channel int64
		status  string
	}
	for _, tc := range []struct {
		name    string
		alerts  []alert // The oldest first.
		dropped []int64
		left    int
	}{
		{"sent and failed", []alert{{one, sent}, {two, failed}}, nil, 2},
		{"failed and dropped", []alert{{one, failed}, {two, dropped}}, []int64{two}, 2},
		{"dropped, then sent", []alert{{one, dropped}, {one, sent}}, nil, 2},
		{"sent, then a dropped reminder", []alert{{one, sent}, {one, dropped}}, nil, 2},
		{"failed, then a dropped reminder", []alert{{one, failed}, {one, dropped}}, nil, 2},
		{"dropped twice", []alert{{one, dropped}, {one, dropped}}, []int64{one}, 1},
		{"sent twice", []alert{{one, sent}, {one, sent}, {two, dropped}}, []int64{two}, 2},
	} {
		for _, order := range []string{"012", "210"} { // The IDs are random, so their order means nothing.
			t.Run(tc.name+"/"+order, func(t *testing.T) {
				s, _, a := watchdogFixture(t)
				s.retention = RetentionPolicy{MaxBytes: 1 << 20, MaxAge: time.Hour}
				r := watchdogOpening()
				for n, alert := range tc.alerts {
					intent := &r.DeliveryIntents[0]
					intent.DeliveryID, intent.NotificationID = "f3d93199-1731-4c64-9345-c6eebf9babd"+order[n:n+1], alert.channel
					state, err := s.CommitWatchdog(t.Context(), a, r)
					if err != nil {
						t.Fatal(err)
					}
					if _, err := s.db.ExecContext(t.Context(), "UPDATE edge_delivery_outbox SET status = ?, attempt = 1, outcome_at = available_at WHERE delivery_id = ?", alert.status, intent.DeliveryID); err != nil {
						t.Fatal(err)
					}
					r.ExpectedVersion, r.Incident = state.Version, nil
				}
				for _, days := range []int{0, 8, 16} {
					if err := s.SweepRetention(t.Context(), time.Now().UTC().AddDate(0, 0, days)); err != nil {
						t.Fatal(err)
					}
					state, err := s.ReadWatchdog(t.Context(), a)
					if err != nil || !slices.Equal(state.DroppedChannels, tc.dropped) || state.NobodyTold != (tc.name == "dropped twice") {
						t.Fatalf("after %d days: dropped channels %v, nobody told = %t: %v", days, state.DroppedChannels, state.NobodyTold, err)
					}
				}
				if left := certCount(t, s, "SELECT COUNT(*) FROM edge_delivery_outbox"); left != tc.left {
					t.Fatalf("%d alerts are left; want %d", left, tc.left)
				}
				// Nobody needs them after the incident.
				if _, err := s.db.ExecContext(t.Context(), "UPDATE edge_alerts SET status = ?, resolved_at = started_at", domain.AlertStatusResolved); err != nil {
					t.Fatal(err)
				}
				if err := s.SweepRetention(t.Context(), time.Now().UTC().AddDate(0, 0, 16)); err != nil {
					t.Fatal(err)
				}
				if left := certCount(t, s, "SELECT COUNT(*) FROM edge_delivery_outbox"); left != 0 {
					t.Fatalf("%d alerts of an ended incident are left", left)
				}
			})
		}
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
