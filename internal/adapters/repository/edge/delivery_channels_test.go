package edge

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

// stuckChannelSender does not answer for channel 10 until release is closed.
type stuckChannelSender struct {
	release chan struct{}
	mu      sync.Mutex
	sends   map[int64]int
}

func (*stuckChannelSender) Type() string                  { return "webhook" }
func (*stuckChannelSender) Validate(map[string]any) error { return nil }
func (s *stuckChannelSender) Send(ctx context.Context, config map[string]any, _ domain.AlertContext) error {
	channel := config["channel"].(int64)
	if channel == 10 {
		select {
		case <-s.release:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sends[channel]++
	return nil
}

func TestEdgeDelivery_StuckChannelLeavesTheOthersAlone(t *testing.T) {
	s, _ := setupEdgeDeliveryStore(t)
	config, a := certAssignment()
	a.Monitor.CertExpiryNotify = false
	a.Monitor.ResendInterval = 1
	for _, id := range []int64{10, 11} {
		config.Channels[id] = domain.EdgeResolvedChannel{Notification: &domain.Notification{ID: id, Type: "webhook", Active: true, Config: map[string]any{"channel": id}}, Version: 1}
	}
	active, err := readActiveConfig(t.Context(), s.db)
	if err != nil {
		t.Fatal(err)
	}
	config.Metadata = active.Snapshot.ProbeConfigMetadata
	recorder := services.NewEdgeRecordingService(s, s, nil)
	started := time.Now().UTC().Truncate(time.Microsecond).Add(-10 * time.Minute)
	for n := range 3 {
		if _, err := recorder.Record(t.Context(), config, a, ports.CheckResult{Status: domain.StatusDown}, started.Add(time.Duration(n)*time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	if n := certCount(t, s, "SELECT COUNT(*) FROM edge_delivery_outbox WHERE status = 'pending'"); n != 6 {
		t.Fatalf("%d alerts are waiting, want 3 for each channel", n)
	}

	sender := &stuckChannelSender{release: make(chan struct{}), sends: map[int64]int{}}
	delivery := services.NewEdgeDeliveryService(s, certConfigReader{config}, s, nil, func(string) (ports.NotificationSender, bool) { return sender, true })
	quiesce, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		delivery.RunUntilQuiesced(t.Context(), quiesce, testIdentity().ProbeID, func(err error) { t.Error(err) })
	}()
	waitFor := func(query string, want int) int {
		n := 0
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			if n = certCount(t, s, query); n == want {
				break
			}
		}
		return n
	}
	if n := waitFor("SELECT COUNT(*) FROM edge_delivery_outbox WHERE notification_id = 11 AND status = 'sent'", 3); n != 3 {
		t.Errorf("the other channel got %d of 3 alerts", n)
	}
	// The stuck channel holds one claim. Its other alerts are not claimed yet.
	if n := certCount(t, s, "SELECT COUNT(*) FROM edge_delivery_outbox WHERE notification_id = 10 AND attempt > 0"); n != 1 {
		t.Errorf("claimed %d alerts of the stuck channel, want 1", n)
	}
	close(sender.release)
	if n := waitFor("SELECT COUNT(*) FROM edge_delivery_outbox WHERE status = 'sent' AND attempt = 1", 6); n != 6 {
		t.Errorf("sent %d of 6 alerts at the first try", n)
	}
	close(quiesce)
	<-done
	sender.mu.Lock()
	defer sender.mu.Unlock()
	if sender.sends[10] != 3 || sender.sends[11] != 3 {
		t.Errorf("sends by channel: %v", sender.sends)
	}
	if n := certCount(t, s, "SELECT COUNT(*) FROM edge_provider_attempts WHERE state <> 'succeeded'"); n != 0 {
		t.Errorf("%d grants are not finished", n)
	}
}
