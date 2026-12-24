package domain

// MaxProbeAlertChannels matches the V1 snapshot bound on one dependency list.
const MaxProbeAlertChannels = 1000

// ProbeAlertChannel is one channel on a probe's own alert list. IncludeTarget
// has the same meaning as on a monitor's channel link.
type ProbeAlertChannel struct {
	NotificationID int64
	IncludeTarget  bool
}

// ProbeAlertChannels is saved operator intent: the channels a remote probe
// alerts instead of each monitor's own. An empty list means the probe has no
// list and uses the monitor's channels. Deleting the last channel therefore
// falls back to those channels and never silences the probe. Revision fences
// edits; the complete snapshot revision versions what the probe executes.
type ProbeAlertChannels struct {
	Revision int64
	Channels []ProbeAlertChannel
}

// ProbeAlertChannelUse names one probe whose own list contains a channel.
type ProbeAlertChannelUse struct {
	ProbeID string
	Name    string
}

// ValidateProbeAlertChannels checks bounds and channel identities.
func ValidateProbeAlertChannels(s ProbeAlertChannels) error {
	if s.Revision < 0 || len(s.Channels) > MaxProbeAlertChannels {
		return ErrValidation
	}
	seen := make(map[int64]bool, len(s.Channels))
	for _, channel := range s.Channels {
		if channel.NotificationID <= 0 || seen[channel.NotificationID] {
			return ErrValidation
		}
		seen[channel.NotificationID] = true
	}
	return nil
}

// LinksFor resolves the direct channel links one assignment uses on this probe.
// The probe's list replaces the monitor's links. A monitor with no links stays
// silent, so setting a list never starts alerts for a monitor that was left
// quiet or alerts only through its folder.
func (s ProbeAlertChannels) LinksFor(monitorID int64, own []MonitorNotification) []MonitorNotification {
	if len(s.Channels) == 0 || len(own) == 0 {
		return own
	}
	links := make([]MonitorNotification, 0, len(s.Channels))
	for _, channel := range s.Channels {
		links = append(links, MonitorNotification{MonitorID: monitorID, NotificationID: channel.NotificationID, IncludeTarget: channel.IncludeTarget})
	}
	return links
}
