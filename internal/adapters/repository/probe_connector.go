package repository

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

type probeSessionModel struct {
	bun.BaseModel `bun:"table:probe_sessions,alias:ps"`
	ProbeID       string `bun:",pk"`
	OwnerID       string
	Generation    int64
	LeaseUntil    int64
	Connected     bool
}

func (m probeSessionModel) lease() domain.ProbeConnectorLease {
	return domain.ProbeConnectorLease{ProbeID: m.ProbeID, OwnerID: m.OwnerID, Generation: m.Generation, LeaseUntil: time.Unix(m.LeaseUntil, 0).UTC(), Connected: m.Connected}
}

// ProbeConnectorStore serializes connection ownership using the hub DB clock.
type ProbeConnectorStore struct{ db *bun.DB }

var _ ports.ProbeConnectorLeaseRepository = (*ProbeConnectorStore)(nil)
var _ ports.ProbeConnectorContactRecorder = (*ProbeConnectorStore)(nil)

// NewProbeConnectorStore supports either hub SQL adapter.
func NewProbeConnectorStore(db *bun.DB) *ProbeConnectorStore { return &ProbeConnectorStore{db: db} }

func (s *ProbeConnectorStore) transaction(ctx context.Context, probeID string, action func(context.Context, bun.Tx, bool, int64) error) error {
	if !validRemoteProbeID(probeID) {
		return domain.ErrValidation
	}
	err := retryConnectorDeadlock(ctx, func() error {
		return s.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			// Same probe-before-dependent-rows lock order as registry/configuration.
			if _, err := tx.ExecContext(ctx, "UPDATE probes SET id = id WHERE id = ?", probeID); err != nil {
				return err
			}
			var probe probeRegistrationModel
			q := tx.NewSelect().Model(&probe).Where("id = ?", probeID)
			if tx.Dialect().Name() == dialect.MySQL {
				q = q.For("UPDATE")
			}
			if err := q.Scan(ctx); err != nil {
				return err
			}
			if probe.Kind != domain.ProbeKindRemote {
				return domain.ErrValidation
			}
			query := "SELECT unixepoch()"
			if tx.Dialect().Name() == dialect.MySQL {
				query = "SELECT UNIX_TIMESTAMP()"
			}
			var now int64
			if err := tx.NewRaw(query).Scan(ctx, &now); err != nil {
				return err
			}
			// Reset preparation revokes effective admission without changing the
			// operator's enabled preference. Release callbacks can still clean up.
			enabled := probe.Enabled && probe.RevokedAt == nil && probe.DeletedAt == nil
			if err := requireNoStreamReset(ctx, tx, probeID, false); err != nil {
				if !errors.Is(err, ports.ErrConflict) {
					return err
				}
				enabled = false
			}
			return action(ctx, tx, enabled, now)
		})
	})
	if err != nil {
		return fmt.Errorf("probe connector transaction: %w", probeRegistryError(err))
	}
	return nil
}

func readProbeSession(ctx context.Context, tx bun.Tx, probeID string) (probeSessionModel, error) {
	var row probeSessionModel
	q := tx.NewSelect().Model(&row).Where("probe_id = ?", probeID)
	if tx.Dialect().Name() == dialect.MySQL {
		q = q.For("UPDATE")
	}
	err := q.Scan(ctx)
	return row, err
}

// AcquireConnector is the legacy acquisition path for a probe not yet adopted
// by a runtime owner. Adopted probes require AcquireRuntimeConnector.
func (s *ProbeConnectorStore) AcquireConnector(ctx context.Context, probeID, ownerID string) (domain.ProbeConnectorLease, error) {
	if !domain.ValidHubID(ownerID) {
		return domain.ProbeConnectorLease{}, domain.ErrValidation
	}
	var result domain.ProbeConnectorLease
	err := s.transaction(ctx, probeID, func(ctx context.Context, tx bun.Tx, enabled bool, now int64) error {
		if !enabled {
			return ports.ErrConflict
		}
		// Once adopted, every subsequent attempt must present the runtime epoch.
		if _, err := readProbeRuntime(ctx, tx, probeID); !errors.Is(err, sql.ErrNoRows) {
			if err != nil {
				return err
			}
			return ports.ErrConflict
		}
		var err error
		result, err = acquireProbeConnector(ctx, tx, probeID, ownerID, now, now+60)
		return err
	})
	if err != nil {
		return domain.ProbeConnectorLease{}, err
	}
	return result, nil
}

func acquireProbeConnector(ctx context.Context, tx bun.Tx, probeID, ownerID string, now, until int64) (domain.ProbeConnectorLease, error) {
	row, err := readProbeSession(ctx, tx, probeID)
	missing := errors.Is(err, sql.ErrNoRows)
	if err != nil && !missing {
		return domain.ProbeConnectorLease{}, err
	}
	if !missing && (row.LeaseUntil > now && row.OwnerID != ownerID || row.Generation == math.MaxInt64) {
		return domain.ProbeConnectorLease{}, ports.ErrConflict
	}
	row = probeSessionModel{ProbeID: probeID, OwnerID: ownerID, Generation: row.Generation + 1, LeaseUntil: min(now+60, until)}
	if missing {
		_, err = tx.NewInsert().Model(&row).Exec(ctx)
	} else {
		if _, err = tx.NewUpdate().Model(&row).WherePK().Exec(ctx); err != nil {
			return domain.ProbeConnectorLease{}, err
		}
		// A new generation proves nothing about the peer's build. Clear the
		// previous generation's running-version evidence so it can never be
		// read as belonging to the connection that just took over. The
		// probe-reported queue (092) deliberately keeps its frozen value.
		_, err = tx.ExecContext(ctx, "UPDATE probe_sessions SET reported_agent_version = NULL, reported_stream_id = NULL, reported_generation = NULL WHERE probe_id = ?", probeID)
	}
	return row.lease(), err
}

func matchesProbeSession(row probeSessionModel, lease domain.ProbeConnectorLease) bool {
	return row.OwnerID == lease.OwnerID && row.Generation == lease.Generation && lease.Generation > 0
}

// RenewConnector retains the fence only while the prior lease is still alive.
func (s *ProbeConnectorStore) RenewConnector(ctx context.Context, lease domain.ProbeConnectorLease) (domain.ProbeConnectorLease, error) {
	var result domain.ProbeConnectorLease
	err := s.transaction(ctx, lease.ProbeID, func(ctx context.Context, tx bun.Tx, enabled bool, now int64) error {
		row, err := readProbeSession(ctx, tx, lease.ProbeID)
		if err != nil {
			return err
		}
		if !enabled || !matchesProbeSession(row, lease) || row.LeaseUntil <= now {
			return ports.ErrConflict
		}
		row.LeaseUntil, err = connectorLeaseDeadline(ctx, tx, row, now)
		if err != nil {
			return err
		}
		if _, err := tx.NewUpdate().Model(&row).WherePK().Exec(ctx); err != nil {
			return err
		}
		result = row.lease()
		return nil
	})
	if err != nil {
		return domain.ProbeConnectorLease{}, err
	}
	return result, nil
}

// ReleaseConnector retains its generation so a stale owner can never reuse it.
func (s *ProbeConnectorStore) ReleaseConnector(ctx context.Context, lease domain.ProbeConnectorLease) error {
	return s.transaction(ctx, lease.ProbeID, func(ctx context.Context, tx bun.Tx, _ bool, _ int64) error {
		row, err := readProbeSession(ctx, tx, lease.ProbeID)
		if err != nil {
			return err
		}
		if !matchesProbeSession(row, lease) {
			return ports.ErrConflict
		}
		row.OwnerID, row.LeaseUntil, row.Connected = "", 0, false
		_, err = tx.NewUpdate().Model(&row).WherePK().Exec(ctx)
		return err
	})
}

// SetConnectorConnected ignores neither expired nor stale close callbacks.
func (s *ProbeConnectorStore) SetConnectorConnected(ctx context.Context, lease domain.ProbeConnectorLease, connected bool) error {
	return s.transaction(ctx, lease.ProbeID, func(ctx context.Context, tx bun.Tx, enabled bool, now int64) error {
		row, err := readProbeSession(ctx, tx, lease.ProbeID)
		if err != nil {
			return err
		}
		if !matchesProbeSession(row, lease) || row.LeaseUntil <= now || connected && !enabled {
			return ports.ErrConflict
		}
		row.Connected = connected
		if _, err := tx.NewUpdate().Model(&row).WherePK().Exec(ctx); err != nil {
			return err
		}
		if connected {
			at, err := replayDatabaseTime(ctx, tx)
			if err != nil {
				return err
			}
			at = at.UTC().Truncate(time.Microsecond)
			if _, err := tx.NewUpdate().Model((*probeCommandRow)(nil)).
				Set("next_attempt_at = ?", at).
				Where("probe_id = ? AND remote_confirmed = ? AND status = ? AND next_attempt_at > ?", lease.ProbeID, false, "pending", at).
				Exec(ctx); err != nil {
				return err
			}
		}
		return nil
	})
}

// RecordConnectorContact stamps hub-observed contact with the hub DB clock for
// the exact live session generation. A stale owner, an older generation or an
// expired lease is refused with ports.ErrConflict, and the stored value never
// moves backward, so neither a superseded hub nor a skewed retry can rewrite it.
// It does not require the registration to be enabled: contact is evidence, not
// admission. Release and acquisition leave the contact column untouched, so the
// value freezes while the probe is disconnected.
//
// A usable queue report is stored in the same statement, with the same hub
// clock (#157), so it shares the contact fence: a stale session cannot write
// it and it never moves backward. An unusable report still stamps contact and
// leaves the queue columns unchanged. Health validation allows an oldest time
// whose UTC microsecond is not positive; rejecting the whole update froze last
// seen while the probe kept sending those frames.
//
// Running-version evidence (the validated hello's bounded build text, stream
// identity and connector generation) is stored in that same statement too, so
// it can only be written by the live generation and only advances with contact.
// It is stored only when the report names this exact generation, the version is
// bounded visible ASCII and that stream is still the probe's active enrollment
// stream in this transaction (a confirmed stream reset rewrites the active
// stream). Otherwise contact is stamped and the evidence is left absent, so a
// stale or foreign report can never be attributed to the current connection.
// Acquisition clears the columns, so no generation inherits its predecessor's
// report; release freezes them like the queue, and readers must still join the
// columns to the live connection and an unexpired lease.
func (s *ProbeConnectorStore) RecordConnectorContact(ctx context.Context, lease domain.ProbeConnectorLease, report domain.ProbeQueueReport) error {
	oldest, usable := acceptedQueueReport(report)
	running, versioned := acceptedRunningVersion(report.Running, lease)
	return s.transaction(ctx, lease.ProbeID, func(ctx context.Context, tx bun.Tx, _ bool, now int64) error {
		row, err := readProbeSession(ctx, tx, lease.ProbeID)
		if err != nil {
			return err
		}
		if !matchesProbeSession(row, lease) || row.LeaseUntil <= now || now <= 0 {
			return ports.ErrConflict
		}
		accepted := versioned
		if accepted {
			if accepted, err = activeProbeStream(ctx, tx, lease.ProbeID, running.StreamID); err != nil {
				return err
			}
		}
		sets := []string{"last_contact_at = ?"}
		args := []any{now}
		if usable {
			sets = append(sets, "reported_queue_bytes = ?", "reported_oldest_queued_at = ?", "queue_reported_at = ?")
			args = append(args, report.QueueBytes, oldest, now)
		}
		if accepted {
			sets = append(sets, "reported_agent_version = ?", "reported_stream_id = ?", "reported_generation = ?")
			args = append(args, running.AgentVersion, running.StreamID, running.Generation)
		}
		args = append(args, lease.ProbeID, lease.OwnerID, lease.Generation, now)
		_, err = tx.ExecContext(ctx, "UPDATE probe_sessions SET "+strings.Join(sets, ", ")+" WHERE probe_id = ? AND owner_id = ? AND generation = ? AND (last_contact_at IS NULL OR last_contact_at < ?)", args...)
		return err
	})
}

// acceptedRunningVersion reports whether a contact report carries running-version
// evidence this lease may persist. Evidence must name the exact leased
// generation and a bounded visible-ASCII version; a zero report is simply
// unreported. The active-stream check needs the transaction and happens at write
// time.
func acceptedRunningVersion(running domain.ProbeRunningVersion, lease domain.ProbeConnectorLease) (domain.ProbeRunningVersion, bool) {
	if lease.Generation <= 0 || running.Generation != lease.Generation {
		return domain.ProbeRunningVersion{}, false
	}
	if !domain.ValidReportedAgentVersion(running.AgentVersion) || !domain.ValidHubID(running.StreamID) {
		return domain.ProbeRunningVersion{}, false
	}
	return running, true
}

// activeProbeStream reports whether streamID is still the probe's active
// enrollment stream in this transaction. A confirmed stream reset rewrites that
// column, so evidence recorded for a retired stream is refused rather than
// misattributed to the connection that replaced it.
func activeProbeStream(ctx context.Context, tx bun.Tx, probeID, streamID string) (bool, error) {
	var count int
	if err := tx.NewRaw("SELECT COUNT(*) FROM probe_connections WHERE probe_id = ? AND stream_id = ? AND state = 'active'", probeID, streamID).Scan(ctx, &count); err != nil {
		return false, err
	}
	return count == 1, nil
}

// acceptedQueueReport reports whether the probe's queue statement can be stored.
// An empty queue (zero bytes, no oldest time) is usable. A non-positive oldest
// microsecond is not: diagnostics only surface an oldest time above zero, so
// storing one would publish a queue whose bytes and oldest time disagree.
func acceptedQueueReport(report domain.ProbeQueueReport) (oldest *int64, ok bool) {
	if report.QueueBytes < 0 || (report.QueueBytes == 0) != (report.OldestQueuedAt == nil) {
		return nil, false
	}
	if report.OldestQueuedAt == nil {
		return nil, true
	}
	micros := report.OldestQueuedAt.UTC().UnixMicro()
	if micros <= 0 {
		return nil, false
	}
	return &micros, true
}
