package repository

import (
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"strings"
	"time"

	"github.com/uptrace/bun"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

// ProbeUpgradeStore serializes upgrade authority on the original install row.
type ProbeUpgradeStore struct{ db *bun.DB }

// NewProbeUpgradeStore binds the upgrade journal to the shared hub database.
func NewProbeUpgradeStore(db *bun.DB) *ProbeUpgradeStore { return &ProbeUpgradeStore{db} }

type upgradeRow struct {
	bun.BaseModel                                          `bun:"table:probe_systemd_upgrades,alias:u"`
	ID                                                     int64 `bun:"id,pk,autoincrement"`
	UpgradeID, OperationID, OwnerID, ProbeID, StreamID     string
	RequestedBy, BaselineGeneration                        int64
	PreviousVersion, PreviousSHA, TargetVersion, TargetSHA string
	PreviousSize, TargetSize, DeadlineUs                   int64
	State                                                  string
	Nonce                                                  *string
}

// upgradeInstallComplete reports whether every install step was applied. The
// install deadline limits the installation, not the life of the probe: reading
// a finished install after that deadline still records it as interrupted, and
// the file check in front of every upgrade is such a read. Whether the probe is
// enrolled and live is checked separately, by upgradeEnrollment and upgradeLive.
func upgradeInstallComplete(op domain.ProbeInstallOperation) bool {
	switch {
	case op.State == domain.ProbeInstallResourcesReady:
		return true
	case op.State != domain.ProbeInstallInterrupted || op.ErrorCode != "deadline_expired":
		return false
	}
	for _, r := range op.Resources {
		if r.State != domain.ProbeInstallResourceApplied {
			return false
		}
	}
	return len(op.Resources) > 0
}

func upgradeStage(g probeInstallGraph) (domain.ProbeBinaryStageIntent, error) {
	var zero domain.ProbeBinaryStageIntent
	op, err := g.receipt()
	if err != nil {
		return zero, err
	}
	if !upgradeInstallComplete(op) || op.Identity.Mode != domain.ProbeInstallSystemd {
		return zero, ports.ErrConflict
	}
	for _, r := range op.Resources {
		if r.Spec.Kind == "artifact_directory" && r.State == domain.ProbeInstallResourceApplied {
			i := domain.ProbeBinaryStageIntent{Identity: op.Identity, OwnerID: op.OwnerID, AttemptID: r.AttemptID}
			if i.Valid() {
				return i, nil
			}
		}
	}
	return zero, ports.ErrConflict
}
func (r upgradeRow) operation(stage domain.ProbeBinaryStageIntent) (*domain.ProbeUpgradeOperation, error) {
	arch := stage.Identity.Binary.Architecture
	i := domain.ProbeUpgradeIntent{Stage: stage, Previous: domain.ProbeBinaryPin{Version: r.PreviousVersion, Architecture: arch, SHA256: r.PreviousSHA, Size: r.PreviousSize}, Target: domain.ProbeBinaryPin{Version: r.TargetVersion, Architecture: arch, SHA256: r.TargetSHA, Size: r.TargetSize}, OwnerID: r.OwnerID, ProbeID: r.ProbeID, StreamID: r.StreamID, RequestedBy: r.RequestedBy, UpgradeID: r.UpgradeID, BaselineGeneration: r.BaselineGeneration}
	if !i.Valid() || r.OperationID != stage.Identity.OperationID || r.DeadlineUs <= 0 {
		return nil, domain.ErrInternal
	}
	return &domain.ProbeUpgradeOperation{Intent: i, State: r.State, Deadline: time.UnixMicro(r.DeadlineUs).UTC()}, nil
}
func upgradeRead(ctx context.Context, tx bun.Tx, id string) (upgradeRow, error) {
	var r upgradeRow
	err := tx.NewSelect().Model(&r).Where("upgrade_id = ?", id).Scan(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return r, ports.ErrNotFound
	}
	return r, err
}

// runUpgradeTx commits only deadline reconciliation on a domain refusal. Every
// caller checks authority before its final write; SQL failures always roll back.
func runUpgradeTx(ctx context.Context, db *bun.DB, fn func(context.Context, bun.Tx) error) error {
	var refusal error
	err := runConfigAuthorityTx(ctx, db, func(ctx context.Context, tx bun.Tx) error {
		refusal = nil
		e := fn(ctx, tx)
		if e == ports.ErrConflict || e == ports.ErrNotFound {
			refusal = e
			return nil
		}
		return e
	})
	if err != nil {
		return err
	}
	return refusal
}
func upgradeExpire(ctx context.Context, tx bun.Tx, install string, now time.Time) (bool, error) {
	res, err := tx.ExecContext(ctx, "UPDATE probe_systemd_upgrades SET state = CASE state WHEN 'queued' THEN 'not_started' ELSE 'unknown' END WHERE operation_id = ? AND deadline_us <= ? AND state IN ('queued','issued','confirming')", install, now.UnixMicro())
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n != 0, err
}
func upgradeExclusive(ctx context.Context, tx bun.Tx, install string) error {
	var n int
	if err := tx.NewRaw("SELECT COUNT(*) FROM probe_systemd_upgrades WHERE operation_id = ? AND state IN ('queued','issued','confirming','unknown')", install).Scan(ctx, &n); err != nil {
		return err
	}
	if n != 0 {
		return ports.ErrConflict
	}
	return nil
}
func upgradeCurrent(ctx context.Context, tx bun.Tx, stage domain.ProbeBinaryStageIntent) (domain.ProbeBinaryPin, error) {
	var row upgradeRow
	err := tx.NewSelect().Model(&row).Where("operation_id = ? AND state = 'verified'", stage.Identity.OperationID).Order("id DESC").Limit(1).Scan(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return stage.Identity.Binary, nil
	}
	if err != nil {
		return domain.ProbeBinaryPin{}, err
	}
	op, err := row.operation(stage)
	if err != nil {
		return domain.ProbeBinaryPin{}, err
	}
	return op.Intent.Target, nil
}

// EffectiveRuntimePin resolves only verified revisions; the unit, marker and path
// always derive from the immutable original install. Pending/uncertain effects
// are not evidence of either version.
func (s *ProbeUpgradeStore) EffectiveRuntimePin(ctx context.Context, stage domain.ProbeBinaryStageIntent) (pin domain.ProbeBinaryPin, err error) {
	err = runConfigAuthorityTx(ctx, s.db, func(ctx context.Context, tx bun.Tx) error {
		g, e := loadProbeInstallGraph(ctx, tx, stage.Identity.OperationID)
		if e != nil {
			return e
		}
		op, e := g.receipt()
		if e != nil {
			return e
		}
		if op.Identity != stage.Identity || op.OwnerID != stage.OwnerID {
			return ports.ErrConflict
		}
		if e = upgradeExclusive(ctx, tx, stage.Identity.OperationID); e != nil {
			return e
		}
		pin, e = upgradeCurrent(ctx, tx, stage)
		return e
	})
	return
}

// upgradeLive reads the current, authenticated source under the same probe lock
// used by connector contact/lease transitions. Sample DB time AFTER the lock.
func upgradeLive(ctx context.Context, tx bun.Tx, probe, stream, version string) (int64, error) {
	if _, err := tx.ExecContext(ctx, "UPDATE probes SET id=id WHERE id=?", probe); err != nil {
		return 0, err
	}
	if err := requireNoStreamReset(ctx, tx, probe, true); err != nil {
		return 0, err
	}
	now, err := replayDatabaseTime(ctx, tx)
	if err != nil {
		return 0, err
	}
	var live struct {
		Generation int64
		Version    string
	}
	err = tx.NewRaw(`SELECT s.generation, s.reported_agent_version AS version FROM probe_sessions s JOIN probes p ON p.id=s.probe_id JOIN probe_connections c ON c.probe_id=p.id JOIN probe_streams st ON st.probe_id=p.id AND st.stream_id=c.stream_id WHERE p.id=? AND p.kind='remote' AND p.enabled=1 AND p.revoked_at IS NULL AND p.deleted_at IS NULL AND c.state='active' AND c.stream_id=? AND st.retired_at IS NULL AND s.connected=1 AND s.lease_until>? AND s.reported_generation=s.generation AND s.reported_stream_id=c.stream_id AND s.reported_agent_version IS NOT NULL`, probe, stream, now.Unix()).Scan(ctx, &live)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ports.ErrConflict
	}
	if err != nil {
		return 0, err
	}
	if strings.TrimPrefix(live.Version, "v") != version {
		return 0, ports.ErrConflict
	}
	return live.Generation, nil
}
func upgradeEnrollment(ctx context.Context, tx bun.Tx, g probeInstallGraph, probe string) (string, error) {
	install := g.operation.OperationID
	var n int
	if err := tx.NewRaw("SELECT COUNT(*) FROM probe_install_activations WHERE probe_id=?", probe).Scan(ctx, &n); err != nil {
		return "", err
	}
	if n != 1 {
		return "", ports.ErrConflict
	}
	if err := tx.NewRaw("SELECT COUNT(*) FROM probe_install_cleanups WHERE operation_id=?", install).Scan(ctx, &n); err != nil {
		return "", err
	}
	if n != 0 {
		return "", ports.ErrConflict
	}
	a, steps, ok, err := readProbeActivationRows(ctx, tx, install)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", ports.ErrConflict
	}
	act, err := (probeInstallActivationGraph{install: g, activation: a, steps: steps}).receipt()
	if err != nil {
		return "", err
	}
	if act.State != domain.ProbeActivationActive || act.Facts.ProbeID != probe {
		return "", ports.ErrConflict
	}
	return act.Facts.StreamID, nil
}

// Start binds a manual request to the unique active install and the currently
// live generation. A matching retry is an observation, never another admission.
func (s *ProbeUpgradeStore) Start(ctx context.Context, r domain.ProbeUpgradeStart) (out *domain.ProbeUpgradeOperation, fresh bool, err error) {
	if !domain.ValidProbeOperationID(r.UpgradeID) || !domain.ValidProbeOperationID(r.OwnerID) || !validRemoteProbeID(r.ProbeID) || r.RequestedBy <= 0 || !r.Target.Valid() {
		return nil, false, domain.ErrValidation
	}
	install, err := NewProbeInstallActivationStore(s.db).FindProbeInstall(ctx, r.ProbeID)
	if err != nil {
		return nil, false, err
	}
	err = runUpgradeTx(ctx, s.db, func(ctx context.Context, tx bun.Tx) error {
		out = nil
		fresh = false
		g, e := loadProbeInstallGraph(ctx, tx, install)
		if e != nil {
			return e
		}
		stage, e := upgradeStage(g)
		if e != nil {
			return e
		}
		if stage.Identity.ClientKeyFingerprint != r.ClientFingerprint || stage.Identity.Binary.Architecture != r.Target.Architecture {
			return ports.ErrConflict
		}
		now, e := replayDatabaseTime(ctx, tx)
		if e != nil {
			return e
		}
		if _, e = upgradeExpire(ctx, tx, install, now); e != nil {
			return e
		}
		row, e := upgradeRead(ctx, tx, r.UpgradeID)
		if e == nil {
			if row.OperationID != install || row.ProbeID != r.ProbeID || row.RequestedBy != r.RequestedBy {
				return ports.ErrConflict
			}
			out, e = row.operation(stage)
			if e == nil && out.Intent.Target != r.Target {
				return ports.ErrConflict
			}
			return e
		}
		if !errors.Is(e, ports.ErrNotFound) {
			return e
		}
		if e = upgradeExclusive(ctx, tx, install); e != nil {
			return e
		}
		stream, e := upgradeEnrollment(ctx, tx, g, r.ProbeID)
		if e != nil {
			return e
		}
		prev, e := upgradeCurrent(ctx, tx, stage)
		if e != nil {
			return e
		}
		gen, e := upgradeLive(ctx, tx, r.ProbeID, stream, prev.Version)
		if e != nil {
			return e
		}
		row = upgradeRow{UpgradeID: r.UpgradeID, OperationID: install, ProbeID: r.ProbeID, OwnerID: r.OwnerID, StreamID: stream, RequestedBy: r.RequestedBy, BaselineGeneration: gen, PreviousVersion: prev.Version, PreviousSHA: prev.SHA256, PreviousSize: prev.Size, TargetVersion: r.Target.Version, TargetSHA: r.Target.SHA256, TargetSize: r.Target.Size, State: "queued", DeadlineUs: now.Add(domain.ProbeInstallLifetime).UnixMicro()}
		out, e = row.operation(stage)
		if e != nil {
			return ports.ErrConflict
		}
		_, e = tx.NewInsert().Model(&row).Exec(ctx)
		fresh = e == nil
		return e
	})
	if err != nil {
		return nil, false, err
	}
	return out, fresh, nil
}

func (s *ProbeUpgradeStore) change(ctx context.Context, install, id string, fn func(context.Context, bun.Tx, probeInstallGraph, *domain.ProbeUpgradeOperation) error) error {
	return runUpgradeTx(ctx, s.db, func(ctx context.Context, tx bun.Tx) error {
		g, err := loadProbeInstallGraph(ctx, tx, install)
		if err != nil {
			return err
		}
		stage, err := upgradeStage(g)
		if err != nil {
			return err
		}
		now, err := replayDatabaseTime(ctx, tx)
		if err != nil {
			return err
		}
		if _, err = upgradeExpire(ctx, tx, install, now); err != nil {
			return err
		}
		row, err := upgradeRead(ctx, tx, id)
		if err != nil {
			return err
		}
		if row.OperationID != install {
			return ports.ErrConflict
		}
		op, err := row.operation(stage)
		if err != nil {
			return err
		}
		return fn(ctx, tx, g, op)
	})
}

// Observe never dispatches; cold expiry of a consumed grant remains unknown.
func (s *ProbeUpgradeStore) Observe(ctx context.Context, probe, id string) (out *domain.ProbeUpgradeOperation, err error) {
	var install string
	err = s.db.NewRaw("SELECT operation_id FROM probe_systemd_upgrades WHERE probe_id=? AND upgrade_id=?", probe, id).Scan(ctx, &install)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ports.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	err = s.change(ctx, install, id, func(_ context.Context, _ bun.Tx, _ probeInstallGraph, op *domain.ProbeUpgradeOperation) error {
		out = op
		return nil
	})
	return
}
func (s *ProbeUpgradeStore) authorize(ctx context.Context, i domain.ProbeUpgradeIntent, nonce *[32]byte) error {
	if !i.Valid() {
		return domain.ErrValidation
	}
	return s.change(ctx, i.Stage.Identity.OperationID, i.UpgradeID, func(ctx context.Context, tx bun.Tx, g probeInstallGraph, op *domain.ProbeUpgradeOperation) error {
		if op.Intent != i {
			return ports.ErrConflict
		}
		stream, e := upgradeEnrollment(ctx, tx, g, i.ProbeID)
		if e != nil {
			return e
		}
		if stream != i.StreamID {
			return ports.ErrConflict
		}
		version := i.Target.Version
		if nonce != nil {
			version = i.Previous.Version
		}
		gen, e := upgradeLive(ctx, tx, i.ProbeID, stream, version)
		if e != nil {
			return e
		}
		now, e := replayDatabaseTime(ctx, tx)
		if e != nil {
			return e
		}
		if !now.Before(op.Deadline) {
			return ports.ErrConflict
		}
		if nonce != nil {
			if *nonce == ([32]byte{}) || op.State != "queued" || gen != i.BaselineGeneration {
				return ports.ErrConflict
			}
			_, e = tx.ExecContext(ctx, "UPDATE probe_systemd_upgrades SET state='issued',nonce=? WHERE upgrade_id=?", hex.EncodeToString(nonce[:]), i.UpgradeID)
			return e
		}
		if op.State != "issued" || gen <= i.BaselineGeneration {
			return ports.ErrConflict
		}
		_, e = tx.ExecContext(ctx, "UPDATE probe_systemd_upgrades SET state='confirming' WHERE upgrade_id=?", i.UpgradeID)
		return e
	})
}

// Consume irreversibly records a live helper's challenge before any grant is signed.
func (s *ProbeUpgradeStore) Consume(ctx context.Context, i domain.ProbeUpgradeIntent, n [32]byte) error {
	return s.authorize(ctx, i, &n)
}

// Confirm accepts only a newer connected generation on the target build.
func (s *ProbeUpgradeStore) Confirm(ctx context.Context, i domain.ProbeUpgradeIntent) error {
	return s.authorize(ctx, i, nil)
}

// Finish records the joined host acknowledgement under the original owner.
func (s *ProbeUpgradeStore) Finish(ctx context.Context, i domain.ProbeUpgradeIntent, outcome string) error {
	return s.change(ctx, i.Stage.Identity.OperationID, i.UpgradeID, func(ctx context.Context, tx bun.Tx, _ probeInstallGraph, op *domain.ProbeUpgradeOperation) error {
		if op.Intent != i {
			return ports.ErrConflict
		}
		switch outcome {
		case "verified":
			if op.State != "confirming" {
				return ports.ErrConflict
			}
		case "rolled_back":
			if op.State != "issued" && op.State != "confirming" {
				return ports.ErrConflict
			}
		case "not_started":
			if op.State != "queued" && op.State != "issued" {
				return ports.ErrConflict
			}
		case "unknown":
			if op.State != "issued" && op.State != "confirming" {
				return ports.ErrConflict
			}
		default:
			return domain.ErrValidation
		}
		_, err := tx.ExecContext(ctx, "UPDATE probe_systemd_upgrades SET state=? WHERE upgrade_id=?", outcome, i.UpgradeID)
		return err
	})
}
