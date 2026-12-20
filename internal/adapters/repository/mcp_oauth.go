package repository

import (
	"context"
	"database/sql"
	"errors"

	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

// MCPOAuthStore keeps a code and its resulting grant on one row. Pending rows
// have no credential digests; issued rows retain the code digest for replay detection.
type MCPOAuthStore struct {
	db    *bun.DB
	clock string
}

// NewMCPOAuthStore uses the database UTC epoch clock across all replicas.
func NewMCPOAuthStore(db *bun.DB) *MCPOAuthStore {
	clock := "unixepoch()"
	if db.Dialect().Name() == dialect.MySQL {
		clock = "UNIX_TIMESTAMP()"
	}
	return &MCPOAuthStore{db: db, clock: clock}
}

// Lock the subject before the first snapshot read. This serializes grants
// with deactivation/deletion and avoids a SQLite read-to-write lock upgrade.
func lockMCPOAuthOwner(ctx context.Context, tx bun.Tx, userID int64) error {
	if _, err := tx.ExecContext(ctx, "UPDATE users SET id=id WHERE id=?", userID); err != nil {
		return err
	}
	var active bool
	err := tx.NewRaw("SELECT active FROM users WHERE id=?", userID).Scan(ctx, &active)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !active) {
		return ports.ErrNotFound
	}
	return err
}

// CreatePending records an approved binding with a 60-second code lifetime.
func (s *MCPOAuthStore) CreatePending(ctx context.Context, userID int64, digest string, b domain.MCPOAuthBinding) error {
	return s.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := lockMCPOAuthOwner(ctx, tx, userID); err != nil {
			return err
		}
		return s.insertPending(ctx, tx, userID, digest, b)
	})
}

// The caller holds the active owner lock for the duration of this transaction.
func (s *MCPOAuthStore) insertPending(ctx context.Context, tx bun.Tx, userID int64, digest string, b domain.MCPOAuthBinding) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO mcp_oauth_grants
		(user_id, client_id, redirect_uri, resource, scope, code_challenge, code_digest, code_expires_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, `+s.clock+` + 60)`,
		userID, b.ClientID, b.RedirectURI, b.Resource, b.Scope, b.CodeChallenge, digest)
	return err
}

// Redeem atomically activates a pending grant or revokes a previously issued
// grant on proven replay. A wrong verifier never changes the grant.
func (s *MCPOAuthStore) Redeem(ctx context.Context, digest string, tokens domain.MCPOAuthTokenDigests, verify func(domain.MCPOAuthBinding) error) error {
	// This lookup is only a lock-order hint. Re-read the binding under the lock.
	var userID int64
	err := s.db.NewRaw("SELECT user_id FROM mcp_oauth_grants WHERE code_digest=?", digest).Scan(ctx, &userID)
	if errors.Is(err, sql.ErrNoRows) {
		return ports.ErrNotFound
	}
	if err != nil {
		return err
	}
	var replay bool
	err = s.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := lockMCPOAuthOwner(ctx, tx, userID); err != nil {
			return err
		}
		var b domain.MCPOAuthBinding
		err := tx.NewRaw(`SELECT client_id, redirect_uri, resource, scope, code_challenge, issued_at IS NOT NULL
			FROM mcp_oauth_grants WHERE code_digest=? AND user_id=? AND revoked_at IS NULL`, digest, userID).
			Scan(ctx, &b.ClientID, &b.RedirectURI, &b.Resource, &b.Scope, &b.CodeChallenge, &replay)
		if errors.Is(err, sql.ErrNoRows) {
			return ports.ErrNotFound
		}
		if err != nil {
			return err
		}
		if err := verify(b); err != nil {
			return err
		}
		if replay {
			_, err := tx.ExecContext(ctx, `UPDATE mcp_oauth_grants SET revoked_at=`+s.clock+`
				WHERE code_digest=? AND user_id=? AND issued_at IS NOT NULL AND revoked_at IS NULL`, digest, userID)
			return err // Commit revocation before reporting the invalid grant.
		}
		res, err := tx.ExecContext(ctx, `UPDATE mcp_oauth_grants SET
			issued_at=`+s.clock+`, access_digest=?, refresh_digest=?,
			access_expires_at=`+s.clock+` + 600, expires_at=`+s.clock+` + 2592000
			WHERE code_digest=? AND user_id=? AND issued_at IS NULL AND revoked_at IS NULL
			AND code_expires_at > `+s.clock, tokens.Access, tokens.Refresh, digest, userID)
		if err != nil {
			return err
		}
		if err := requireOneGrant(res); err != nil {
			return err
		}
		res, err = tx.ExecContext(ctx, `INSERT INTO mcp_oauth_refresh_tokens (digest, grant_id)
			SELECT refresh_digest, id FROM mcp_oauth_grants WHERE code_digest=? AND user_id=?`, digest, userID)
		if err != nil {
			return err
		}
		return requireOneGrant(res)
	})
	if err == nil && replay {
		return ports.ErrNotFound
	}
	return err
}

func requireOneGrant(res sql.Result) error {
	n, err := res.RowsAffected()
	if err == nil && n != 1 {
		return ports.ErrNotFound
	}
	return err
}

// Rotate consumes the current refresh token once. All its predecessors remain
// bound to this grant until the grant is removed, so replay survives restarts.
func (s *MCPOAuthStore) Rotate(ctx context.Context, digest string, tokens domain.MCPOAuthTokenDigests, verify func(domain.MCPOAuthBinding) error) error {
	const lookup = ` FROM mcp_oauth_refresh_tokens r JOIN mcp_oauth_grants g ON g.id=r.grant_id WHERE r.digest=?`
	var grantID, userID int64
	err := s.db.NewRaw("SELECT g.id, g.user_id"+lookup, digest).Scan(ctx, &grantID, &userID)
	if errors.Is(err, sql.ErrNoRows) {
		return ports.ErrNotFound
	}
	if err != nil {
		return err
	}
	var replay bool
	err = s.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := lockMCPOAuthOwner(ctx, tx, userID); err != nil {
			return err
		}
		var b domain.MCPOAuthBinding
		var scheduled, now int64
		err := tx.NewRaw(`SELECT g.client_id, g.redirect_uri, g.resource, g.scope, g.code_challenge,
			g.refresh_digest <> r.digest, g.refresh_scheduled_until, `+s.clock+lookup+` AND g.id=? AND g.user_id=? AND g.issued_at IS NOT NULL
			AND g.revoked_at IS NULL AND g.expires_at > `+s.clock, digest, grantID, userID).
			Scan(ctx, &b.ClientID, &b.RedirectURI, &b.Resource, &b.Scope, &b.CodeChallenge, &replay, &scheduled, &now)
		if errors.Is(err, sql.ErrNoRows) {
			return ports.ErrNotFound
		}
		if err != nil {
			return err
		}
		if err := verify(b); err != nil {
			return err
		}
		if replay {
			_, err := tx.ExecContext(ctx, `UPDATE mcp_oauth_grants SET revoked_at=`+s.clock+`
				WHERE id=? AND user_id=? AND revoked_at IS NULL`, grantID, userID)
			return err // Do not roll back the revocation when denying replay.
		}

		// Only a current, correctly bound token can spend a slot. A spent
		// token must trigger replay revocation even with an exhausted budget.
		next, err := domain.NextMCPRefreshSchedule(now, scheduled)
		if err != nil {
			return err
		}
		// Never extend the original grant. The replacement access token may
		// have less than ten minutes left, even if the previous one expired.
		res, err := tx.ExecContext(ctx, `UPDATE mcp_oauth_grants SET access_digest=?, refresh_digest=?,
			access_expires_at=CASE WHEN expires_at < `+s.clock+` + 600 THEN expires_at ELSE `+s.clock+` + 600 END,
			refresh_scheduled_until=?
			WHERE id=? AND user_id=? AND refresh_digest=? AND refresh_scheduled_until=?
			AND revoked_at IS NULL AND expires_at > `+s.clock,
			tokens.Access, tokens.Refresh, next, grantID, userID, digest, scheduled)
		if err != nil {
			return err
		}
		if err := requireOneGrant(res); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, "INSERT INTO mcp_oauth_refresh_tokens (digest, grant_id) VALUES (?, ?)", tokens.Refresh, grantID)
		return err
	})
	if err == nil && replay {
		return ports.ErrNotFound
	}
	return err
}
