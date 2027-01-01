package repository_test

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

// A probe that comes from a backup is disabled until it is enrolled again. Its
// saved alert settings have to be there by then, and a second restore must not
// replace what was changed since.
func TestProbeAlertSettingsRestoreOnDisabledProbe(t *testing.T) {
	type channelRestorer interface {
		Restore(ctx context.Context, probeID string, channels []domain.ProbeAlertChannel) (domain.ProbeAlertChannels, error)
	}
	type watchdogRestorer interface {
		Restore(ctx context.Context, probeID string, settings domain.ProbeWatchdogSettings) (domain.ProbeWatchdogSettings, error)
	}
	for _, engine := range []string{"sqlite", "mariadb"} {
		t.Run(engine, func(t *testing.T) {
			f := newProbeRegistryFixture(t, engine)
			ctx := t.Context()
			restored := domain.Probe{ID: probeRegistryID1, Key: "us-east", Name: "US East", Kind: domain.ProbeKindRemote}
			if err := f.registry.Create(ctx, &restored); err != nil {
				t.Fatal(err)
			}
			channel := f.notification(t, f.user(t))
			channels := repository.NewProbeAlertChannelStore(f.db)
			watchdog := repository.NewProbeWatchdogSettingsStore(f.db)
			channelStore, okC := any(channels).(channelRestorer)
			watchdogStore, okW := any(watchdog).(watchdogRestorer)
			if !okC || !okW {
				t.Fatal("the stores cannot restore settings")
			}

			list := []domain.ProbeAlertChannel{{NotificationID: channel, IncludeTarget: true}}
			if saved, err := channelStore.Restore(ctx, restored.ID, list); err != nil || saved.Revision != 1 {
				t.Fatalf("restore channels: %+v %v", saved, err)
			}
			settings := domain.ProbeWatchdogSettings{Enabled: true, LostAfterSeconds: 120, RecoverAfterSeconds: 60, ResendInterval: 5, NotificationIDs: []int64{channel}}
			if saved, err := watchdogStore.Restore(ctx, restored.ID, settings); err != nil || saved.Revision != 1 {
				t.Fatalf("restore lost-connection settings: %+v %v", saved, err)
			}
			gotChannels, err := channels.Get(ctx, restored.ID)
			if err != nil || !reflect.DeepEqual(gotChannels.Channels, list) {
				t.Fatalf("channels = %+v %v", gotChannels, err)
			}
			settings.Revision = 1
			if got, err := watchdog.Get(ctx, restored.ID); err != nil || !reflect.DeepEqual(got, settings) {
				t.Fatalf("lost-connection settings = %+v %v", got, err)
			}

			if _, err := channelStore.Restore(ctx, restored.ID, nil); !errors.Is(err, ports.ErrConflict) {
				t.Errorf("second restore of channels: %v", err)
			}
			settings.LostAfterSeconds = 300
			if _, err := watchdogStore.Restore(ctx, restored.ID, settings); !errors.Is(err, ports.ErrConflict) {
				t.Errorf("second restore of lost-connection settings: %v", err)
			}
			// Editing a disabled probe stays refused.
			if _, err := channels.Replace(ctx, restored.ID, 1, nil); !errors.Is(err, ports.ErrConflict) {
				t.Errorf("edit of a disabled probe: %v", err)
			}
		})
	}
}
