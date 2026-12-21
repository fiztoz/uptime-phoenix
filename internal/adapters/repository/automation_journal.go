package repository

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

// AutomationStore keeps MCP key enrollments and prepared plans (P02) on both
// engines. Every write locks the owner's users row first, the same order as
// user updates, so a role change and a prepare or enrollment cannot
// interleave. Times are epoch seconds from the database clock, shared by all
// replicas. The L01 routes and MCP tools reach it only through services, and
// only while MCP_AUTOMATION_ENABLED is on (revoking and canceling always).
type AutomationStore struct {
	db    *bun.DB
	clock string
}

var (
	_ ports.AutomationEnrollmentStore = (*AutomationStore)(nil)
	_ ports.AutomationJournal         = (*AutomationStore)(nil)
	_ ports.AutomationChallengeStore  = (*AutomationStore)(nil)
	_ ports.AutomationApplier         = (*AutomationStore)(nil)
)

// NewAutomationStore uses the database UTC epoch clock across all replicas.
func NewAutomationStore(db *bun.DB) *AutomationStore {
	return &AutomationStore{db: db, clock: epochClock(db)}
}

func epochClock(db bun.IDB) string {
	if db.Dialect().Name() == dialect.MySQL {
		return "UNIX_TIMESTAMP()"
	}
	return "unixepoch()"
}

func (s *AutomationStore) now(ctx context.Context, db bun.IDB) (int64, error) {
	var now int64
	err := db.NewRaw("SELECT "+s.clock).Scan(ctx, &now)
	return now, err
}

// lockAutomationOwner locks the owner before the first read and returns the
// live privilege revision. A missing or disabled owner is ErrNotFound.
func lockAutomationOwner(ctx context.Context, tx bun.Tx, ownerID int64) (int64, error) {
	if _, err := tx.ExecContext(ctx, "UPDATE users SET id=id WHERE id=?", ownerID); err != nil {
		return 0, err
	}
	var active bool
	var revision int64
	err := tx.NewRaw("SELECT active, privilege_revision FROM users WHERE id=?", ownerID).Scan(ctx, &active, &revision)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !active) {
		return 0, ports.ErrNotFound
	}
	return revision, err
}

// userPrivilegeColumns are the users columns domain.SamePrivileges compares.
var userPrivilegeColumns = []string{
	"active", "is_admin", "can_manage_notifications", "can_manage_maintenance",
	"can_create_api_keys", "can_view_extensions", "can_view_all_monitors",
	"can_create_monitors", "can_create_top_level_monitors", "can_create_groups",
	"can_edit_group_metadata",
}

// readUserPrivileges returns nil for a missing user. The caller holds the row lock.
func readUserPrivileges(ctx context.Context, tx bun.Tx, userID int64) (*domain.User, error) {
	m := new(UserModel)
	err := tx.NewSelect().Model(m).Column(userPrivilegeColumns...).Where("id = ?", userID).Scan(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return m.ToDomain(), nil
}

// bumpPrivilegeRevision records a role or capability change and ends the
// user's automation in the same commit: every live enrollment is revoked and
// every pending plan is invalidated. The caller holds the users row lock.
func bumpPrivilegeRevision(ctx context.Context, tx bun.Tx, userID int64) error {
	clock := epochClock(tx)
	if _, err := tx.ExecContext(ctx, "UPDATE users SET privilege_revision = privilege_revision + 1 WHERE id=?", userID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE automation_enrollments SET revoked_at=`+clock+`, revision=revision+1
		WHERE owner_id=? AND revoked_at IS NULL`, userID); err != nil {
		return err
	}
	return invalidatePlans(ctx, tx, clock, domain.InvalidPrivilegeChanged, "owner_id=?", userID)
}

func invalidatePlans(ctx context.Context, tx bun.Tx, clock, reason, where string, args ...any) error {
	_, err := tx.ExecContext(ctx, `UPDATE automation_operations SET state='invalidated', invalid_reason=?,
		settled_at=`+clock+`, state_version=state_version+1
		WHERE state='pending_confirmation' AND `+where, append([]any{reason}, args...)...)
	return err
}

// encodeAutomationActions returns the canonical stored form: known actions,
// sorted, comma separated, without repeats.
func encodeAutomationActions(actions []domain.AutomationAction) (string, error) {
	if len(actions) == 0 {
		return "", fmt.Errorf("%w: enrollment needs at least one action", domain.ErrValidation)
	}
	names := make([]string, 0, len(actions))
	for _, a := range actions {
		if !domain.KnownAutomationAction(a) || slices.Contains(names, string(a)) {
			return "", fmt.Errorf("%w: unknown or repeated action", domain.ErrValidation)
		}
		names = append(names, string(a))
	}
	slices.Sort(names)
	return strings.Join(names, ","), nil
}

func decodeAutomationActions(stored string) []domain.AutomationAction {
	names := strings.Split(stored, ",")
	out := make([]domain.AutomationAction, 0, len(names))
	for _, name := range names {
		// A name this release does not know is dropped, never widened.
		if a := domain.AutomationAction(name); domain.KnownAutomationAction(a) {
			out = append(out, a)
		}
	}
	return out
}

func validTargetIDs(ids []int64) bool {
	for i, id := range ids {
		if id <= 0 || slices.Contains(ids[:i], id) {
			return false
		}
	}
	return true
}

// validateEnrollmentShape checks what CreateEnrollment can see without the
// database and returns the canonical action list.
func validateEnrollmentShape(e domain.AutomationEnrollment) (string, error) {
	if e.OwnerID <= 0 || e.EnrolledBy != e.OwnerID || e.RevokedAt != nil {
		return "", ports.ErrNotFound
	}
	actions, err := encodeAutomationActions(e.Actions)
	if err != nil {
		return "", err
	}
	if len(e.MonitorIDs)+len(e.GroupIDs) == 0 || !validTargetIDs(e.MonitorIDs) || !validTargetIDs(e.GroupIDs) {
		return "", fmt.Errorf("%w: enrollment needs distinct monitor or group targets", domain.ErrValidation)
	}
	return actions, nil
}

// CreateEnrollment stores an enrollment for a key its owner has never used or
// enrolled. The caller has already checked domain.ValidateAutomationEnrollment
// and the owner's live rights on every target; storage re-checks what it can
// see: owner, revision, key, scope and lifetime against the database clock.
func (s *AutomationStore) CreateEnrollment(ctx context.Context, e domain.AutomationEnrollment) (int64, error) {
	if e.KeyID <= 0 {
		return 0, ports.ErrNotFound
	}
	actions, err := validateEnrollmentShape(e)
	if err != nil {
		return 0, err
	}
	var id int64
	err = s.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		revision, err := lockAutomationOwner(ctx, tx, e.OwnerID)
		if err != nil {
			return err
		}
		id, err = s.insertEnrollment(ctx, tx, revision, e, actions)
		return err
	})
	if err != nil {
		return 0, err
	}
	return id, nil
}

// insertEnrollment checks the key and lifetime and inserts the enrollment and
// its targets. The caller holds the owner lock and passes the live revision.
func (s *AutomationStore) insertEnrollment(ctx context.Context, tx bun.Tx, revision int64, e domain.AutomationEnrollment, actions string) (int64, error) {
	if revision != e.OwnerPrivilegeRevision {
		return 0, ports.ErrNotFound
	}
	key := new(APIKeyModel)
	if err := tx.NewSelect().Model(key).Where("id = ?", e.KeyID).Scan(ctx); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, ports.ErrNotFound
		}
		return 0, err
	}
	var scopes []string
	_ = json.Unmarshal([]byte(key.Scopes), &scopes)
	// Only a fresh key can be enrolled: an existing key keeps exactly its
	// current contract, which is how old keys never gain proposals.
	if key.UserID != e.OwnerID || !key.Active || key.LastUsedAt != nil ||
		(!slices.Contains(scopes, domain.MCPAutomationScope) && !slices.Contains(scopes, "write")) {
		return 0, ports.ErrNotFound
	}
	now, err := s.now(ctx, tx)
	if err != nil {
		return 0, err
	}
	expires := e.ExpiresAt.Unix()
	ceiling := now + int64(domain.AutomationEnrollmentAgeCeiling/time.Second)
	if key.ExpiresAt != nil {
		if key.ExpiresAt.Unix() <= now {
			return 0, ports.ErrNotFound
		}
		ceiling = min(ceiling, key.ExpiresAt.Unix())
	}
	if expires <= now || expires > ceiling {
		return 0, fmt.Errorf("%w: expiry is outside the allowed lifetime", domain.ErrValidation)
	}
	var enrolled int64
	if err := tx.NewRaw("SELECT COUNT(*) FROM automation_enrollments WHERE key_id=?", e.KeyID).Scan(ctx, &enrolled); err != nil {
		return 0, err
	}
	if enrolled != 0 {
		return 0, ports.ErrConflict
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO automation_enrollments
		(key_id, owner_id, enrolled_by, owner_privilege_revision, actions, created_at, expires_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)`,
		e.KeyID, e.OwnerID, e.EnrolledBy, revision, actions, now, expires)
	if err != nil {
		return 0, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	for kind, ids := range map[string][]int64{"monitor": e.MonitorIDs, "group": e.GroupIDs} {
		for _, target := range ids {
			if _, err := tx.ExecContext(ctx, `INSERT INTO automation_enrollment_targets
				(enrollment_id, kind, target_id) VALUES (?, ?, ?)`, id, kind, target); err != nil {
				return 0, err
			}
		}
	}
	return id, nil
}

// EnrollmentForKey returns the key's enrollment, revoked or not.
func (s *AutomationStore) EnrollmentForKey(ctx context.Context, keyID int64) (domain.AutomationEnrollment, error) {
	return readEnrollment(ctx, s.db, keyID)
}

func readEnrollment(ctx context.Context, db bun.IDB, keyID int64) (domain.AutomationEnrollment, error) {
	var e domain.AutomationEnrollment
	var actions string
	var expires int64
	var revoked sql.NullInt64
	err := db.NewRaw(`SELECT id, revision, key_id, owner_id, enrolled_by, owner_privilege_revision,
		actions, expires_at, revoked_at FROM automation_enrollments WHERE key_id=?`, keyID).
		Scan(ctx, &e.ID, &e.Revision, &e.KeyID, &e.OwnerID, &e.EnrolledBy, &e.OwnerPrivilegeRevision,
			&actions, &expires, &revoked)
	if errors.Is(err, sql.ErrNoRows) {
		return e, ports.ErrNotFound
	}
	if err != nil {
		return e, err
	}
	e.Actions = decodeAutomationActions(actions)
	e.ExpiresAt = time.Unix(expires, 0).UTC()
	if revoked.Valid {
		at := time.Unix(revoked.Int64, 0).UTC()
		e.RevokedAt = &at
	}
	rows, err := db.QueryContext(ctx, `SELECT kind, target_id FROM automation_enrollment_targets
		WHERE enrollment_id=? ORDER BY kind, target_id`, e.ID)
	if err != nil {
		return e, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var kind string
		var target int64
		if err := rows.Scan(&kind, &target); err != nil {
			return e, err
		}
		switch kind {
		case "monitor":
			e.MonitorIDs = append(e.MonitorIDs, target)
		case "group":
			e.GroupIDs = append(e.GroupIDs, target)
		}
	}
	return e, rows.Err()
}

// RevokeEnrollment ends the owner's enrollment and invalidates its pending
// plans in one commit. Revoking an already revoked enrollment is a no-op. A
// disabled owner may still revoke; nobody may revoke another owner's.
func (s *AutomationStore) RevokeEnrollment(ctx context.Context, ownerID, enrollmentID int64) error {
	return s.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, "UPDATE users SET id=id WHERE id=?", ownerID); err != nil {
			return err
		}
		var found int64
		if err := tx.NewRaw("SELECT COUNT(*) FROM automation_enrollments WHERE id=? AND owner_id=?",
			enrollmentID, ownerID).Scan(ctx, &found); err != nil {
			return err
		}
		if found == 0 {
			return ports.ErrNotFound
		}
		if _, err := tx.ExecContext(ctx, `UPDATE automation_enrollments SET revoked_at=`+s.clock+`, revision=revision+1
			WHERE id=? AND owner_id=? AND revoked_at IS NULL`, enrollmentID, ownerID); err != nil {
			return err
		}
		return invalidatePlans(ctx, tx, s.clock, domain.InvalidEnrollmentRevoked,
			"enrollment_id=? AND owner_id=?", enrollmentID, ownerID)
	})
}

const operationColumns = `id, operation_id, owner_id, key_id, enrollment_id, enrollment_revision,
	owner_privilege_revision, origin, action, schema_version, request_id, target_monitor_id,
	target_group_id, command, intent_digest, digest, state, state_version, invalid_reason,
	created_at, expires_at, settled_at, replay_until, receipt`

// readOperation returns the matching plan and its replay deadline. A pending
// plan past its expiry reads as expired; Sweep records that later.
func readOperation(ctx context.Context, db bun.IDB, now int64, where string, args ...any) (domain.AutomationOperation, int64, error) {
	var op domain.AutomationOperation
	var monitor, group, settled sql.NullInt64
	var reason, receipt sql.NullString
	var origin, action, state string
	var created, expires, replayUntil int64
	err := db.NewRaw("SELECT "+operationColumns+" FROM automation_operations WHERE "+where, args...).
		Scan(ctx, &op.ID, &op.OperationID, &op.OwnerID, &op.KeyID, &op.EnrollmentID, &op.EnrollmentRevision,
			&op.OwnerPrivilegeRevision, &origin, &action, &op.SchemaVersion, &op.RequestID, &monitor,
			&group, &op.Command, &op.IntentDigest, &op.Digest, &state, &op.StateVersion, &reason,
			&created, &expires, &settled, &replayUntil, &receipt)
	if errors.Is(err, sql.ErrNoRows) {
		return op, 0, ports.ErrNotFound
	}
	if err != nil {
		return op, 0, err
	}
	op.Origin = domain.AutomationTransport(origin)
	op.Action = domain.AutomationAction(action)
	op.State = domain.AutomationOperationState(state)
	op.Target.MonitorID = monitor.Int64
	if group.Valid {
		g := group.Int64
		op.Target.GroupID = &g
	}
	op.InvalidReason = reason.String
	op.Receipt = receipt.String
	op.CreatedAt = time.Unix(created, 0).UTC()
	op.ExpiresAt = time.Unix(expires, 0).UTC()
	switch {
	case settled.Valid:
		at := time.Unix(settled.Int64, 0).UTC()
		op.SettledAt = &at
	case op.State == domain.OperationPending && expires <= now:
		op.State = domain.OperationExpired
		at := op.ExpiresAt
		op.SettledAt = &at
	}
	return op, replayUntil, nil
}

// Prepare stores a pending plan, or returns the plan already stored under the
// same owner, key, action and request ID. The plan lasts five minutes on the
// database clock, never beyond its enrollment.
func (s *AutomationStore) Prepare(ctx context.Context, op domain.AutomationOperation) (domain.AutomationOperation, bool, error) {
	if err := domain.ValidateAutomationIntent(op); err != nil {
		return domain.AutomationOperation{}, false, err
	}
	op.IntentDigest = domain.AutomationIntentDigest(op)
	var out domain.AutomationOperation
	var replay bool
	err := s.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		out, replay = domain.AutomationOperation{}, false
		revision, err := lockAutomationOwner(ctx, tx, op.OwnerID)
		if err != nil {
			return err
		}
		now, err := s.now(ctx, tx)
		if err != nil {
			return err
		}
		existing, replayUntil, err := readOperation(ctx, tx, now,
			"owner_id=? AND key_id=? AND action=? AND request_id=?", op.OwnerID, op.KeyID, string(op.Action), op.RequestID)
		switch {
		case err == nil && replayUntil > now:
			if existing.IntentDigest != op.IntentDigest {
				return ports.ErrConflict
			}
			out, replay = existing, true
			return nil
		case err == nil:
			// Past the replay retention the request ID starts a new plan.
			if _, err := tx.ExecContext(ctx, "DELETE FROM automation_operations WHERE id=?", existing.ID); err != nil {
				return err
			}
		case !errors.Is(err, ports.ErrNotFound):
			return err
		}
		e, err := readEnrollment(ctx, tx, op.KeyID)
		if err != nil {
			return err
		}
		if e.ID != op.EnrollmentID || e.Revision != op.EnrollmentRevision || e.OwnerID != op.OwnerID ||
			e.EnrolledBy != e.OwnerID || e.RevokedAt != nil || e.OwnerPrivilegeRevision != revision ||
			op.OwnerPrivilegeRevision != revision || e.ExpiresAt.Unix() <= now ||
			!slices.Contains(e.Actions, op.Action) || !enrollmentCovers(e, op.Target) {
			return ports.ErrNotFound
		}
		if err := withinPlanLimits(ctx, tx, op.OwnerID, op.KeyID, now); err != nil {
			return err
		}
		op.OperationID = "op_" + rand.Text()
		op.CreatedAt = time.Unix(now, 0).UTC()
		op.ExpiresAt = time.Unix(min(now+int64(domain.AutomationPlanLifetime/time.Second), e.ExpiresAt.Unix()), 0).UTC()
		op.Digest = domain.AutomationOperationDigest(op)
		op.State, op.StateVersion, op.InvalidReason, op.SettledAt = domain.OperationPending, 1, "", nil
		var monitor, group any
		if op.Target.MonitorID > 0 {
			monitor = op.Target.MonitorID
		}
		if op.Target.GroupID != nil {
			group = *op.Target.GroupID
		}
		res, err := tx.ExecContext(ctx, `INSERT INTO automation_operations
			(operation_id, owner_id, key_id, enrollment_id, enrollment_revision, owner_privilege_revision,
			 origin, action, schema_version, request_id, target_monitor_id, target_group_id, command,
			 intent_digest, digest, state, state_version, created_at, expires_at, replay_until)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1, ?, ?, ?)`,
			op.OperationID, op.OwnerID, op.KeyID, op.EnrollmentID, op.EnrollmentRevision, op.OwnerPrivilegeRevision,
			string(op.Origin), string(op.Action), op.SchemaVersion, op.RequestID, monitor, group, op.Command,
			op.IntentDigest, op.Digest, string(op.State), now, op.ExpiresAt.Unix(),
			now+int64(domain.AutomationReplayRetention/time.Second))
		if err != nil {
			return err
		}
		if op.ID, err = res.LastInsertId(); err != nil {
			return err
		}
		out = op
		return nil
	})
	return out, replay, err
}

// withinPlanLimits refuses a new plan when the key already has the maximum
// waiting for approval, or has prepared the hourly maximum. The caller holds
// the owner lock, so concurrent prepares for one key count each other.
func withinPlanLimits(ctx context.Context, tx bun.Tx, ownerID, keyID, now int64) error {
	var pending, recent int64
	if err := tx.NewRaw(`SELECT COUNT(*) FROM automation_operations
		WHERE owner_id=? AND key_id=? AND state='pending_confirmation' AND expires_at > ?`,
		ownerID, keyID, now).Scan(ctx, &pending); err != nil {
		return err
	}
	if pending >= domain.AutomationMaxPendingPlansPerKey {
		return domain.ErrAutomationPlanLimit
	}
	if err := tx.NewRaw(`SELECT COUNT(*) FROM automation_operations
		WHERE owner_id=? AND key_id=? AND created_at > ?`,
		ownerID, keyID, now-int64(time.Hour/time.Second)).Scan(ctx, &recent); err != nil {
		return err
	}
	if recent >= domain.AutomationMaxPlansPerKeyPerHour {
		return domain.ErrAutomationPlanLimit
	}
	return nil
}

func enrollmentCovers(e domain.AutomationEnrollment, t domain.AutomationTarget) bool {
	if t.MonitorID > 0 && slices.Contains(e.MonitorIDs, t.MonitorID) {
		return true
	}
	return t.GroupID != nil && slices.Contains(e.GroupIDs, *t.GroupID)
}

// Operation returns the plan only to its active owner.
func (s *AutomationStore) Operation(ctx context.Context, ownerID int64, operationID string) (domain.AutomationOperation, error) {
	if !domain.ValidOperationID(operationID) {
		return domain.AutomationOperation{}, ports.ErrNotFound
	}
	now, err := s.now(ctx, s.db)
	if err != nil {
		return domain.AutomationOperation{}, err
	}
	op, _, err := readOperation(ctx, s.db, now, `operation_id=? AND owner_id=?
		AND EXISTS (SELECT 1 FROM users u WHERE u.id=automation_operations.owner_id AND u.active)`,
		operationID, ownerID)
	return op, err
}

// Cancel ends the owner's pending, unexpired plan.
func (s *AutomationStore) Cancel(ctx context.Context, ownerID int64, operationID string) error {
	if !domain.ValidOperationID(operationID) {
		return ports.ErrNotFound
	}
	return s.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := lockAutomationOwner(ctx, tx, ownerID); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `UPDATE automation_operations SET state=?,
			settled_at=`+s.clock+`, state_version=state_version+1
			WHERE operation_id=? AND owner_id=? AND state='pending_confirmation' AND expires_at > `+s.clock,
			string(domain.OperationCancelled), operationID, ownerID)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 1 {
			return nil
		}
		var found int64
		if err := tx.NewRaw("SELECT COUNT(*) FROM automation_operations WHERE operation_id=? AND owner_id=?",
			operationID, ownerID).Scan(ctx, &found); err != nil {
			return err
		}
		if found == 0 {
			return ports.ErrNotFound
		}
		return ports.ErrConflict
	})
}

// Sweep records expiry at each plan's own deadline and deletes settled plans
// whose replay retention has passed.
func (s *AutomationStore) Sweep(ctx context.Context) (expired, pruned int64, err error) {
	res, err := s.db.ExecContext(ctx, `UPDATE automation_operations SET state='expired',
		settled_at=expires_at, state_version=state_version+1
		WHERE state='pending_confirmation' AND expires_at <= `+s.clock)
	if err != nil {
		return 0, 0, err
	}
	if expired, err = res.RowsAffected(); err != nil {
		return 0, 0, err
	}
	// Expired challenges can never be spent; settled plans take theirs along.
	if _, err := s.db.ExecContext(ctx, `DELETE FROM automation_challenges WHERE expires_at <= `+s.clock); err != nil {
		return expired, 0, err
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM automation_enrollment_challenges WHERE expires_at <= `+s.clock); err != nil {
		return expired, 0, err
	}
	res, err = s.db.ExecContext(ctx, `DELETE FROM automation_operations
		WHERE replay_until <= `+s.clock+` AND state <> 'pending_confirmation'`)
	if err != nil {
		return expired, 0, err
	}
	pruned, err = res.RowsAffected()
	return expired, pruned, err
}

// pendingPlanRow returns the row ID and plan expiry of the owner's plan when
// it is pending, unexpired and still carries digest. A settled or expired plan
// is ErrConflict; a missing plan, another owner's plan or another digest is
// ErrNotFound. The caller holds the owner lock.
func pendingPlanRow(ctx context.Context, tx bun.Tx, now, ownerID int64, operationID, digest string) (int64, int64, error) {
	var id, expires int64
	var state, stored string
	err := tx.NewRaw(`SELECT id, state, expires_at, digest FROM automation_operations
		WHERE operation_id=? AND owner_id=?`, operationID, ownerID).Scan(ctx, &id, &state, &expires, &stored)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, 0, ports.ErrNotFound
	}
	if err != nil {
		return 0, 0, err
	}
	if stored != digest {
		return 0, 0, ports.ErrNotFound
	}
	if state != string(domain.OperationPending) || expires <= now {
		return 0, 0, ports.ErrConflict
	}
	return id, expires, nil
}

// IssueChallenge binds a fresh challenge to a pending plan and one session.
func (s *AutomationStore) IssueChallenge(ctx context.Context, c domain.AutomationChallenge) (domain.AutomationChallenge, error) {
	if err := domain.ValidateAutomationChallenge(c); err != nil {
		return domain.AutomationChallenge{}, err
	}
	err := s.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := lockAutomationOwner(ctx, tx, c.OwnerID); err != nil {
			return err
		}
		now, err := s.now(ctx, tx)
		if err != nil {
			return err
		}
		row, planExpires, err := pendingPlanRow(ctx, tx, now, c.OwnerID, c.OperationID, c.OperationDigest)
		if err != nil {
			return err
		}
		// One live challenge per plan: a new ceremony supersedes the old one.
		if _, err := tx.ExecContext(ctx, `DELETE FROM automation_challenges
			WHERE operation_row_id=? AND spent_at IS NULL`, row); err != nil {
			return err
		}
		expires := min(now+int64(domain.AutomationChallengeLifetime/time.Second), planExpires)
		if _, err := tx.ExecContext(ctx, `INSERT INTO automation_challenges
			(operation_row_id, owner_id, challenge_digest, operation_digest, session_digest, created_at, expires_at)
			VALUES (?, ?, ?, ?, ?, ?, ?)`,
			row, c.OwnerID, c.ChallengeDigest, c.OperationDigest, c.SessionDigest, now, expires); err != nil {
			return err
		}
		c.ExpiresAt = time.Unix(expires, 0).UTC()
		return nil
	})
	if err != nil {
		return domain.AutomationChallenge{}, err
	}
	return c, nil
}

// ConsumeChallenge spends the matching challenge once.
func (s *AutomationStore) ConsumeChallenge(ctx context.Context, c domain.AutomationChallenge) error {
	if err := domain.ValidateAutomationChallenge(c); err != nil {
		return ports.ErrNotFound
	}
	return s.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := lockAutomationOwner(ctx, tx, c.OwnerID); err != nil {
			return err
		}
		return consumeAutomationChallenge(ctx, tx, s.clock, c)
	})
}

// consumeAutomationChallenge spends the challenge inside the caller's
// transaction, so the later applying commit can spend it in the same commit
// as its effect. The caller holds the owner lock.
func consumeAutomationChallenge(ctx context.Context, tx bun.Tx, clock string, c domain.AutomationChallenge) error {
	var now int64
	if err := tx.NewRaw("SELECT "+clock).Scan(ctx, &now); err != nil {
		return err
	}
	row, _, err := pendingPlanRow(ctx, tx, now, c.OwnerID, c.OperationID, c.OperationDigest)
	if err != nil {
		return ports.ErrNotFound
	}
	res, err := tx.ExecContext(ctx, `UPDATE automation_challenges SET spent_at=?
		WHERE challenge_digest=? AND operation_row_id=? AND owner_id=? AND operation_digest=?
		AND session_digest=? AND spent_at IS NULL AND expires_at > ?`,
		now, c.ChallengeDigest, row, c.OwnerID, c.OperationDigest, c.SessionDigest, now)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ports.ErrNotFound
	}
	return nil
}
