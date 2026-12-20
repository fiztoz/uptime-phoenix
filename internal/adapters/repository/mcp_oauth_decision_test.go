package repository_test

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"testing"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

func TestMCPOAuthDecisionContract(t *testing.T) {
	for _, engine := range []string{"sqlite", "mariadb"} {
		t.Run(engine, func(t *testing.T) { verifyMCPOAuthDecisions(t, engine) })
	}
}

func verifyMCPOAuthDecisions(t *testing.T, engine string) {
	ctx := t.Context()
	f := newTOTPReplayFixture(t, engine)
	a := repository.NewMCPOAuthStore(f.open(t))
	b := repository.NewMCPOAuthStore(f.open(t))
	policy, binding, exchange := oauthContractPolicy(t)
	clock, migration := "unixepoch()", "106_mcp_oauth_decisions"
	if engine == "mariadb" {
		clock, migration = "UNIX_TIMESTAMP()", "105_mcp_oauth_decisions"
	}
	must := func(t *testing.T, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	denied := func(t *testing.T, err error) {
		t.Helper()
		if !errors.Is(err, ports.ErrNotFound) {
			t.Fatal("expected decision refusal, got", err)
		}
	}
	read := func(t *testing.T, query string, args ...any) int64 {
		t.Helper()
		var n int64
		must(t, f.db.NewRaw(query, args...).Scan(ctx, &n))
		return n
	}
	exec := func(t *testing.T, query string, args ...any) {
		t.Helper()
		_, err := f.db.ExecContext(ctx, query, args...)
		must(t, err)
	}
	owner := func(t *testing.T) int64 {
		t.Helper()
		u := &domain.User{Username: rand.Text(), Active: true, Timezone: "UTC"}
		must(t, f.users(f.db).Create(ctx, u))
		return u.ID
	}
	digest := func(raw string) string {
		sum := sha256.Sum256([]byte(raw))
		return hex.EncodeToString(sum[:])
	}
	approval := func(t *testing.T) (domain.MCPOAuthDecision, string) {
		t.Helper()
		sum := sha256.Sum256([]byte(rand.Text()))
		code := "mcpc_" + base64.RawURLEncoding.EncodeToString(sum[:])
		return domain.MCPOAuthDecision{UserID: owner(t), RequestDigest: digest(rand.Text()), IssuedAt: read(t, "SELECT "+clock) - 2,
			Approval: &domain.MCPOAuthApproval{CodeDigest: digest(code), Binding: binding}}, code
	}
	check := func(t *testing.T, d domain.MCPOAuthDecision, decisions, codes int64) {
		t.Helper()
		if read(t, "SELECT COUNT(*) FROM mcp_oauth_decisions WHERE request_digest=?", d.RequestDigest) != decisions ||
			read(t, "SELECT COUNT(*) FROM mcp_oauth_grants WHERE code_digest=? AND user_id=?", d.Approval.CodeDigest, d.UserID) != codes {
			t.Fatal("unexpected decision or grant state")
		}
	}
	t.Run("ApproveAndExchange", func(t *testing.T) {
		d, code := approval(t)
		must(t, a.ConsumeDecision(ctx, d))
		check(t, d, 1, 1)
		if read(t, "SELECT expires_at FROM mcp_oauth_decisions WHERE request_digest=?", d.RequestDigest) != d.IssuedAt+600 {
			t.Fatal("request lifetime restarted at decision")
		}
		other, _ := approval(t)
		other.RequestDigest = d.RequestDigest
		denied(t, b.ConsumeDecision(ctx, other))
		check(t, other, 1, 0)
		pair, err := services.NewMCPOAuthCodes(policy, b).Exchange(ctx, code, exchange)
		must(t, err)
		if pair.Access == "" || pair.Refresh == "" {
			t.Fatal("approved code did not activate")
		}
		exec(t, "DELETE FROM users WHERE id=?", d.UserID)
		check(t, d, 1, 0)
		denied(t, b.ConsumeDecision(ctx, other))
	})
	t.Run("DenyAndReplay", func(t *testing.T) {
		d, _ := approval(t)
		deny := d
		deny.Approval = nil
		must(t, a.ConsumeDecision(ctx, deny))
		denied(t, b.ConsumeDecision(ctx, d))
		denied(t, b.ConsumeDecision(ctx, deny))
		check(t, d, 1, 0)
		if read(t, "SELECT COUNT(*) FROM mcp_oauth_grants WHERE user_id=?", d.UserID) != 0 {
			t.Fatal("denial created a grant")
		}
	})
	t.Run("ConcurrentDecisions", func(t *testing.T) {
		for _, deny := range []bool{false, true} {
			left, _ := approval(t)
			right, _ := approval(t)
			right.RequestDigest = left.RequestDigest
			candidate := right
			if deny {
				candidate.Approval = nil
			}
			start := make(chan struct{})
			first, second := make(chan error, 1), make(chan error, 1)
			go func() { <-start; first <- a.ConsumeDecision(ctx, left) }()
			go func() { <-start; second <- b.ConsumeDecision(ctx, candidate) }()
			close(start)
			x, y := <-first, <-second
			var l, r int64
			if x == nil {
				denied(t, y)
				l = 1
			} else {
				denied(t, x)
				must(t, y)
				if !deny {
					r = 1
				}
			}
			check(t, left, 1, l)
			check(t, right, 1, r)
		}
	})
	t.Run("FailedInsert", func(t *testing.T) {
		d, _ := approval(t)
		must(t, a.CreatePending(ctx, d.UserID, d.Approval.CodeDigest, binding))
		if err := b.ConsumeDecision(ctx, d); err == nil || errors.Is(err, ports.ErrNotFound) {
			t.Fatal("code collision not reported as storage failure")
		}
		check(t, d, 0, 1)
		d.Approval.CodeDigest = digest(rand.Text())
		must(t, a.ConsumeDecision(ctx, d))
		check(t, d, 1, 1)
	})
	t.Run("DeadlineAndOwner", func(t *testing.T) {
		d, _ := approval(t)
		now := read(t, "SELECT "+clock)
		for _, issued := range []int64{now - 600, now + 300} {
			bad := d
			bad.IssuedAt = issued
			denied(t, a.ConsumeDecision(ctx, bad))
			bad.Approval = nil
			denied(t, b.ConsumeDecision(ctx, bad))
			check(t, d, 0, 0)
		}
		exec(t, "UPDATE users SET active=0 WHERE id=?", d.UserID)
		denied(t, a.ConsumeDecision(ctx, d))
		check(t, d, 0, 0)
		exec(t, "UPDATE users SET active=1 WHERE id=?", d.UserID)
		must(t, b.ConsumeDecision(ctx, d))
		check(t, d, 1, 1)
	})
	t.Run("PruneDecisions", func(t *testing.T) {
		d, _ := approval(t)
		must(t, a.ConsumeDecision(ctx, d))
		exec(t, "UPDATE mcp_oauth_grants SET code_expires_at=0 WHERE user_id=?", d.UserID)
		for range 129 {
			exec(t, "INSERT INTO mcp_oauth_decisions (request_digest,expires_at) VALUES (?,0)", digest(rand.Text()))
		}
		for _, remaining := range []int64{1, 0} {
			must(t, b.PruneExpired(ctx))
			if read(t, "SELECT COUNT(*) FROM mcp_oauth_decisions WHERE expires_at=0") != remaining {
				t.Fatal("wrong decision cleanup bound")
			}
			check(t, d, 1, 0)
			denied(t, b.ConsumeDecision(ctx, d))
		}
	})
	t.Run("BrowserChoice", func(t *testing.T) { verifyBrowserChoice(t, f) })
	t.Run("TokenTransport", func(t *testing.T) { verifyTokenTransport(t, f) })
	t.Run("DecisionMigration", func(t *testing.T) {
		must(t, runEngineMigration(t, f.db, engine, migration, "down"))
		var count int
		if err := f.db.NewRaw("SELECT COUNT(*) FROM mcp_oauth_decisions").Scan(ctx, &count); err == nil {
			t.Fatal("decision table survived downgrade")
		}
		must(t, runEngineMigration(t, f.db, engine, migration, "up"))
		d, _ := approval(t)
		must(t, a.ConsumeDecision(ctx, d))
		denied(t, b.ConsumeDecision(ctx, d))
		check(t, d, 1, 1)
	})
}
