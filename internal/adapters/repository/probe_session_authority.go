package repository

import (
	"context"
	"time"

	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

type replaySessionAuthority struct {
	stream probeStreamModel
	lease  probeSessionModel
	now    time.Time
}

func (s *ProbeReplayStore) lockReplaySession(ctx context.Context, tx bun.Tx, session domain.ProbeReplaySession) (replaySessionAuthority, error) {
	if err := lockReplayRegistrations(ctx, tx, session.ProbeID); err != nil {
		return replaySessionAuthority{}, err
	}
	return lockProbeSession(ctx, tx, session, s.protector.KeyHash(session.HubID))
}

// lockReplayRegistrations takes this remote probe's row before the local one, in probe-id
// order (canonical UUIDs sort before "local"), as assignment replacement does.
func lockReplayRegistrations(ctx context.Context, tx bun.Tx, probeID string) error {
	if tx.Dialect().Name() == dialect.MySQL {
		if _, err := tx.ExecContext(ctx, "UPDATE probes SET id = id WHERE id = ?", probeID); err != nil {
			return err
		}
	}
	return lockLocalRegistration(ctx, tx)
}

// lockLocalRegistration takes the shared lock on the local registration that storing a
// result needs anyway: observations, states and dirty buckets refer to that row, so their
// foreign key checks lock it. Requested there, after the assignment and history locks, it
// inverts the order of monitor create, local configuration activation and every other
// writer that locks the registration first, and InnoDB ends one side with 1213.
func lockLocalRegistration(ctx context.Context, tx bun.Tx) error {
	if tx.Dialect().Name() != dialect.MySQL {
		return nil
	}
	var id string
	return tx.NewRaw("SELECT id FROM probes WHERE id = ? LOCK IN SHARE MODE", domain.LocalProbeID).Scan(ctx, &id)
}

// lockProbeSession is shared by replay and command writes; callers retain these
// locks through commit and check the DB clock again after their final write.
func lockProbeSession(ctx context.Context, tx bun.Tx, session domain.ProbeReplaySession, keyHash string) (replaySessionAuthority, error) {
	if _, err := tx.ExecContext(ctx, "UPDATE probes SET id = id WHERE id = ?", session.ProbeID); err != nil {
		return replaySessionAuthority{}, err
	}
	var registration probeRegistrationModel
	if err := tx.NewSelect().Model(&registration).Where("id = ?", session.ProbeID).Scan(ctx); err != nil {
		return replaySessionAuthority{}, err
	}
	if !registration.Enabled || registration.RevokedAt != nil || registration.DeletedAt != nil || registration.Kind != domain.ProbeKindRemote {
		return replaySessionAuthority{}, ports.ErrConflict
	}
	if err := requireNoStreamReset(ctx, tx, session.ProbeID, false); err != nil {
		return replaySessionAuthority{}, err
	}
	now, err := replayDatabaseTime(ctx, tx)
	if err != nil {
		return replaySessionAuthority{}, err
	}
	lease, err := readProbeSession(ctx, tx, session.ProbeID)
	if err != nil {
		return replaySessionAuthority{}, err
	}
	if lease.OwnerID != session.OwnerID || lease.Generation != session.ConnectionGeneration || lease.LeaseUntil <= now.Unix() {
		return replaySessionAuthority{}, ports.ErrConflict
	}
	var connection probeConnectionRow
	if err := tx.NewSelect().Model(&connection).Where("probe_id = ?", session.ProbeID).Scan(ctx); err != nil {
		return replaySessionAuthority{}, err
	}
	if connection.HubID != session.HubID || connection.StreamID != session.StreamID {
		return replaySessionAuthority{}, ports.ErrConflict
	}
	var installation probeInstallationModel
	if err := tx.NewSelect().Model(&installation).Where("id = 1").Scan(ctx); err != nil {
		return replaySessionAuthority{}, err
	}
	if installation.HubID != session.HubID || installation.KeyHash != keyHash {
		return replaySessionAuthority{}, domain.ErrProbeKeyMismatch
	}
	var stream probeStreamModel
	if err := tx.NewSelect().Model(&stream).Where("probe_id = ? AND stream_id = ?", session.ProbeID, session.StreamID).Scan(ctx); err != nil {
		return replaySessionAuthority{}, err
	}
	if stream.RetiredAt != nil {
		return replaySessionAuthority{}, ports.ErrConflict
	}
	return replaySessionAuthority{stream: stream, lease: lease, now: now}, nil
}
