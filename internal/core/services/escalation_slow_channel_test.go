package services

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

// slowChannels is a notifier with channels that never answer. Each provider gives up after
// 10 seconds, like the real ones.
type slowChannels struct {
	mu      sync.Mutex
	dead    []int64
	active  map[int64]int
	sent    map[int64][]time.Time // by monitor
	overlap bool
	giveUp  time.Duration
}

func (n *slowChannels) DispatchToNotificationIDs(ctx context.Context, ids []int64, alert domain.AlertContext) error {
	n.mu.Lock()
	dead := false
	for _, id := range ids {
		n.active[id]++
		n.overlap = n.overlap || n.active[id] > 1
		dead = dead || slices.Contains(n.dead, id)
	}
	n.mu.Unlock()
	defer func() {
		n.mu.Lock()
		defer n.mu.Unlock()
		for _, id := range ids {
			n.active[id]--
		}
	}()
	if dead {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(n.giveUp):
			return errors.New("no answer")
		}
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	n.sent[alert.MonitorID] = append(n.sent[alert.MonitorID], time.Now())
	return nil
}

// slowHub has due steps to a channel that doesn't answer (100), and after them one to a
// channel that does (200).
func slowHub(t *testing.T, steps int) (*escHarness, *slowChannels) {
	h := newEscHarness(t)
	n := &slowChannels{dead: []int64{100}, active: map[int64]int{}, sent: map[int64][]time.Time{}, giveUp: 10 * time.Second}
	h.svc.notifier, h.svc.now = n, time.Now
	for id := int64(1); id <= int64(steps)+1; id++ {
		m := &domain.Monitor{ID: id, Name: "monitor", Active: true}
		h.monitors.byID[id] = m
		channel := int64(100)
		if id == int64(steps)+1 {
			channel = 200
		}
		p := h.policies.seed(true, step(1, 0, channel), step(2, 60, channel))
		_ = h.assign.AssignMonitor(t.Context(), id, p.ID)
		a, err := h.alertSvc.OpenOnDown(t.Context(), m, time.Now().Add(-time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		if err := h.svc.StartForAlert(t.Context(), a, m); err != nil {
			t.Fatal(err)
		}
	}
	return h, n
}

func TestEscalationChannelThatHangsDelaysOnlyItsOwnSteps(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, n := slowHub(t, 13) // 130 seconds, longer than a claim
		start := time.Now()
		sent, err := h.svc.RunDue(t.Context())
		if err != nil || sent != 1 {
			t.Fatalf("RunDue = %d, %v; want the one step that was delivered", sent, err)
		}
		if got := n.sent[14]; len(got) != 1 || got[0].Sub(start) > time.Second {
			t.Errorf("step to the channel that answers sent at %v; want once, right away", got)
		}
		if n.overlap {
			t.Error("a channel got two steps at the same time")
		}
		// The dead channel still advances its ladders, one try each.
		for id := int64(1); id <= 13; id++ {
			if e, err := h.state.GetByAlertID(t.Context(), id); err != nil || e.NextStep != 2 || e.LeaseOwner != nil {
				t.Errorf("escalation %d = %+v, %v; want it at step 2 and free", id, e, err)
			}
		}
	})
}

func TestEscalationNewStepDoesNotWaitForAChannelThatHangs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, n := slowHub(t, 6)
		late := &domain.Monitor{ID: 50, Name: "late", Active: true}
		h.monitors.byID[late.ID] = late
		p := h.policies.seed(true, step(1, 0, 200))
		_ = h.assign.AssignMonitor(t.Context(), late.ID, p.ID)
		start := time.Now()
		tick := time.NewTicker(2 * time.Second)
		defer tick.Stop()
		go func() {
			time.Sleep(5 * time.Second)
			a, err := h.alertSvc.OpenOnDown(t.Context(), late, time.Now())
			if err == nil {
				err = h.svc.StartForAlert(t.Context(), a, late)
			}
			if err != nil {
				t.Error(err)
			}
		}()
		if _, err := h.svc.RunDueUntilIdle(t.Context(), tick.C); err != nil {
			t.Fatal(err)
		}
		if got := n.sent[late.ID]; len(got) != 1 || got[0].Sub(start) > 8*time.Second {
			t.Fatalf("new step sent at %v after %v; want within a tick", got, start)
		}
	})
}

// While one worker waits for a channel, its other steps are not claimed. Another worker can
// send them, but nobody sends one twice.
func TestEscalationTwoWorkersWithAChannelThatHangs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, n := slowHub(t, 20)
		n.dead = nil
		other := NewEscalationService(h.policies, h.assign, h.state, h.alerts, h.monitors, h.groups, n)
		var wg sync.WaitGroup
		for _, svc := range []*EscalationService{h.svc, other} {
			wg.Go(func() {
				if _, err := svc.RunDue(t.Context()); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		for id := int64(1); id <= 21; id++ {
			if len(n.sent[id]) != 1 {
				t.Errorf("step of monitor %d sent %d times; want once", id, len(n.sent[id]))
			}
		}
	})
}

// A process that stops gives back the step it was sending. The next one sends it.
func TestEscalationStoppedWhileSending(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, n := slowHub(t, 1)
		ctx, cancel := context.WithCancel(t.Context())
		time.AfterFunc(3*time.Second, cancel)
		if _, err := h.svc.RunDue(ctx); err != nil {
			t.Fatal(err)
		}
		e, err := h.state.GetByAlertID(t.Context(), 1)
		if err != nil || e.NextStep != 1 || e.LeaseOwner != nil || e.Status != domain.EscalationStatePending {
			t.Fatalf("escalation = %+v, %v; want step 1 due and free", e, err)
		}
		n.dead = nil
		if sent, err := h.svc.RunDue(t.Context()); err != nil || sent != 1 {
			t.Fatalf("after the restart: %d, %v; want the step sent", sent, err)
		}
	})
}

// A send can use up the time of its step. The outcome is stored all the same. Otherwise the
// step would be sent again.
func TestEscalationOutcomeIsStoredAfterTheLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, n := slowHub(t, 1)
		n.giveUp = time.Hour
		start := time.Now()
		if _, err := h.svc.RunDue(t.Context()); err != nil {
			t.Fatal(err)
		}
		if took := time.Since(start); took != escalationStepTimeout {
			t.Errorf("the step took %v; want %v", took, escalationStepTimeout)
		}
		if e, err := h.state.GetByAlertID(t.Context(), 1); err != nil || e.NextStep != 2 || e.LeaseOwner != nil {
			t.Fatalf("escalation = %+v, %v; want it at step 2 and free", e, err)
		}
	})
}
