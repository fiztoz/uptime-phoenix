package services

import (
	"errors"
	"testing"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

type failingCondition struct {
	svc      *MonitorConditionService
	repo     *conditionRepoFake
	notifier *conditionNotifierFake
	now      time.Time
}

func newFailingCondition() *failingCondition {
	f := &failingCondition{repo: newConditionRepoFake(), now: time.Date(2032, 1, 2, 3, 4, 5, 0, time.UTC),
		notifier: &conditionNotifierFake{err: errors.New("webhook: status 500")}}
	f.restart()
	return f
}

func (f *failingCondition) restart() {
	f.svc = NewMonitorConditionService(f.repo, f.notifier, &conditionMaintenanceFake{}, nil)
	f.svc.now = func() time.Time { return f.now }
}

// check runs n checks, one a minute, and returns how many messages they sent.
func (f *failingCondition) check(t *testing.T, n int, state domain.ConditionState, percent float64) int {
	t.Helper()
	before := len(f.notifier.calls)
	for range n {
		f.now = f.now.Add(time.Minute)
		f.svc.OnCheck(t.Context(), conditionTestMonitor(), []domain.ConditionObservation{conditionObservation(state, percent, f.now)})
	}
	return len(f.notifier.calls) - before
}

func (f *failingCondition) last() domain.ConditionState {
	return f.notifier.calls[len(f.notifier.calls)-1].ConditionState
}

func TestConditionAlertThatFailsIsRetriedAfterGrowingWaits(t *testing.T) {
	f := newFailingCondition()
	// Minutes 2, 3, 4, 5 and 9. The next try is 15 minutes later.
	if sent := f.check(t, 20, domain.ConditionStateWarning, 95); sent != 5 {
		t.Fatalf("20 checks sent %d messages; want 5", sent)
	}
	if sent := f.check(t, 120, domain.ConditionStateWarning, 95); sent < 3 || sent > 5 {
		t.Fatalf("the next 2 hours sent %d messages; want one about every 30 minutes", sent)
	}
	f.notifier.err, f.notifier.delivered = nil, true
	if sent := f.check(t, 60, domain.ConditionStateWarning, 95); sent != 1 {
		t.Fatalf("channel works again: %d messages; want 1", sent)
	}
	if sent := f.check(t, 5, domain.ConditionStateOK, 20); sent != 1 || f.last() != domain.ConditionStateOK {
		t.Fatalf("recovery: %d messages, last %q; want one ok", sent, f.last())
	}
}

func TestConditionRecoveryFollowsAnAlertThatWasOnlyTried(t *testing.T) {
	for _, restart := range []bool{false, true} {
		f := newFailingCondition()
		f.check(t, 3, domain.ConditionStateWarning, 95)
		f.notifier.err, f.notifier.delivered = nil, true // It answers without an error now.
		if restart {
			f.restart()
		}
		if sent := f.check(t, 5, domain.ConditionStateOK, 20); sent != 1 || f.last() != domain.ConditionStateOK {
			t.Fatalf("restart %v: %d messages, last %q; want one ok", restart, sent, f.last())
		}
		// Nothing is left behind.
		if sent := f.check(t, 5, domain.ConditionStateOK, 20); sent != 0 {
			t.Fatalf("restart %v: %d more messages; want none", restart, sent)
		}
		if sent := f.check(t, 5, domain.ConditionStateWarning, 95); sent != 1 || f.last() != domain.ConditionStateWarning {
			t.Fatalf("restart %v: next warning sent %d messages; want 1", restart, sent)
		}
	}
}

func TestConditionRecoveryWithoutATriedAlertStaysSilent(t *testing.T) {
	f := newFailingCondition()
	f.notifier.err = nil // No channel is active: nothing is tried, and nothing waits.
	if sent := f.check(t, 5, domain.ConditionStateWarning, 95); sent != 4 {
		t.Fatalf("looked for a channel %d times; want 4", sent)
	}
	if sent := f.check(t, 5, domain.ConditionStateOK, 20); sent != 0 {
		t.Fatalf("recovery sent %d messages; want none", sent)
	}
}

func TestConditionRecoveryThatFailsIsRetriedAfterGrowingWaits(t *testing.T) {
	f := newFailingCondition()
	f.notifier.err, f.notifier.delivered = nil, true
	f.check(t, 3, domain.ConditionStateWarning, 95)
	f.notifier.err, f.notifier.delivered = errors.New("webhook: status 500"), false
	if sent := f.check(t, 20, domain.ConditionStateOK, 20); sent != 5 {
		t.Fatalf("20 checks sent %d messages; want 5", sent)
	}
	// A new state doesn't wait for the old one.
	if sent := f.check(t, 2, domain.ConditionStateError, 0); sent != 1 || f.last() != domain.ConditionStateError {
		t.Fatalf("new error sent %d messages, last %q; want one error", sent, f.last())
	}
}
