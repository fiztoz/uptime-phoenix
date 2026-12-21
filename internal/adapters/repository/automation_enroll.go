package repository

import (
	"context"
	"fmt"
	"time"

	"github.com/uptrace/bun"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

var _ ports.AutomationKeyEnroller = (*AutomationStore)(nil)

// maxListedEnrollments bounds the settings list. Every enrollment needs a new
// key, so an owner reaching this has made hundreds of keys.
const maxListedEnrollments = 200

// IssueEnrollmentChallenge stores a fresh challenge for the active owner in
// one session. Any unspent challenge of that owner and session is replaced.
func (s *AutomationStore) IssueEnrollmentChallenge(ctx context.Context, c domain.AutomationEnrollmentChallenge) (domain.AutomationEnrollmentChallenge, error) {
	if err := domain.ValidateAutomationEnrollmentChallenge(c); err != nil {
		return domain.AutomationEnrollmentChallenge{}, err
	}
	err := s.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := lockAutomationOwner(ctx, tx, c.OwnerID); err != nil {
			return err
		}
		now, err := s.now(ctx, tx)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM automation_enrollment_challenges
			WHERE owner_id=? AND ((session_digest=? AND spent_at IS NULL) OR expires_at <= ?)`,
			c.OwnerID, c.SessionDigest, now); err != nil {
			return err
		}
		expires := now + int64(domain.AutomationChallengeLifetime/time.Second)
		if _, err := tx.ExecContext(ctx, `INSERT INTO automation_enrollment_challenges
			(owner_id, challenge_digest, session_digest, created_at, expires_at) VALUES (?, ?, ?, ?, ?)`,
			c.OwnerID, c.ChallengeDigest, c.SessionDigest, now, expires); err != nil {
			return err
		}
		c.ExpiresAt = time.Unix(expires, 0).UTC()
		return nil
	})
	if err != nil {
		return domain.AutomationEnrollmentChallenge{}, err
	}
	return c, nil
}

// CreateEnrolledKey spends the owner's challenge, stores the new key and its
// enrollment in one commit. The key is new by construction, so the storage
// checks of CreateEnrollment (fresh, unused, full transport scope) hold.
func (s *AutomationStore) CreateEnrolledKey(ctx context.Context, c domain.AutomationEnrollmentChallenge, key *domain.APIKey, e domain.AutomationEnrollment) (domain.AutomationEnrollment, error) {
	if err := domain.ValidateAutomationEnrollmentChallenge(c); err != nil {
		return domain.AutomationEnrollment{}, ports.ErrNotFound
	}
	if key == nil || key.ID != 0 || key.UserID != c.OwnerID || e.OwnerID != c.OwnerID || !key.Active ||
		key.LastUsedAt != nil || !domain.ValidAutomationDigest(key.KeyHash) {
		return domain.AutomationEnrollment{}, fmt.Errorf("%w: enrolled key must be new and belong to the owner", domain.ErrValidation)
	}
	actions, err := validateEnrollmentShape(e)
	if err != nil {
		return domain.AutomationEnrollment{}, err
	}
	var stored domain.AutomationEnrollment
	err = s.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		revision, err := lockAutomationOwner(ctx, tx, c.OwnerID)
		if err != nil {
			return err
		}
		now, err := s.now(ctx, tx)
		if err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `UPDATE automation_enrollment_challenges SET spent_at=?
			WHERE challenge_digest=? AND owner_id=? AND session_digest=? AND spent_at IS NULL AND expires_at > ?`,
			now, c.ChallengeDigest, c.OwnerID, c.SessionDigest, now)
		if err != nil {
			return err
		}
		spent, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if spent != 1 {
			return ports.ErrNotFound
		}
		m := APIKeyModelFromDomain(key)
		if m.CreatedAt.IsZero() {
			m.CreatedAt = time.Unix(now, 0).UTC()
		}
		if _, err := tx.NewInsert().Model(m).Exec(ctx); err != nil {
			return err
		}
		e.KeyID = m.ID
		if _, err := s.insertEnrollment(ctx, tx, revision, e, actions); err != nil {
			return err
		}
		if stored, err = readEnrollment(ctx, tx, m.ID); err != nil {
			return err
		}
		key.ID, key.CreatedAt = m.ID, m.CreatedAt
		return nil
	})
	if err != nil {
		return domain.AutomationEnrollment{}, err
	}
	return stored, nil
}

// ListEnrollments returns the owner's enrollments with their keys, newest first.
func (s *AutomationStore) ListEnrollments(ctx context.Context, ownerID int64) ([]domain.AutomationEnrollmentSummary, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT key_id, created_at FROM automation_enrollments
		WHERE owner_id=? ORDER BY id DESC LIMIT ?`, ownerID, maxListedEnrollments)
	if err != nil {
		return nil, err
	}
	var keyIDs []int64
	created := map[int64]int64{}
	for rows.Next() {
		var keyID, at int64
		if err := rows.Scan(&keyID, &at); err != nil {
			_ = rows.Close()
			return nil, err
		}
		keyIDs = append(keyIDs, keyID)
		created[keyID] = at
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(keyIDs) == 0 {
		return []domain.AutomationEnrollmentSummary{}, nil
	}
	var keys []APIKeyModel
	if err := s.db.NewSelect().Model(&keys).Where("user_id = ?", ownerID).
		Where("id IN (?)", bun.List(keyIDs)).Scan(ctx); err != nil {
		return nil, err
	}
	byID := make(map[int64]*APIKeyModel, len(keys))
	for i := range keys {
		byID[keys[i].ID] = &keys[i]
	}
	out := make([]domain.AutomationEnrollmentSummary, 0, len(keyIDs))
	for _, keyID := range keyIDs {
		key, ok := byID[keyID]
		if !ok {
			continue
		}
		e, err := readEnrollment(ctx, s.db, keyID)
		if err != nil {
			return nil, err
		}
		out = append(out, domain.AutomationEnrollmentSummary{
			Enrollment: e, KeyName: key.Name, KeyLastUsedAt: key.LastUsedAt,
			CreatedAt: time.Unix(created[keyID], 0).UTC(),
		})
	}
	return out, nil
}
