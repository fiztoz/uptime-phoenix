package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/uptrace/bun"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

// ApplyAutomationCreate applies one approved monitor.create plan in a single
// transaction: it rechecks the owner, the plan, the enrollment and the key,
// spends the approval challenge, creates the paused monitor with its local
// assignment, default notification links and creator grant, settles the plan
// with a receipt and writes the audit record. Any failure rolls all of it
// back and leaves the plan pending and the challenge unspent.
//
// Lock order: the owner's users row, then the local probe row, then the new
// monitor rows. Every plan, challenge and enrollment write takes the owner
// row first, so a revocation, a role change, a cancel and this commit are
// serialized and the earlier commit wins.
//
// Only the owner approves their own plan in this release, so approverID must
// equal the challenge's owner.
func (s *AutomationStore) ApplyAutomationCreate(ctx context.Context, policy domain.AutomationPolicy, c domain.AutomationChallenge, approverID int64) (domain.AutomationReceipt, *domain.Monitor, error) {
	if err := domain.ValidateAutomationChallenge(c); err != nil || approverID != c.OwnerID {
		return domain.AutomationReceipt{}, nil, ports.ErrNotFound
	}
	var receipt domain.AutomationReceipt
	var created *domain.Monitor
	err := s.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		receipt, created = domain.AutomationReceipt{}, nil
		revision, err := lockAutomationOwner(ctx, tx, c.OwnerID)
		if err != nil {
			return err
		}
		var admin bool
		if err := tx.NewRaw("SELECT is_admin FROM users WHERE id=?", c.OwnerID).Scan(ctx, &admin); err != nil {
			return err
		}
		if policy.AdminOnly && !admin {
			return ports.ErrNotFound
		}
		now, err := s.now(ctx, tx)
		if err != nil {
			return err
		}
		op, _, err := readOperation(ctx, tx, now, "operation_id=? AND owner_id=?", c.OperationID, c.OwnerID)
		if err != nil {
			return err
		}
		if op.State != domain.OperationPending {
			return ports.ErrConflict
		}
		if op.Digest != c.OperationDigest || op.Action != domain.ActionMonitorCreate || op.Target.GroupID == nil ||
			op.OwnerPrivilegeRevision != revision {
			return ports.ErrNotFound
		}
		if err := requireLiveEnrollment(ctx, tx, op, revision, now); err != nil {
			return err
		}
		if err := requireLiveKey(ctx, tx, op, now); err != nil {
			return err
		}
		if err := requireLiveGroup(ctx, tx, *op.Target.GroupID); err != nil {
			return err
		}
		if err := consumeAutomationChallenge(ctx, tx, s.clock, c); err != nil {
			return err
		}
		cmd, err := domain.DecodeAutomationHTTPCreate(op.Command)
		if err != nil {
			return err
		}
		appliedAt := time.Unix(now, 0).UTC()
		created = cmd.Monitor(c.OwnerID, *op.Target.GroupID, appliedAt)
		if err := insertAutomationMonitor(ctx, tx, created); err != nil {
			return err
		}
		receipt = domain.AutomationReceipt{OperationID: op.OperationID, MonitorID: created.ID, AppliedAt: appliedAt}
		res, err := tx.ExecContext(ctx, `UPDATE automation_operations SET state=?, settled_at=?,
			state_version=state_version+1, receipt=? WHERE id=? AND state='pending_confirmation'`,
			string(domain.OperationApplied), now, domain.EncodeAutomationReceipt(receipt), op.ID)
		if err != nil {
			return err
		}
		if err := requireOneGrant(res); err != nil {
			return err
		}
		// The audit write is part of the commit: if it fails, nothing applies.
		_, err = tx.ExecContext(ctx, `INSERT INTO automation_audit
			(operation_id, owner_id, approver_id, initiator_kind, key_id, enrollment_id, enrollment_revision,
			 owner_privilege_revision, origin, action, target_monitor_id, target_group_id, result_monitor_id,
			 digest, applied_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULL, ?, ?, ?, ?)`,
			op.OperationID, op.OwnerID, approverID, string(domain.CallerAPIKey), op.KeyID, op.EnrollmentID,
			op.EnrollmentRevision, op.OwnerPrivilegeRevision, string(op.Origin), string(op.Action),
			*op.Target.GroupID, created.ID, op.Digest, now)
		return err
	})
	if err != nil {
		return domain.AutomationReceipt{}, nil, err
	}
	return receipt, created, nil
}

// requireLiveEnrollment rechecks, under the owner lock, the enrollment the
// plan was prepared with.
func requireLiveEnrollment(ctx context.Context, tx bun.Tx, op domain.AutomationOperation, revision, now int64) error {
	e, err := readEnrollment(ctx, tx, op.KeyID)
	if err != nil {
		return err
	}
	if e.ID != op.EnrollmentID || e.Revision != op.EnrollmentRevision || e.OwnerID != op.OwnerID ||
		e.EnrolledBy != e.OwnerID || e.RevokedAt != nil || e.OwnerPrivilegeRevision != revision ||
		e.ExpiresAt.Unix() <= now || !slices.Contains(e.Actions, op.Action) || !enrollmentCovers(e, op.Target) {
		return ports.ErrNotFound
	}
	return nil
}

// requireLiveKey rechecks that the plan's key is still the owner's, active,
// unexpired and carries the full scope of the plan's transport. A key
// narrowed or revoked after prepare cannot be rescued by the approval.
func requireLiveKey(ctx context.Context, tx bun.Tx, op domain.AutomationOperation, now int64) error {
	// Lock the key row first, so a concurrent revoke or delete either commits
	// before this read and refuses the plan, or waits for this commit.
	if _, err := tx.ExecContext(ctx, "UPDATE api_keys SET id=id WHERE id=?", op.KeyID); err != nil {
		return err
	}
	key := new(APIKeyModel)
	if err := tx.NewSelect().Model(key).Where("id = ?", op.KeyID).Scan(ctx); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ports.ErrNotFound
		}
		return err
	}
	var scopes []string
	_ = json.Unmarshal([]byte(key.Scopes), &scopes)
	scope := domain.MCPAutomationScope
	if op.Origin == domain.TransportREST {
		scope = "write"
	}
	if key.UserID != op.OwnerID || !key.Active || !slices.Contains(scopes, scope) ||
		(key.ExpiresAt != nil && key.ExpiresAt.Unix() <= now) {
		return ports.ErrNotFound
	}
	return nil
}

// errAutomationGroupGone refuses a plan whose folder was deleted after it
// was prepared. The plan stays pending until it expires or is canceled.
var errAutomationGroupGone = fmt.Errorf("%w: the plan's folder no longer exists", domain.ErrValidation)

// requireLiveGroup locks the target folder so it cannot be deleted under the
// commit, and refuses a folder that is already gone.
func requireLiveGroup(ctx context.Context, tx bun.Tx, groupID int64) error {
	if _, err := tx.ExecContext(ctx, "UPDATE monitor_groups SET id=id WHERE id=?", groupID); err != nil {
		return err
	}
	var found int64
	if err := tx.NewRaw("SELECT COUNT(*) FROM monitor_groups WHERE id=?", groupID).Scan(ctx, &found); err != nil {
		return err
	}
	if found == 0 {
		return errAutomationGroupGone
	}
	return nil
}

// insertAutomationMonitor writes the monitor, its local assignment, the
// owner's default notification links and the creator grant inside tx. It
// takes the local probe row lock before inserting, as every monitor create does.
func insertAutomationMonitor(ctx context.Context, tx bun.Tx, m *domain.Monitor) error {
	if _, err := tx.NewUpdate().Table("probes").Set("revision = revision").Where("id = ?", domain.LocalProbeID).Exec(ctx); err != nil {
		return err
	}
	model := MonitorModelFromDomain(m)
	if model.Config == nil {
		model.Config = JSONField{}
	}
	if _, err := tx.NewInsert().Model(model).Exec(ctx); err != nil {
		return err
	}
	m.ID = model.ID
	if err := InitializeLocalAssignment(ctx, tx, m.ID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO monitor_notification (monitor_id, notification_id, include_target)
		SELECT ?, id, ? FROM notifications WHERE user_id=? AND is_default AND active`,
		m.ID, domain.DefaultIncludeTarget, m.UserID); err != nil {
		return err
	}
	monitorID := m.ID
	grant := &UserPermissionModel{UserID: m.UserID, MonitorID: &monitorID, CreatedAt: m.CreatedAt.UTC()}
	_, err := tx.NewInsert().Model(grant).Exec(ctx)
	return err
}
