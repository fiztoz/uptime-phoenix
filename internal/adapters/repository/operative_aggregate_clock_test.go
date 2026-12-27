package repository_test

import (
	"errors"
	"testing"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

// The database clock writes the lease of an aggregate alert. The hub's clock is only in
// the result, and it can differ from that of the database.
func TestOperativeAggregateHubClock(t *testing.T) {
	for _, engine := range []string{"sqlite", "mariadb"} {
		for _, tc := range []struct {
			name    string
			skew    time.Duration
			expired bool
		}{
			{name: "behind", skew: -time.Second},
			{name: "far behind", skew: -time.Hour},
			{name: "ahead", skew: 10 * time.Minute},
			{name: "lease expired", expired: true},
		} {
			t.Run(engine+"/"+tc.name, func(t *testing.T) {
				o := newOperativeFixture(t, engine, domain.AlertDeliveryAggregate, 1, true)
				awaitOperativeObservationClock(t, driveOperativeActive(t, o))
				o.record(t, domain.StatusDown)
				o.run(t, true)
				ctx := t.Context()
				q, err := o.store.ClaimAggregateDelivery(ctx, operativeOwner, 30*time.Second)
				if err != nil {
					t.Fatal(err)
				}
				grant, err := o.store.AuthorizeAggregateDelivery(ctx, receipt(*q), time.Second)
				if err != nil {
					t.Fatal(err)
				}
				if err := o.store.FinishSourceProviderAttempt(ctx, grant.AttemptID, domain.ProviderAttemptAmbiguous); err != nil {
					t.Fatal(err)
				}
				if tc.expired {
					if _, err := o.p.f.db.ExecContext(ctx, "UPDATE operative_aggregate_deliveries SET leased_at = ?, lease_until = ? WHERE delivery_id = ?", q.LeasedAt.UTC().Add(-time.Minute), q.LeasedAt.UTC().Add(-time.Second), q.DeliveryID); err != nil {
						t.Fatal(err)
					}
				}
				at := q.LeasedAt.UTC().Add(tc.skew)
				result := domain.DeliveryResult{Status: domain.DeliveryStatusRetrying, ErrorCode: domain.ErrCodeNetworkTimeout, At: at, RetryAt: at.Add(15 * time.Second)}
				err = o.store.FinishAggregateDelivery(ctx, receipt(*q), result)
				if tc.expired {
					if !errors.Is(err, ports.ErrConflict) {
						t.Fatalf("a result after the lease was stored: %v", err)
					}
					return
				}
				if err != nil {
					t.Fatalf("the retry was lost: %v", err)
				}
				if err := o.store.FinishAggregateDelivery(ctx, receipt(*q), result); err != nil {
					t.Fatalf("the same result again: %v", err)
				}
				if statuses := o.deliveryStatuses(t); statuses[domain.DeliveryStatusRetrying] != 1 {
					t.Fatalf("deliveries: %v", statuses)
				}
				// The wait doesn't depend on the difference between the clocks.
				var row struct{ AvailableAt time.Time }
				if err := o.p.f.db.NewSelect().Table("operative_aggregate_deliveries").Column("available_at").Where("delivery_id = ?", q.DeliveryID).Scan(ctx, &row); err != nil {
					t.Fatal(err)
				}
				if wait := row.AvailableAt.UTC().Sub(q.LeasedAt.UTC()); wait < 15*time.Second || wait > time.Minute {
					t.Fatalf("the retry is due %s after the claim, want about 15 seconds", wait)
				}
			})
		}
	}
}
