package services

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

func TestSourceDeliveryQuiescenceBoundsInflightAndStopsClaims(t *testing.T) {
	for _, finish := range []bool{true, false} {
		name := "canceled uncertain attempt"
		if finish {
			name = "completed attempt"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				release, quiesce, stopped := make(chan struct{}), make(chan struct{}), make(chan struct{})
				q, svc := newEdgeQueue(t, func(ctx context.Context, _ int64) error {
					select {
					case <-release:
						return nil
					case <-ctx.Done():
						return ctx.Err()
					}
				}, 7)
				q.add(0, 7)
				q.add(1, 7)
				join := runEdgeQueue(ctx, svc, quiesce)
				go func() { join(); close(stopped) }()
				synctest.Wait()
				close(quiesce)
				synctest.Wait()
				select {
				case <-stopped:
					t.Fatal("stopped during a send")
				default:
				}
				start := time.Now()
				if finish {
					close(release)
				} else {
					cancel()
				}
				<-stopped
				if time.Since(start) >= time.Second {
					t.Fatal("attempt ignored shutdown bound")
				}
				sent := q.status(domain.DeliveryStatusSent)
				if q.claims != 1 || finish != (sent == 1) || q.status(domain.DeliveryStatusRetrying)+q.status(domain.DeliveryStatusFailed) != 0 {
					t.Fatal("shutdown repeated a claim or invented a result", q.claims, sent)
				}
			})
		})
	}
}
