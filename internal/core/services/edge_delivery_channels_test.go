package services

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

// edgeQueueFake is the queue of a probe with many waiting alerts. It checks the rules for
// claims, grants and results as the real one does, and it keeps what the channels got.
type edgeQueueFake struct {
	t      *testing.T
	config *domain.EdgeResolvedConfig
	send   func(ctx context.Context, channel int64) error

	mu       sync.Mutex
	items    []*domain.QueuedDelivery
	claims   int
	grants   map[string]domain.ProviderAttemptState
	sending  map[int64]bool
	most     int                // sends at the same time
	sent     map[int64][]string // by channel, in the order the sends ended
	lastSend map[int64]time.Time
	failing  error // results can't be stored
}

func newEdgeQueue(t *testing.T, send func(context.Context, int64) error, channels ...int64) (*edgeQueueFake, *EdgeDeliveryService) {
	t.Helper()
	source, config, a := edgeServiceFixture()
	source.e.Incident = &domain.RegionalIncident{SourceAlertID: "incident", Status: domain.AlertStatusFiring, TransitionVersion: 1}
	a.NotificationLinks = nil
	for _, id := range channels {
		a.NotificationLinks = append(a.NotificationLinks, domain.MonitorNotification{MonitorID: 1, NotificationID: id})
		config.Channels[id] = domain.EdgeResolvedChannel{Notification: &domain.Notification{ID: id, Active: true, Type: "webhook", Config: map[string]any{"channel": id}}, Version: 3}
	}
	config.Assignments[0] = a
	q := &edgeQueueFake{t: t, config: config, send: send, grants: map[string]domain.ProviderAttemptState{}, sending: map[int64]bool{}, sent: map[int64][]string{}, lastSend: map[int64]time.Time{}}
	return q, NewEdgeDeliveryService(q, q, source, nil, func(string) (ports.NotificationSender, bool) { return q, true })
}

// add queues an alert of one outage for each channel.
func (q *edgeQueueFake) add(outage int, channels ...int64) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, id := range channels {
		q.items = append(q.items, &domain.QueuedDelivery{DeliveryIntent: domain.DeliveryIntent{DeliveryID: fmt.Sprintf("%03d-%d", outage, id), ProbeID: "probe", SourceAlertID: "incident", SourceTransitionVersion: 1, NotificationID: id, NotificationVersion: 3, AvailableAt: time.Now().Add(time.Duration(len(q.items)) * time.Microsecond)},
			MonitorID: 1, AssignmentGeneration: 2, CheckStatus: domain.StatusDown, Status: domain.DeliveryStatusPending, StartedAt: time.Now()})
	}
}

func (q *edgeQueueFake) ClaimDeliveries(ctx context.Context, probeID string, at time.Time, lease time.Duration, limit int) ([]domain.QueuedDelivery, error) {
	if limit != 1 {
		q.t.Errorf("claimed %d alerts at once: some of them have to wait", limit)
	}
	item, err := q.ClaimEdgeDelivery(ctx, probeID, at, lease, nil)
	if item == nil {
		return nil, err
	}
	return []domain.QueuedDelivery{*item}, err
}

func (q *edgeQueueFake) ClaimEdgeDelivery(_ context.Context, _ string, at time.Time, lease time.Duration, busy []int64) (*domain.QueuedDelivery, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	var next *domain.QueuedDelivery
	for _, item := range q.items {
		waiting := item.Status == domain.DeliveryStatusPending || item.Status == domain.DeliveryStatusRetrying
		lapsed := item.Status == domain.DeliveryStatusLeased && !item.LeaseUntil.After(at)
		if !(waiting && !item.AvailableAt.After(at) || lapsed) || slices.Contains(busy, item.NotificationID) {
			continue
		}
		if next == nil || item.AvailableAt.Before(next.AvailableAt) {
			next = item
		}
	}
	if next == nil {
		return nil, nil
	}
	q.claims++
	until := at.Add(lease)
	next.Status, next.Attempt, next.LeaseUntil = domain.DeliveryStatusLeased, next.Attempt+1, &until
	next.LeaseToken = fmt.Sprintf("%s/%d", next.DeliveryID, next.Attempt)
	claimed := *next
	return &claimed, nil
}

func (q *edgeQueueFake) claimed(claim domain.DeliveryClaim) *domain.QueuedDelivery {
	for _, item := range q.items {
		if item.DeliveryID == claim.DeliveryID && item.Status == domain.DeliveryStatusLeased && item.LeaseToken == claim.LeaseToken {
			return item
		}
	}
	return nil
}

func (q *edgeQueueFake) GetDeliveryIntent(context.Context, string, string) (*domain.QueuedDelivery, error) {
	return nil, ports.ErrNotFound
}

func (q *edgeQueueFake) AuthorizeEdgeDelivery(_ context.Context, claim domain.DeliveryClaim, _ domain.ProbeConfigMetadata, budget time.Duration) (*domain.QueuedDelivery, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	item := q.claimed(claim)
	if item == nil || !time.Now().Add(budget).Before(*item.LeaseUntil) {
		return nil, ports.ErrConflict
	}
	if _, again := q.grants[claim.LeaseToken]; again {
		q.t.Errorf("one claim of %s was sent twice", claim.DeliveryID)
	}
	q.grants[claim.LeaseToken] = domain.ProviderAttemptInFlight
	granted := *item
	granted.ProviderAttemptID = claim.LeaseToken
	return &granted, nil
}

func (q *edgeQueueFake) FinishSourceProviderAttempt(_ context.Context, id string, state domain.ProviderAttemptState) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.grants[id] != domain.ProviderAttemptInFlight {
		q.t.Errorf("grant %s ended twice", id)
	}
	q.grants[id] = state
	return nil
}

func (q *edgeQueueFake) FinishDelivery(_ context.Context, claim domain.DeliveryClaim, result domain.DeliveryResult) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.failing != nil {
		return q.failing
	}
	item := q.claimed(claim)
	if item == nil || !result.At.Before(*item.LeaseUntil) {
		return ports.ErrConflict
	}
	if q.grants[claim.LeaseToken] == domain.ProviderAttemptInFlight {
		q.t.Errorf("the result of %s was stored before its grant ended", claim.DeliveryID)
	}
	item.Status = result.Status
	if result.Status == domain.DeliveryStatusRetrying {
		item.AvailableAt = result.RetryAt
	}
	if result.Status == domain.DeliveryStatusSent {
		q.sent[item.NotificationID] = append(q.sent[item.NotificationID], item.DeliveryID)
		q.lastSend[item.NotificationID] = time.Now()
	}
	return nil
}

func (q *edgeQueueFake) Load(context.Context) (*domain.EdgeResolvedConfig, error) {
	return q.config, nil
}
func (*edgeQueueFake) Type() string                  { return "webhook" }
func (*edgeQueueFake) Validate(map[string]any) error { return nil }
func (q *edgeQueueFake) Send(ctx context.Context, config map[string]any, _ domain.AlertContext) error {
	channel := config["channel"].(int64)
	q.mu.Lock()
	if q.sending[channel] {
		q.t.Errorf("channel %d got two alerts at the same time", channel)
	}
	q.sending[channel] = true
	q.most = max(q.most, len(q.sending))
	q.mu.Unlock()
	err := q.send(ctx, channel)
	q.mu.Lock()
	defer q.mu.Unlock()
	delete(q.sending, channel)
	return err
}

func (q *edgeQueueFake) status(status string) (n int) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, item := range q.items {
		if item.Status == status {
			n++
		}
	}
	return n
}

// runEdgeQueue starts the worker of the probe. The returned function waits until it stopped.
func runEdgeQueue(ctx context.Context, svc *EdgeDeliveryService, quiesce <-chan struct{}) (join func()) {
	done := make(chan struct{})
	go func() { defer close(done); svc.RunUntilQuiesced(ctx, quiesce, "probe", nil) }()
	return func() { <-done }
}

func hang(ctx context.Context) error {
	<-ctx.Done()
	return ctx.Err()
}

// A channel that does not answer takes ten seconds for each alert. With 100 monitors down,
// the other channels used to wait for all of them.
func TestEdgeDelivery_HangingChannelDelaysOnlyItsOwnAlerts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q, svc := newEdgeQueue(t, func(ctx context.Context, channel int64) error {
			if channel == 7 {
				return hang(ctx)
			}
			time.Sleep(100 * time.Millisecond)
			return nil
		}, 7, 8, 9)
		want := make([]string, 0, 100)
		for outage := range 100 {
			q.add(outage, 7, 8, 9)
			want = append(want, fmt.Sprintf("%03d", outage))
		}
		start := time.Now()
		ctx, cancel := context.WithCancel(t.Context())
		join := runEdgeQueue(ctx, svc, nil)
		time.Sleep(30 * time.Second)
		cancel()
		join()
		for _, channel := range []int64{8, 9} {
			if len(q.sent[channel]) != 100 {
				t.Fatalf("channel %d got %d of 100 alerts in 30 seconds", channel, len(q.sent[channel]))
			}
			if took := q.lastSend[channel].Sub(start); took > 15*time.Second {
				t.Errorf("the last alert of channel %d took %s", channel, took)
			}
			for i, id := range q.sent[channel] {
				if id != fmt.Sprintf("%s-%d", want[i], channel) {
					t.Fatalf("channel %d got alert %d out of order: %s", channel, i, id)
				}
			}
		}
	})
}

func TestEdgeDelivery_SendsToManyChannelsWithinALimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		channels := make([]int64, 0, 100)
		for id := range int64(100) {
			channels = append(channels, id+1)
		}
		q, svc := newEdgeQueue(t, func(context.Context, int64) error { time.Sleep(5 * time.Second); return nil }, channels...)
		q.add(0, channels...)
		ctx, cancel := context.WithCancel(t.Context())
		join := runEdgeQueue(ctx, svc, nil)
		time.Sleep(time.Minute)
		cancel()
		join()
		if n := q.status(domain.DeliveryStatusSent); n != 100 || q.claims != 100 {
			t.Errorf("sent %d of 100 alerts with %d claims", n, q.claims)
		}
		if q.most < 2 || q.most > 32 {
			t.Errorf("sent %d alerts at the same time", q.most)
		}
	})
}

// New alerts don't wait until a hanging send ends.
func TestEdgeDelivery_LooksForNewAlertsWhileSending(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q, svc := newEdgeQueue(t, func(ctx context.Context, channel int64) error {
			if channel == 7 {
				return hang(ctx)
			}
			return nil
		}, 7, 8)
		q.add(0, 7)
		ctx, cancel := context.WithCancel(t.Context())
		join := runEdgeQueue(ctx, svc, nil)
		time.Sleep(2 * time.Second)
		q.add(1, 8)
		time.Sleep(2 * time.Second)
		if n := q.status(domain.DeliveryStatusSent); n != 1 {
			t.Error("a new alert waited for the channel that hangs")
		}
		cancel()
		join()
	})
}

// Every claim counts as a try, so a storage that fails must not use them up.
func TestEdgeDelivery_PausesWhenResultsCannotBeStored(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q, svc := newEdgeQueue(t, func(context.Context, int64) error { return nil }, 7)
		q.failing = errors.New("storage")
		for outage := range 100 {
			q.add(outage, 7)
		}
		ctx, cancel := context.WithCancel(t.Context())
		join := runEdgeQueue(ctx, svc, nil)
		time.Sleep(10*time.Second + 500*time.Millisecond)
		cancel()
		join()
		if q.claims < 5 || q.claims > 11 {
			t.Errorf("claimed %d alerts in 10 seconds, want about one each second", q.claims)
		}
	})
}
