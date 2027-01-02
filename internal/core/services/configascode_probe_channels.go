package services

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

// ErrConfigProbeChannelsChanged reports that somebody else saved a probe's
// alert channels while a document was being applied. Applying it again works
// from the new list.
var ErrConfigProbeChannelsChanged = errors.New("the alert channels changed while the document was applied; plan and apply it again")

// ConfigProbeChannelStore reads and replaces each remote probe's own alert
// channel list. Replace refuses a disabled probe. Restore saves the first list
// of a probe, also of a disabled one.
type ConfigProbeChannelStore interface {
	ProbeAlertChannelStore
	Replace(ctx context.Context, probeID string, expectedRevision int64, channels []domain.ProbeAlertChannel) (domain.ProbeAlertChannels, error)
}

// SetProbeAlertChannels attaches the store of each probe's own alert channels,
// so that `alert_channels` of a probe declaration can be planned and applied.
func (s *ConfigService) SetProbeAlertChannels(store ConfigProbeChannelStore) {
	s.probeChannels = store
}

func declaresProbeChannels(doc *ConfigDocument) bool {
	return slices.ContainsFunc(doc.Spec.Probes, func(p ConfigProbe) bool { return p.AlertChannels != nil })
}

// validateProbeChannels checks one declared list against the document.
func validateProbeChannels(p ConfigProbe, known func(notification string) bool) []string {
	if p.AlertChannels == nil {
		return nil
	}
	var errs []string
	if len(*p.AlertChannels) > domain.MaxProbeAlertChannels {
		errs = append(errs, fmt.Sprintf("probe %s: more than %d alert channels", p.Key, domain.MaxProbeAlertChannels))
	}
	seen := make(map[string]bool, len(*p.AlertChannels))
	for _, channel := range *p.AlertChannels {
		switch {
		case channel.Notification == "":
			errs = append(errs, "probe "+p.Key+": alert channel without a notification key")
		case !known(channel.Notification):
			errs = append(errs, "probe "+p.Key+": unknown notification key "+channel.Notification)
		case seen[channel.Notification]:
			errs = append(errs, "probe "+p.Key+": duplicate alert channel "+channel.Notification)
		}
		seen[channel.Notification] = true
	}
	return errs
}

// resolveProbeChannels maps a declared list onto live channel IDs. The second
// result is false while one of the channels still has to be created.
func (s *ConfigService) resolveProbeChannels(ctx context.Context, declared []ConfigProbeAlertChannel) ([]domain.ProbeAlertChannel, bool, error) {
	channels := make([]domain.ProbeAlertChannel, 0, len(declared))
	for _, d := range declared {
		n, err := liveConfigResource(ctx, s.keys, domain.ConfigResourceNotification, d.Notification, s.notifications.GetByID)
		if isNotFound(err) {
			return nil, false, nil
		}
		if err != nil {
			return nil, false, err
		}
		include := domain.DefaultIncludeTarget
		if d.IncludeTarget != nil {
			include = *d.IncludeTarget
		}
		channels = append(channels, domain.ProbeAlertChannel{NotificationID: n.ID, IncludeTarget: include})
	}
	return channels, true, nil
}

// planProbeChannels compares every declared list with the saved one. Only a
// probe that declares a list is managed. A change that the store would refuse
// makes the plan invalid, so that Apply writes nothing at all.
func (s *ConfigService) planProbeChannels(ctx context.Context, doc *ConfigDocument, enabled map[string]bool, plan *ConfigPlan, add func(kind, key string, action ConfigChangeAction)) error {
	for _, p := range doc.Spec.Probes {
		if p.AlertChannels == nil {
			continue
		}
		var saved domain.ProbeAlertChannels
		existing, err := s.lookupProbe(ctx, p.Key)
		if err != nil && !isNotFound(err) {
			return err
		}
		if err == nil {
			if saved, err = s.probeChannels.Get(ctx, existing.ID); err != nil {
				return fmt.Errorf("alert channels of probe %s: %w", p.Key, err)
			}
		}
		desired, complete, err := s.resolveProbeChannels(ctx, *p.AlertChannels)
		if err != nil {
			return err
		}
		if complete && probeChannelsEqual(saved.Channels, desired) {
			add("probe_alert_channels", p.Key, ConfigActionUnchanged)
			continue
		}
		if !enabled[p.Key] && saved.Revision > 0 {
			plan.Errors = append(plan.Errors, "probe "+p.Key+" is disabled; enable it before changing its alert channels")
			plan.Valid = false
		}
		if len(saved.Channels) == 0 {
			add("probe_alert_channels", p.Key, ConfigActionCreate)
		} else {
			add("probe_alert_channels", p.Key, ConfigActionUpdate)
		}
	}
	return nil
}

// syncProbeChannels saves every declared list that differs from the saved one.
// Probes and channels of the document exist by now.
func (s *ConfigService) syncProbeChannels(ctx context.Context, doc *ConfigDocument) error {
	for _, p := range doc.Spec.Probes {
		if p.AlertChannels == nil {
			continue
		}
		live, err := s.lookupProbe(ctx, p.Key)
		if err != nil {
			return fmt.Errorf("alert channels of probe %s: %w", p.Key, err)
		}
		desired, complete, err := s.resolveProbeChannels(ctx, *p.AlertChannels)
		if err != nil {
			return fmt.Errorf("alert channels of probe %s: %w", p.Key, err)
		}
		if !complete {
			return fmt.Errorf("alert channels of probe %s: a channel is missing: %w", p.Key, domain.ErrValidation)
		}
		saved, err := s.probeChannels.Get(ctx, live.ID)
		if err != nil {
			return fmt.Errorf("alert channels of probe %s: %w", p.Key, err)
		}
		if probeChannelsEqual(saved.Channels, desired) {
			continue
		}
		switch {
		case live.Enabled:
			_, err = s.probeChannels.Replace(ctx, live.ID, saved.Revision, desired)
		case saved.Revision == 0:
			// The first list of a probe that is not enrolled yet.
			_, err = s.probeChannels.Restore(ctx, live.ID, desired)
		default:
			// The plan refused this already, unless the probe was disabled since.
			return fmt.Errorf("probe %s is disabled; enable it before changing its alert channels: %w", p.Key, domain.ErrValidation)
		}
		if errors.Is(err, ports.ErrConflict) {
			return fmt.Errorf("probe %s: %w", p.Key, ErrConfigProbeChannelsChanged)
		}
		if err != nil {
			return fmt.Errorf("alert channels of probe %s: %w", p.Key, err)
		}
	}
	return nil
}

// exportProbeChannels declares a probe's saved list by channel key. A list
// travels only when the document holds every channel on it: applying part of a
// list would take the missing channels off the probe. Nil leaves it unmanaged.
func (s *ConfigService) exportProbeChannels(ctx context.Context, p domain.Probe, exported map[int64]string) (*[]ConfigProbeAlertChannel, error) {
	if s.probeChannels == nil {
		return nil, nil
	}
	saved, err := s.probeChannels.Get(ctx, p.ID)
	if err != nil {
		return nil, fmt.Errorf("config export: alert channels of probe %s: %w", p.Key, err)
	}
	if len(saved.Channels) == 0 {
		return nil, nil
	}
	list := make([]ConfigProbeAlertChannel, 0, len(saved.Channels))
	for _, channel := range saved.Channels {
		key, ok := exported[channel.NotificationID]
		if !ok {
			return nil, nil
		}
		include := channel.IncludeTarget
		list = append(list, ConfigProbeAlertChannel{Notification: key, IncludeTarget: &include})
	}
	return &list, nil
}

// probeChannelsEqual ignores the order, which has no meaning on a probe's list.
func probeChannelsEqual(a, b []domain.ProbeAlertChannel) bool {
	byID := func(x, y domain.ProbeAlertChannel) int { return cmp.Compare(x.NotificationID, y.NotificationID) }
	return slices.Equal(slices.SortedFunc(slices.Values(a), byID), slices.SortedFunc(slices.Values(b), byID))
}
