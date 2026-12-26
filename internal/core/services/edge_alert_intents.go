package services

import (
	"fmt"
	"slices"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

// alertIntents queues one alert for an incident per linked channel that is
// active. A channel missing from the accepted graph is a defect, not a reason to
// skip silently.
func alertIntents(config *domain.EdgeResolvedConfig, links []domain.MonitorNotification, incident *domain.RegionalIncident, eventKind string, at time.Time, newID func() (string, error)) ([]domain.DeliveryIntent, error) {
	var intents []domain.DeliveryIntent
	for _, link := range links {
		channel, exists := config.Channels[link.NotificationID]
		if !exists || channel.Notification == nil {
			return nil, fmt.Errorf("alert channel %d is absent from the accepted graph: %w", link.NotificationID, domain.ErrValidation)
		}
		if !channel.Notification.Active {
			continue
		}
		id, err := newID()
		if err != nil {
			return nil, err
		}
		intents = append(intents, domain.DeliveryIntent{
			DeliveryID: id, SourceAlertID: incident.SourceAlertID, SourceTransitionVersion: incident.TransitionVersion,
			ProbeID: incident.ProbeID, NotificationID: link.NotificationID, NotificationVersion: channel.Version,
			EventKind: eventKind, AvailableAt: at,
		})
	}
	return intents, nil
}

// droppedLinks keeps the links to channels where an alert was dropped before it
// was sent. The delivery worker drops an alert when a maintenance window starts
// or its channel changes, and never sends that alert later: by then it may be
// wrong. A check that still finds the problem raises a new one instead. If no channel was
// told, all links are due: the monitor may have other channels by now.
func droppedLinks(links []domain.MonitorNotification, dropped []int64, nobodyTold bool) []domain.MonitorNotification {
	if nobodyTold {
		return links
	}
	return slices.DeleteFunc(slices.Clone(links), func(link domain.MonitorNotification) bool {
		return !slices.Contains(dropped, link.NotificationID)
	})
}
