package repository_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

// aggregateDeliveryIDs lists one real DOWN transition's aggregate deliveries
// in claim order.
func aggregateDeliveryIDs(t *testing.T, o operativeFixture) []string {
	t.Helper()
	var ids []string
	if err := o.p.f.db.NewRaw("SELECT delivery_id FROM operative_aggregate_deliveries ORDER BY available_at, created_at, delivery_id").Scan(t.Context(), &ids); err != nil {
		t.Fatal(err)
	}
	return ids
}

// TestAggregateClaimSnapshotConflict pins ClaimAggregateDelivery under
// MariaDB 11.6.2+ snapshot isolation. Its single locking statement scanned
// and locked the whole table (no index serves the due predicate), so with
// heavy churn on deliveries it would never take, rows committed during the
// scan raised Error 1020 on every retry and 5–12% of claims failed outright.
// Choosing with plain reads and locking only the choice touches none of them.
func TestAggregateClaimSnapshotConflict(t *testing.T) {
	t.Run("mariadb", func(t *testing.T) {
		o := newOperativeFixture(t, "mariadb", domain.AlertDeliveryAggregate, 64, true)
		db := o.p.f.db
		ctx := t.Context()
		var enforced bool
		if err := db.NewRaw("SELECT @@GLOBAL.innodb_snapshot_isolation").Scan(ctx, &enforced); err != nil || !enforced {
			t.Skipf("server does not enforce innodb_snapshot_isolation (err=%v), so it cannot raise Error 1020", err)
		}
		awaitOperativeObservationClock(t, driveOperativeActive(t, o))
		o.record(t, domain.StatusDown)
		o.run(t, true)
		ids := aggregateDeliveryIDs(t, o)
		if len(ids) != 64 {
			t.Fatalf("deliveries = %d, want 64", len(ids))
		}
		// The claimable row has the smallest key, so the scan, in primary-key
		// order, passes every churned row after it.
		var p string
		if err := db.NewRaw("SELECT MIN(delivery_id) FROM operative_aggregate_deliveries").Scan(ctx, &p); err != nil {
			t.Fatal(err)
		}
		var held []string
		for _, id := range ids {
			if id != p {
				held = append(held, id)
			}
		}
		now := time.Now().UTC()
		if _, err := db.ExecContext(ctx, `UPDATE operative_aggregate_deliveries SET status='leased', lease_token='held',
			lease_epoch=lease_epoch+1, lease_owner=?, leased_at=?, lease_until=? WHERE delivery_id<>?`,
			operativeOwner, now, now.Add(15*time.Minute), p); err != nil {
			t.Fatal(err)
		}

		const rounds, writers = 300, 8
		wctx, stop := context.WithCancel(ctx)
		var wg sync.WaitGroup
		// Count only rows actually changed: rewriting an equal value creates no
		// new row version, so it is not churn and cannot conflict.
		var changes atomic.Int64
		for w := range writers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := 0; wctx.Err() == nil; i++ {
					res, err := db.ExecContext(wctx, "UPDATE operative_aggregate_deliveries SET error_code=? WHERE delivery_id=?",
						fmt.Sprintf("w%d-%d", w, i), held[(w*7+i)%len(held)])
					if err != nil {
						continue
					}
					if n, err := res.RowsAffected(); err == nil && n > 0 {
						changes.Add(1)
					}
				}
			}()
		}
		failures, want := 0, int64(1)
		var lastErr error
		for i := range rounds {
			q, err := o.store.ClaimAggregateDelivery(ctx, operativeOwner, 30*time.Second)
			switch {
			case err != nil:
				failures++
				lastErr = err
			case q.DeliveryID != p || q.Attempt != want:
				stop()
				wg.Wait()
				t.Fatalf("round %d claimed %s attempt %d, want %s attempt %d", i, q.DeliveryID, q.Attempt, p, want)
			default:
				want++
			}
			if _, err := db.ExecContext(ctx, `UPDATE operative_aggregate_deliveries SET status='pending', available_at=?,
				lease_owner='', leased_at=NULL, lease_until=NULL WHERE delivery_id=?`, time.Now().UTC().Add(-time.Minute), p); err != nil {
				t.Fatal(err)
			}
		}
		stop()
		wg.Wait()
		if failures > 0 {
			t.Fatalf("%d of %d claims failed under churn; last: %v", failures, rounds, lastErr)
		}
		if changes.Load() < rounds {
			t.Fatalf("only %d churn changes over %d claims: the claims did not race them", changes.Load(), rounds)
		}
		var stillHeld int
		if err := db.NewRaw("SELECT COUNT(*) FROM operative_aggregate_deliveries WHERE status='leased' AND lease_token='held'").Scan(ctx, &stillHeld); err != nil {
			t.Fatal(err)
		}
		if stillHeld != len(held) {
			t.Fatalf("held rows = %d, want %d untouched", stillHeld, len(held))
		}
	})
}

// TestAggregateClaimSkipsInFlight pins that a delivery whose lease expired
// while its provider attempt is still in flight is never reclaimed, and that
// such rows do not use up the batch a claim examines: with 21 of them ahead,
// the claim still finds the free delivery behind them.
func TestAggregateClaimSkipsInFlight(t *testing.T) {
	for _, engine := range []string{"sqlite", "mariadb"} {
		t.Run(engine, func(t *testing.T) {
			o := newOperativeFixture(t, engine, domain.AlertDeliveryAggregate, 22, true)
			ctx := t.Context()
			awaitOperativeObservationClock(t, driveOperativeActive(t, o))
			o.record(t, domain.StatusDown)
			o.run(t, true)
			ids := aggregateDeliveryIDs(t, o)
			if len(ids) != 22 {
				t.Fatalf("deliveries = %d, want 22", len(ids))
			}
			busy := map[string]int64{}
			for range 21 {
				q, err := o.store.ClaimAggregateDelivery(ctx, operativeOwner, 30*time.Second)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := o.store.AuthorizeAggregateDelivery(ctx, receipt(*q), time.Second); err != nil {
					t.Fatal(err)
				}
				busy[q.DeliveryID] = q.Attempt
			}
			free := ""
			for _, id := range ids {
				if _, ok := busy[id]; !ok {
					free = id
				}
			}
			if len(busy) != 21 || free != ids[len(ids)-1] {
				t.Fatalf("fixture: %d busy, free %q, want the last of %v", len(busy), free, ids)
			}
			// Every busy lease has expired; each provider attempt is still in flight.
			past := time.Now().UTC().Add(-3 * time.Minute)
			if _, err := o.p.f.db.ExecContext(ctx, "UPDATE operative_aggregate_deliveries SET leased_at=?, lease_until=? WHERE delivery_id<>?",
				past.Add(-time.Minute), past, free); err != nil {
				t.Fatal(err)
			}
			q, err := o.store.ClaimAggregateDelivery(ctx, operativeOwner, 30*time.Second)
			if err != nil {
				t.Fatalf("claim behind 21 in-flight deliveries: %v", err)
			}
			if q.DeliveryID != free {
				t.Fatalf("claimed %s, want the free delivery %s", q.DeliveryID, free)
			}
			for id, attempt := range busy {
				var got int64
				if err := o.p.f.db.NewRaw("SELECT attempt FROM operative_aggregate_deliveries WHERE delivery_id=?", id).Scan(ctx, &got); err != nil {
					t.Fatal(err)
				}
				if got != attempt {
					t.Fatalf("in-flight delivery %s reclaimed: attempt %d, want %d", id, got, attempt)
				}
			}
		})
	}
}

// TestAggregateClaimRechecksUnderLock hands the locked phase a stale choice:
// a delivery whose provider attempt went in flight and one leased since. The
// candidate list carries no authority, so only the still-claimable delivery
// is leased, even though an unlisted claimable one comes earlier.
func TestAggregateClaimRechecksUnderLock(t *testing.T) {
	for _, engine := range []string{"sqlite", "mariadb"} {
		t.Run(engine, func(t *testing.T) {
			o := newOperativeFixture(t, engine, domain.AlertDeliveryAggregate, 4, true)
			ctx := t.Context()
			awaitOperativeObservationClock(t, driveOperativeActive(t, o))
			o.record(t, domain.StatusDown)
			o.run(t, true)
			ids := aggregateDeliveryIDs(t, o)
			if len(ids) != 4 {
				t.Fatalf("deliveries = %d, want 4", len(ids))
			}
			inFlight, err := o.store.ClaimAggregateDelivery(ctx, operativeOwner, 30*time.Second)
			if err != nil || inFlight.DeliveryID != ids[0] {
				t.Fatalf("first claim = (%v, %v), want %s", inFlight, err, ids[0])
			}
			if _, err := o.store.AuthorizeAggregateDelivery(ctx, receipt(*inFlight), time.Second); err != nil {
				t.Fatal(err)
			}
			past := time.Now().UTC().Add(-3 * time.Minute)
			if _, err := o.p.f.db.ExecContext(ctx, "UPDATE operative_aggregate_deliveries SET leased_at=?, lease_until=? WHERE delivery_id=?",
				past.Add(-time.Minute), past, ids[0]); err != nil {
				t.Fatal(err)
			}
			leased, err := o.store.ClaimAggregateDelivery(ctx, operativeOwner, 30*time.Second)
			if err != nil || leased.DeliveryID != ids[1] {
				t.Fatalf("second claim = (%v, %v), want %s", leased, err, ids[1])
			}
			attempts := func(t *testing.T) map[string]int64 {
				t.Helper()
				got := map[string]int64{}
				for _, id := range ids {
					var n int64
					if err := o.p.f.db.NewRaw("SELECT attempt FROM operative_aggregate_deliveries WHERE delivery_id=?", id).Scan(ctx, &n); err != nil {
						t.Fatal(err)
					}
					got[id] = n
				}
				return got
			}
			before := attempts(t)

			stale := []string{ids[0], ids[1]}
			if q, err := repository.ClaimAggregateCandidatesForTest(ctx, o.store, operativeOwner, 30*time.Second, stale); !errors.Is(err, ports.ErrNotFound) || q != nil {
				t.Fatalf("stale choice = (%v, %v), want (nil, ErrNotFound)", q, err)
			}
			if got := attempts(t); got[ids[0]] != before[ids[0]] || got[ids[1]] != before[ids[1]] {
				t.Fatalf("stale choice changed attempts: %v, want %v", got, before)
			}
			q, err := repository.ClaimAggregateCandidatesForTest(ctx, o.store, operativeOwner, 30*time.Second, append(stale, ids[3]))
			if err != nil || q.DeliveryID != ids[3] {
				t.Fatalf("claim from %v = (%v, %v), want %s and not the unlisted %s", append(stale, ids[3]), q, err, ids[3], ids[2])
			}
			if got := attempts(t); got[ids[2]] != before[ids[2]] {
				t.Fatalf("unlisted delivery claimed: attempt %d, want %d", got[ids[2]], before[ids[2]])
			}
		})
	}
}

// TestAggregateClaimConcurrentWorkers runs eight hub workers' claims at once
// over the same oldest deliveries, as replicas do. Each must lease a distinct
// delivery: a claim locks one chosen row at a time, so a row another worker
// holds is skipped for the next instead of hiding the whole choice.
func TestAggregateClaimConcurrentWorkers(t *testing.T) {
	for _, engine := range []string{"sqlite", "mariadb"} {
		t.Run(engine, func(t *testing.T) {
			o := newOperativeFixture(t, engine, domain.AlertDeliveryAggregate, 24, true)
			awaitOperativeObservationClock(t, driveOperativeActive(t, o))
			o.record(t, domain.StatusDown)
			o.run(t, true)
			if n := len(aggregateDeliveryIDs(t, o)); n != 24 {
				t.Fatalf("deliveries = %d, want 24", n)
			}
			for round := range 3 {
				const workers = 8
				start := make(chan struct{})
				claimed := make([]string, workers)
				errs := make([]error, workers)
				var wg sync.WaitGroup
				for w := range workers {
					wg.Add(1)
					go func() {
						defer wg.Done()
						<-start
						q, err := o.store.ClaimAggregateDelivery(t.Context(), operativeOwner, 30*time.Second)
						if err == nil {
							claimed[w] = q.DeliveryID
						}
						errs[w] = err
					}()
				}
				close(start)
				wg.Wait()
				seen := map[string]bool{}
				for w := range workers {
					if errs[w] != nil {
						t.Fatalf("round %d worker %d: %v", round, w, errs[w])
					}
					if seen[claimed[w]] {
						t.Fatalf("round %d: %s leased twice", round, claimed[w])
					}
					seen[claimed[w]] = true
				}
			}
		})
	}
}
