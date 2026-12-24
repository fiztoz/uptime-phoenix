package services

import (
	"context"
	"errors"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

// deliveryConfigAttempts bounds how often one claimed alert is re-evaluated when
// new settings are applied between its graph read and its final authorization.
const deliveryConfigAttempts = 3

// errDeliveryConfigMoved means the applied graph changed while an alert was being
// evaluated. It says nothing about the alert, which must not be retired for it.
var errDeliveryConfigMoved = errors.New("probe configuration changed during delivery authorization")

// retryMovedDeliveryConfig evaluates a claimed alert again against the newly
// applied graph. If settings keep changing, the claim is left to expire and a
// later pass reclaims the alert.
func retryMovedDeliveryConfig(deliver func() error) error {
	var err error
	for range deliveryConfigAttempts {
		if err = deliver(); !errors.Is(err, errDeliveryConfigMoved) {
			return err
		}
	}
	return err
}

// deliveryChannelUnchanged reports whether an alert queued under revision may be
// sent through the channel in the current graph. A probe configuration has one
// revision for everything it holds, so a different revision alone does not mean
// that this channel changed.
//
// Every retained configuration from the alert's origin to the current one must
// hold the same channel. Comparing only the two ends would revive an alert whose
// channel was disabled or pointed elsewhere and then restored. Missing or
// unreadable history cannot prove that, so the alert stays ineligible.
func deliveryChannelUnchanged(ctx context.Context, configs ports.EdgeConfigReader, current *domain.EdgeResolvedConfig, notificationID, revision int64) (bool, error) {
	channel, ok := current.Channels[notificationID]
	if !ok || channel.Notification == nil || !channel.Notification.Active {
		return false, nil
	}
	if channel.Version == revision {
		return true, nil
	}
	history, ok := configs.(ports.EdgeConfigHistoryReader)
	if !ok || revision < 1 || revision >= current.Metadata.Revision {
		return false, nil
	}
	for next := revision; next < current.Metadata.Revision; {
		previous, err := history.LoadFrom(ctx, next)
		if errors.Is(err, ports.ErrNotFound) || errors.Is(err, domain.ErrValidation) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if previous == nil || previous.Metadata.Revision < next || next == revision && previous.Metadata.Revision != revision {
			return false, nil
		}
		if previous.Metadata.Revision >= current.Metadata.Revision {
			break
		}
		if !domain.SameEdgeDeliveryChannel(previous, current, notificationID) {
			return false, nil
		}
		next = previous.Metadata.Revision + 1
	}
	return true, nil
}
