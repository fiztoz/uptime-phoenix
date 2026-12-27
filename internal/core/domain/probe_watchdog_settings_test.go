package domain

import (
	"testing"
	"time"
)

func TestProbeWatchdogTiming(t *testing.T) {
	for _, test := range []struct {
		loss          int32
		lost, suspect time.Duration
		savable       bool
	}{
		{90, 90 * time.Second, 45 * time.Second, true},
		{60, 60 * time.Second, 45 * time.Second, true},
		{45, 45 * time.Second, 22500 * time.Millisecond, true},
		{30, 30 * time.Second, 20 * time.Second, true},
		// Older versions saved shorter intervals. They must not make a config invalid.
		{29, 30 * time.Second, 20 * time.Second, false},
		{1, 30 * time.Second, 20 * time.Second, false},
	} {
		s := DefaultProbeWatchdogSettings()
		s.LostAfterSeconds = test.loss
		got := s.Timing()
		if ValidateProbeWatchdogSettings(s) != nil || got.LostAfter != test.lost || got.SuspectAfter != test.suspect || got.RecoverAfter != 30*time.Second {
			t.Errorf("lost_after_seconds %d: timing %+v", test.loss, got)
		}
		if savable := ValidateProbeWatchdogInput(s) == nil; savable != test.savable {
			t.Errorf("lost_after_seconds %d: savable = %v", test.loss, savable)
		}
	}
	s := DefaultProbeWatchdogSettings()
	s.RecoverAfterSeconds = 0
	if ValidateProbeWatchdogInput(s) == nil {
		t.Error("the other limits were skipped")
	}
}
