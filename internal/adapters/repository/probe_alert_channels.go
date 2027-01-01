package repository

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"math"
	"slices"

	"github.com/uptrace/bun"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

type probeAlertChannelSettingsModel struct {
	bun.BaseModel `bun:"table:probe_alert_channel_settings,alias:pacs"`
	ProbeID       string `bun:"probe_id,pk"`
	Revision      int64
}

type probeAlertChannelModel struct {
	bun.BaseModel  `bun:"table:probe_alert_channels,alias:pac"`
	ProbeID        string `bun:"probe_id,pk"`
	NotificationID int64  `bun:"notification_id,pk"`
	IncludeTarget  bool
}

// ProbeAlertChannelStore saves each remote probe's own alert channel list on
// either hub engine. Saving does not imply that the probe applied it.
type ProbeAlertChannelStore struct{ db *bun.DB }

// NewProbeAlertChannelStore creates the saved-list adapter.
func NewProbeAlertChannelStore(db *bun.DB) *ProbeAlertChannelStore {
	return &ProbeAlertChannelStore{db: db}
}

// Get returns the saved list, or an empty list at revision zero for a
// registered remote probe that never had one.
func (r *ProbeAlertChannelStore) Get(ctx context.Context, probeID string) (domain.ProbeAlertChannels, error) {
	var out domain.ProbeAlertChannels
	if r == nil || r.db == nil || !domain.ValidHubID(probeID) {
		return out, domain.ErrValidation
	}
	err := runConfigAuthorityTx(ctx, r.db, func(ctx context.Context, tx bun.Tx) error {
		if err := requireRemoteWatchdogRegistration(ctx, tx, probeID, false); err != nil {
			return err
		}
		var err error
		out, err = readProbeAlertChannels(ctx, tx, probeID)
		return err
	})
	if err != nil {
		return domain.ProbeAlertChannels{}, probeRegistryError(err)
	}
	return out, nil
}

// Replace atomically compares the list revision and replaces the whole list.
// A same-value retry at the current revision is a no-op. An empty list returns
// the probe to each monitor's channels.
func (r *ProbeAlertChannelStore) Replace(ctx context.Context, probeID string, expectedRevision int64, desired []domain.ProbeAlertChannel) (domain.ProbeAlertChannels, error) {
	return r.save(ctx, probeID, expectedRevision, desired, true)
}

// Restore saves the first list of a probe and returns ErrConflict when it
// already has one. A probe restored from a backup is disabled until it is
// enrolled again, so unlike Replace this also accepts a disabled probe; the
// list takes effect with the configuration it gets on enrollment.
func (r *ProbeAlertChannelStore) Restore(ctx context.Context, probeID string, channels []domain.ProbeAlertChannel) (domain.ProbeAlertChannels, error) {
	return r.save(ctx, probeID, 0, channels, false)
}

func (r *ProbeAlertChannelStore) save(ctx context.Context, probeID string, expectedRevision int64, desired []domain.ProbeAlertChannel, enabledOnly bool) (domain.ProbeAlertChannels, error) {
	var out domain.ProbeAlertChannels
	if r == nil || r.db == nil || !domain.ValidHubID(probeID) || domain.ValidateProbeAlertChannels(domain.ProbeAlertChannels{Revision: expectedRevision, Channels: desired}) != nil {
		return out, domain.ErrValidation
	}
	channels := append([]domain.ProbeAlertChannel{}, desired...)
	slices.SortFunc(channels, func(a, b domain.ProbeAlertChannel) int {
		return cmp.Compare(a.NotificationID, b.NotificationID)
	})
	err := runConfigAuthorityTx(ctx, r.db, func(ctx context.Context, tx bun.Tx) error {
		// Registration first, the same order as configuration publication. The
		// row lock also serializes the first write.
		if err := requireRemoteWatchdogRegistration(ctx, tx, probeID, enabledOnly); err != nil {
			return err
		}
		current, err := readProbeAlertChannels(ctx, tx, probeID)
		if err != nil {
			return err
		}
		if current.Revision != expectedRevision {
			return ports.ErrConflict
		}
		if slices.Equal(current.Channels, channels) {
			out = current
			return nil
		}
		if current.Revision == math.MaxInt64 {
			return ports.ErrConflict
		}
		ids := make([]int64, 0, len(channels))
		for _, channel := range channels {
			ids = append(ids, channel.NotificationID)
		}
		// A disabled channel is a valid saved choice. The link foreign key
		// arbitrates a concurrent channel deletion.
		if len(ids) > 0 {
			count, err := tx.NewSelect().Model((*NotificationModel)(nil)).Where("id IN (?)", bun.List(ids)).Count(ctx)
			if err != nil {
				return err
			}
			if count != int64(len(ids)) {
				return domain.ErrValidation
			}
		}
		settings := &probeAlertChannelSettingsModel{ProbeID: probeID, Revision: current.Revision + 1}
		if current.Revision == 0 {
			_, err = tx.NewInsert().Model(settings).Exec(ctx)
		} else {
			_, err = tx.NewUpdate().Model(settings).WherePK().Exec(ctx)
		}
		if err != nil {
			return err
		}
		if _, err := tx.NewDelete().Model((*probeAlertChannelModel)(nil)).Where("probe_id = ?", probeID).Exec(ctx); err != nil {
			return err
		}
		for _, channel := range channels {
			row := &probeAlertChannelModel{ProbeID: probeID, NotificationID: channel.NotificationID, IncludeTarget: channel.IncludeTarget}
			if _, err := tx.NewInsert().Model(row).Exec(ctx); err != nil {
				return err
			}
		}
		out = domain.ProbeAlertChannels{Revision: settings.Revision, Channels: channels}
		return nil
	})
	if err != nil {
		return domain.ProbeAlertChannels{}, probeRegistryError(err)
	}
	return out, nil
}

// ListProbesByChannel names the probes whose own list contains the channel.
// Deleted registrations keep their rows but no longer alert, so they are left out.
func (r *ProbeAlertChannelStore) ListProbesByChannel(ctx context.Context, notificationID int64) ([]domain.ProbeAlertChannelUse, error) {
	if r == nil || r.db == nil || notificationID <= 0 {
		return nil, domain.ErrValidation
	}
	var rows []struct {
		ID   string
		Name string
	}
	err := r.db.NewSelect().TableExpr("probe_alert_channels AS pac").ColumnExpr("p.id, p.name").
		Join("JOIN probes AS p ON p.id = pac.probe_id").
		Where("pac.notification_id = ? AND p.deleted_at IS NULL", notificationID).
		OrderExpr("p.name ASC, p.id ASC").Scan(ctx, &rows)
	if err != nil {
		return nil, err
	}
	out := make([]domain.ProbeAlertChannelUse, 0, len(rows))
	for _, row := range rows {
		out = append(out, domain.ProbeAlertChannelUse{ProbeID: row.ID, Name: row.Name})
	}
	return out, nil
}

func readProbeAlertChannels(ctx context.Context, tx bun.Tx, probeID string) (domain.ProbeAlertChannels, error) {
	out := domain.ProbeAlertChannels{Channels: []domain.ProbeAlertChannel{}}
	settings := new(probeAlertChannelSettingsModel)
	if err := tx.NewSelect().Model(settings).Where("probe_id = ?", probeID).Scan(ctx); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return out, nil
		}
		return out, err
	}
	rows, err := configSourceRows[probeAlertChannelModel](ctx, tx.NewSelect().Where("probe_id = ?", probeID).Order("notification_id ASC"), configSourceDependencies)
	if err != nil {
		return out, err
	}
	out.Revision = settings.Revision
	for _, row := range rows {
		out.Channels = append(out.Channels, domain.ProbeAlertChannel{NotificationID: row.NotificationID, IncludeTarget: row.IncludeTarget})
	}
	return out, domain.ValidateProbeAlertChannels(out)
}
