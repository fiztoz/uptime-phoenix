package repository

import (
	"context"
	"database/sql"
	"errors"

	"github.com/uptrace/bun"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

// ActiveGrant checks the exact current access digest, both database deadlines
// and the live owner in a single statement. No read survives on a cached grant ID.
func (s *MCPOAuthStore) ActiveGrant(ctx context.Context, digest string) (domain.MCPOAuthGrant, error) {
	var g domain.MCPOAuthGrant
	b := &g.Binding
	err := s.db.NewRaw(`SELECT g.id, g.user_id, g.client_id, g.redirect_uri, g.resource, g.scope, g.code_challenge
		FROM mcp_oauth_grants g JOIN users u ON u.id=g.user_id
		WHERE g.access_digest=? AND u.active=1 AND g.issued_at IS NOT NULL AND g.revoked_at IS NULL
		AND g.access_expires_at > `+s.clock+` AND g.expires_at > `+s.clock, digest).
		Scan(ctx, &g.ID, &g.UserID, &b.ClientID, &b.RedirectURI, &b.Resource, &b.Scope, &b.CodeChallenge)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.MCPOAuthGrant{}, ports.ErrNotFound
	}
	if err != nil {
		return domain.MCPOAuthGrant{}, err
	}
	return g, nil
}

// ListOwned excludes pending codes and revoked or expired grants. Access expiry
// is deliberately not a filter: a refreshable app must still be revocable.
func (s *MCPOAuthStore) ListOwned(ctx context.Context, userID, beforeID int64, limit int) ([]domain.MCPOAuthIssuedGrant, error) {
	query := `SELECT g.id, g.user_id, g.client_id, g.redirect_uri, g.resource, g.scope,
		g.code_challenge, g.issued_at, g.expires_at
		FROM mcp_oauth_grants g JOIN users u ON u.id=g.user_id
		WHERE g.user_id=? AND u.active=1 AND g.issued_at IS NOT NULL
		AND g.revoked_at IS NULL AND g.expires_at > ` + s.clock
	args := []any{userID}
	if beforeID > 0 {
		query += " AND g.id < ?"
		args = append(args, beforeID)
	}
	rows, err := s.db.QueryContext(ctx, query+" ORDER BY g.id DESC LIMIT ?", append(args, limit)...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var grants []domain.MCPOAuthIssuedGrant
	for rows.Next() {
		var g domain.MCPOAuthIssuedGrant
		b := &g.Binding
		if err := rows.Scan(&g.ID, &g.UserID, &b.ClientID, &b.RedirectURI, &b.Resource,
			&b.Scope, &b.CodeChallenge, &g.IssuedAt, &g.ExpiresAt); err != nil {
			return nil, err
		}
		grants = append(grants, g)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return grants, nil
}

// RevokeOwned serializes with code redemption and token rotation. Revocation
// applies to the grant, not just one generation of access and refresh tokens.
func (s *MCPOAuthStore) RevokeOwned(ctx context.Context, userID, grantID int64) error {
	return s.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := lockMCPOAuthOwner(ctx, tx, userID); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `UPDATE mcp_oauth_grants SET revoked_at=`+s.clock+`
			WHERE id=? AND user_id=? AND issued_at IS NOT NULL AND revoked_at IS NULL`, grantID, userID)
		if err != nil {
			return err
		}
		return requireOneGrant(res)
	})
}
