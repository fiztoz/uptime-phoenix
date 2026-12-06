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

// ReplaceExtensionGrants serializes all replacements on the user row. It locks
// the actor at the same boundary so a demotion cannot race the authorization.
func (s *ExtensionAccessStore) ReplaceExtensionGrants(ctx context.Context, actorID, userID int64, next []domain.ExtensionGrant, at time.Time) error {
	return s.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		// Ascending lock order also handles two administrators editing each other.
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
		_, err = tx.ExecContext(ctx, "UPDATE users SET can_view_extensions=? WHERE id=?", after["*"] == domain.ExtensionView, userID)
		return err
	})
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
		if _, err := tx.NewUpdate().Model(m).ExcludeColumn(exclude...).WherePK().Exec(ctx); err != nil {
			return err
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
