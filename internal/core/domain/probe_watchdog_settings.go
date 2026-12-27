package domain

import (
	"math"
	"slices"
	"time"
)

// ProbeWatchdogSettings is saved operator intent. Revision fences settings edits;
// complete snapshot revisions independently version execution and dependencies.
type ProbeWatchdogSettings struct {
	Revision            int64
	Enabled             bool
	LostAfterSeconds    int32
	RecoverAfterSeconds int32
	ResendInterval      int32 // Minutes; zero disables periodic reminders.
	NotificationIDs     []int64
}

// DefaultProbeWatchdogSettings keeps connection paging opt-in. It is the one
// source of the default timings (90 s lost, 30 s recover, no resend) used by
// phoenix-probe-admin watchdog flags and by the settings API when a timing
// field is omitted.
func DefaultProbeWatchdogSettings() ProbeWatchdogSettings {
	return ProbeWatchdogSettings{LostAfterSeconds: 90, RecoverAfterSeconds: 30, NotificationIDs: []int64{}}
}

// MinProbeLostAfterSeconds is the shortest loss interval, two health frames. A healthy
// peer sends one every 15 seconds, so a shorter interval ends between two frames that
// arrive in time.
const MinProbeLostAfterSeconds = 30

// ValidateProbeWatchdogInput checks settings that somebody wants to save. Stored ones can
// have a shorter loss interval, because it was allowed before. They stay valid, and Timing
// uses the minimum.
func ValidateProbeWatchdogInput(s ProbeWatchdogSettings) error {
	if s.LostAfterSeconds < MinProbeLostAfterSeconds {
		return ErrValidation
	}
	return ValidateProbeWatchdogSettings(s)
}

// ValidateProbeWatchdogSettings checks the same bounds as the V1 wire contract.
// Disabled settings retain their dependencies for a later explicit enable.
func ValidateProbeWatchdogSettings(s ProbeWatchdogSettings) error {
	if s.Revision < 0 || s.LostAfterSeconds <= 0 || s.RecoverAfterSeconds <= 0 ||
		s.ResendInterval < 0 || int64(s.ResendInterval) > math.MaxInt64/int64(time.Minute) || len(s.NotificationIDs) > 1000 {
		return ErrValidation
	}
	ids := slices.Clone(s.NotificationIDs)
	slices.Sort(ids)
	for i, id := range ids {
		if id <= 0 || i > 0 && ids[i-1] == id {
			return ErrValidation
		}
	}
	return nil
}

// Timing retains the default suspect threshold. Short custom intervals become suspect
// halfway to loss, but never between two health frames that arrive in time: every frame
// would then start the recovery anew, and the alert would never be resolved.
func (s ProbeWatchdogSettings) Timing() ProbeWatchdogTiming {
	lost := time.Duration(max(s.LostAfterSeconds, MinProbeLostAfterSeconds)) * time.Second
	suspect := 45 * time.Second
	if lost <= suspect {
		suspect = max(lost/2, 20*time.Second)
	}
	return ProbeWatchdogTiming{SuspectAfter: suspect, LostAfter: lost, RecoverAfter: time.Duration(s.RecoverAfterSeconds) * time.Second}
}

// ProbeDisplay is authoritative probe metadata for source notification context.
// It contains no endpoint, credential, administrative or monitor identity.
type ProbeDisplay struct {
	Name     string
	Location string
}
