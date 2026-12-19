package repository

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"math"

	"github.com/go-sql-driver/mysql"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

func validDecisionDigest(value string) bool {
	if len(value) != 2*sha256.Size {
		return false
	}
	raw, err := hex.DecodeString(value)
	return err == nil && hex.EncodeToString(raw) == value
}

// ConsumeDecision records a verified browser decision once, and creates the
// pending code in the same commit only on approval. The caller must authenticate
// the session and validate the review and binding before submitting a decision.
func (s *MCPOAuthStore) ConsumeDecision(ctx context.Context, d domain.MCPOAuthDecision) error {
	if d.UserID <= 0 || !validDecisionDigest(d.RequestDigest) || d.IssuedAt <= 0 ||
		d.IssuedAt > math.MaxInt64-domain.MCPOAuthRequestLifetimeSeconds ||
		(d.Approval != nil && !validDecisionDigest(d.Approval.CodeDigest)) {
		return ports.ErrNotFound
	}
	deadline := d.IssuedAt + domain.MCPOAuthRequestLifetimeSeconds
	return s.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := lockMCPOAuthOwner(ctx, tx, d.UserID); err != nil {
			return err
		}
		// Distinct sessions or owners can review the same original request.
		// Only its globally unique digest fences that race. No owner or grant
		// FK: deleting either must not reopen a still-live request.
		stmt := `INSERT INTO mcp_oauth_decisions (request_digest, expires_at) VALUES (?, ?)`
		if s.db.Dialect().Name() == dialect.SQLite {
			stmt += ` ON CONFLICT(request_digest) DO NOTHING`
		}
		res, err := tx.ExecContext(ctx, stmt, d.RequestDigest, deadline)
		if err != nil {
			var duplicate *mysql.MySQLError
			if errors.As(err, &duplicate) && duplicate.Number == 1062 {
				return ports.ErrNotFound
			}
			return err
		}
		if err := requireOneGrant(res); err != nil {
			return err
		}
		// Check time after both potentially blocking writes. MariaDB's clock
		// functions otherwise reflect statement start, before any lock wait.
		if a := d.Approval; a != nil {
			if err := s.insertPending(ctx, tx, d.UserID, a.CodeDigest, a.Binding); err != nil {
				return err
			}
		}
		var now int64
		if err := tx.NewRaw("SELECT "+s.clock).Scan(ctx, &now); err != nil {
			return err
		}
		if now < d.IssuedAt || now >= deadline {
			return ports.ErrNotFound
		}
		return nil
	})
}
