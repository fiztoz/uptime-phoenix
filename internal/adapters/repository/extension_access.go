package repository

import (
	"context"
	"database/sql"
	"errors"
	"sort"
	"time"

	"github.com/uptrace/bun"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

// ExtensionAccessStore is shared by both SQL-backed user repositories.
type ExtensionAccessStore struct{ db *bun.DB }

// NewExtensionAccessStore creates the user grant store.
func NewExtensionAccessStore(db *bun.DB) *ExtensionAccessStore { return &ExtensionAccessStore{db: db} }

// ExtensionGrants returns explicit grants in stable catalog-ID order.
func (s *ExtensionAccessStore) ExtensionGrants(ctx context.Context, id int64) ([]domain.ExtensionGrant, error) {
	return readExtensionGrants(ctx, s.db, id)
}

func readExtensionGrants(ctx context.Context, db bun.IDB, id int64) ([]domain.ExtensionGrant, error) {
	out := []domain.ExtensionGrant{}
	err := db.NewRaw("SELECT extension_id, level, granted_by, granted_at FROM user_extension_access WHERE user_id = ? ORDER BY extension_id", id).Scan(ctx, &out)
	return out, err
}

// ReplaceExtensionGrants serializes all replacements on the user row. Authority
// is re-checked inside the same transaction so a demotion cannot race it.
func (s *ExtensionAccessStore) ReplaceExtensionGrants(ctx context.Context, actorID, userID int64, next []domain.ExtensionGrant, at time.Time) error {
	return s.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := authorizeExtensionMutation(ctx, tx, actorID, userID); err != nil {
			return err
		}
		old, err := readExtensionGrants(ctx, tx, userID)
		if err != nil {
			return err
		}
		before := make(map[string]domain.ExtensionLevel, len(old))
		after := make(map[string]domain.ExtensionLevel, len(next))
		ids := make([]string, 0, len(old)+len(next))
		for _, g := range old {
			before[g.ExtensionID] = g.Level
			ids = append(ids, g.ExtensionID)
		}
		for _, g := range next {
			if before[g.ExtensionID] == "" {
				ids = append(ids, g.ExtensionID)
			}
			after[g.ExtensionID] = g.Level
		}
		sort.Strings(ids)
		for _, id := range ids {
			if before[id] != after[id] {
				if err := writeExtensionChange(ctx, tx, userID, id, before[id], after[id], actorID, at.UTC()); err != nil {
					return err
				}
			}
		}
		// Only the wildcard view is controlled by the legacy capability. Higher
		// grants stay admin-managed across OIDC capability refreshes.
		view := after["*"] == domain.ExtensionView
		var current bool
		if err := tx.NewRaw("SELECT can_view_extensions FROM users WHERE id=?", userID).Scan(ctx, &current); err != nil {
			return err
		}
		if current == view {
			return nil
		}
		if _, err := tx.ExecContext(ctx, "UPDATE users SET can_view_extensions=? WHERE id=?", view, userID); err != nil {
			return err
		}
		return bumpPrivilegeRevision(ctx, tx, userID)
	})
}

// SetExtensionGrant changes exactly one exact grant on the same serialized
// boundary as a bulk replacement, so it neither loses a concurrent edit nor
// rewrites an unrelated grant's auditor or timestamp. An empty level revokes.
func (s *ExtensionAccessStore) SetExtensionGrant(ctx context.Context, actorID, userID int64, extensionID string, level domain.ExtensionLevel, at time.Time) ([]domain.ExtensionGrant, error) {
	var result []domain.ExtensionGrant
	err := s.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := authorizeExtensionMutation(ctx, tx, actorID, userID); err != nil {
			return err
		}
		grants, err := readExtensionGrants(ctx, tx, userID)
		if err != nil {
			return err
		}
		var current domain.ExtensionLevel
		for _, g := range grants {
			if g.ExtensionID == extensionID {
				current = g.Level
				break
			}
		}
		// Re-applying the stored level is a true no-op: no audit row, and the
		// original grantor and timestamp survive. The database CHECK constraint
		// rejects an unknown level, which rolls the whole change back.
		if current != level {
			if err := writeExtensionChange(ctx, tx, userID, extensionID, current, level, actorID, at.UTC()); err != nil {
				return err
			}
			if grants, err = readExtensionGrants(ctx, tx, userID); err != nil {
				return err
			}
		}
		result = grants
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// authorizeExtensionMutation re-checks live administrator authority inside the
// transaction and requires the target row to exist. It first row-locks the actor
// and the target: ascending lock order also handles two administrators editing
// each other, and every grant mutation takes the same path so a single-grant
// change and a bulk replacement cannot interleave.
func authorizeExtensionMutation(ctx context.Context, tx bun.Tx, actorID, userID int64) error {
	for _, id := range []int64{min(actorID, userID), max(actorID, userID)} {
		if _, err := tx.ExecContext(ctx, "UPDATE users SET id=id WHERE id=?", id); err != nil {
			return err
		}
		if actorID == userID {
			break
		}
	}
	var admin bool
	if err := tx.NewRaw("SELECT active AND is_admin FROM users WHERE id=?", actorID).Scan(ctx, &admin); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if !admin {
		return domain.ErrUnauthorized
	}
	var target int64
	if err := tx.NewRaw("SELECT id FROM users WHERE id=?", userID).Scan(ctx, &target); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ports.ErrNotFound
		}
		return err
	}
	return nil
}

func writeExtensionChange(ctx context.Context, tx bun.Tx, userID int64, id string, old, next domain.ExtensionLevel, actor int64, at time.Time) error {
	if old != "" {
		if _, err := tx.ExecContext(ctx, "DELETE FROM user_extension_access WHERE user_id=? AND extension_id=?", userID, id); err != nil {
			return err
		}
	}
	if next != "" {
		if _, err := tx.ExecContext(ctx, "INSERT INTO user_extension_access (user_id,extension_id,level,granted_by,granted_at) VALUES (?,?,?,?,?)", userID, id, next, actor, at); err != nil {
			return err
		}
	}
	_, err := tx.ExecContext(ctx, "INSERT INTO user_extension_access_audit (user_id,extension_id,old_level,new_level,granted_by,granted_at) VALUES (?,?,?,?,?,?)", userID, id, old, next, actor, at)
	return err
}

// InsertUserWithExtensionGrant creates a user and preserves a legacy/OIDC
// wildcard capability in the caller's transaction.
func InsertUserWithExtensionGrant(ctx context.Context, tx bun.Tx, m *UserModel) error {
	if _, err := tx.NewInsert().Model(m).Exec(ctx); err != nil {
		return err
	}
	if m.CanViewExtensions {
		return writeExtensionChange(ctx, tx, m.ID, "*", "", domain.ExtensionView, 0, m.UpdatedAt)
	}
	return nil
}

// UpdateUserWithAccess atomically updates the profile and synchronizes only
// an explicitly supplied legacy view flag with its wildcard grant.
func UpdateUserWithAccess(ctx context.Context, db *bun.DB, u *domain.User, changeView, changeKeys bool) error {
	m := UserModelFromDomain(u)
	m.UpdatedAt = time.Now().UTC()
	exclude := UserUpdateExcludedColumns()
	if !changeKeys {
		exclude = append(exclude, "can_create_api_keys")
	}
	if !changeView {
		exclude = append(exclude, "can_view_extensions")
	}
	return db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		// Lock the row before reading it so the privilege comparison and the
		// revision bump cannot interleave with another update, and SQLite never
		// upgrades a read lock.
		if _, err := tx.ExecContext(ctx, "UPDATE users SET id=id WHERE id=?", u.ID); err != nil {
			return err
		}
		before, err := readUserPrivileges(ctx, tx, u.ID)
		if err != nil {
			return err
		}
		if _, err := tx.NewUpdate().Model(m).ExcludeColumn(exclude...).WherePK().Exec(ctx); err != nil {
			return err
		}
		after, err := readUserPrivileges(ctx, tx, u.ID)
		if err != nil {
			return err
		}
		if before != nil && after != nil && !domain.SamePrivileges(before, after) {
			if err := bumpPrivilegeRevision(ctx, tx, u.ID); err != nil {
				return err
			}
		}
		if !changeView {
			return nil
		}
		var old domain.ExtensionLevel
		err := tx.NewRaw("SELECT level FROM user_extension_access WHERE user_id=? AND extension_id='*'", u.ID).Scan(ctx, &old)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		switch {
		case old == "" && u.CanViewExtensions:
			return writeExtensionChange(ctx, tx, u.ID, "*", "", domain.ExtensionView, 0, m.UpdatedAt)
		case old == domain.ExtensionView && !u.CanViewExtensions:
			return writeExtensionChange(ctx, tx, u.ID, "*", old, "", 0, m.UpdatedAt)
		default:
			return nil
		}
	})
}
