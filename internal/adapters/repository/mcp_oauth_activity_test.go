package repository_test

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

func activityMigration(t *testing.T, f totpReplayFixture, direction string) {
	t.Helper()
	name := "107_mcp_oauth_activity"
	if f.engine == "mariadb" {
		name = "106_mcp_oauth_activity"
	}
	if err := runEngineMigration(t, f.db, f.engine, name, direction); err != nil {
		t.Fatal(err)
	}
}

// TestMCPOAuthActivityContract defines grant activity as an accepted access
// token, nothing else, and checks it against each engine's clock and locks.
func TestMCPOAuthActivityContract(t *testing.T) {
	for _, engine := range []string{"sqlite", "mariadb"} {
		t.Run(engine, func(t *testing.T) {
			f := newTOTPReplayFixture(t, engine)
			for _, name := range []string{"NoInferredUse", "RecordedUse", "OwnerLockOrder", "ConcurrentRefresh", "ActivityMigration"} {
				t.Run(name, func(t *testing.T) { verifyMCPOAuthActivity(t, f, name) })
			}
		})
	}
}

func verifyMCPOAuthActivity(t *testing.T, f totpReplayFixture, scenario string) {
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	clock := "unixepoch()"
	if f.engine == "mariadb" {
		clock = "UNIX_TIMESTAMP()"
	}
	user := &domain.User{Username: "oauth-activity-" + scenario, Active: true, Timezone: "UTC"}
	must(f.users(f.db).Create(ctx, user))
	policy, binding, exchange := oauthContractPolicy(t)
	refresh := services.MCPOAuthRefreshRequest{ClientID: binding.ClientID, Resource: binding.Resource}
	// Independent pools: issuer, MCP resource server, raw storage and browser owner.
	codes := services.NewMCPOAuthCodes(policy, repository.NewMCPOAuthStore(f.open(t)))
	reader := services.NewMCPOAuthAccess(policy, repository.NewMCPOAuthStore(f.open(t)))
	store := repository.NewMCPOAuthStore(f.open(t))
	owner := services.NewMCPOAuthAccess(policy, repository.NewMCPOAuthStore(f.open(t)))
	digest := func(raw string) string {
		d := sha256.Sum256([]byte(raw))
		return hex.EncodeToString(d[:])
	}
	issue := func(t *testing.T) (int64, services.MCPOAuthTokens) {
		t.Helper()
		code, err := codes.IssueAfterConsent(ctx, user.ID, binding)
		must(err)
		pair, err := codes.Exchange(ctx, code, exchange)
		must(err)
		var id int64
		must(f.db.NewRaw("SELECT id FROM mcp_oauth_grants WHERE access_digest=?", digest(pair.Access)).Scan(ctx, &id))
		return id, pair
	}
	now := func(t *testing.T) int64 {
		t.Helper()
		var v int64
		must(f.db.NewRaw("SELECT "+clock).Scan(ctx, &v))
		return v
	}
	lastUse := func(t *testing.T, id int64) sql.NullInt64 {
		t.Helper()
		var v sql.NullInt64
		must(f.db.NewRaw("SELECT last_used_at FROM mcp_oauth_grants WHERE id=?", id).Scan(ctx, &v))
		return v
	}
	unused := func(t *testing.T, id int64, after string) {
		t.Helper()
		if v := lastUse(t, id); v.Valid {
			t.Fatalf("%s recorded use at %d", after, v.Int64)
		}
	}
	exec := func(t *testing.T, query string, args ...any) {
		t.Helper()
		_, err := f.db.ExecContext(ctx, query, args...)
		must(err)
	}
	accept := func(t *testing.T, pair services.MCPOAuthTokens) {
		t.Helper()
		if _, _, err := reader.Authenticate(ctx, pair.Access); err != nil {
			t.Fatal("current access token refused:", err)
		}
	}

	switch scenario {
	case "NoInferredUse":
		id, pair := issue(t)
		unused(t, id, "issuance")
		next, err := codes.Refresh(ctx, pair.Refresh, refresh)
		must(err)
		unused(t, id, "refresh")
		// The superseded token is refused and stays unrecorded, even when the
		// store is called directly without the service's live lookup.
		if _, _, err := reader.Authenticate(ctx, pair.Access); !errors.Is(err, services.ErrMCPOAuthGrant) {
			t.Fatal("superseded access accepted:", err)
		}
		must(store.RecordUse(ctx, digest(pair.Access)))
		unused(t, id, "a superseded access token")
		for _, deadline := range []string{"access_expires_at", "expires_at"} {
			var saved int64
			must(f.db.NewRaw("SELECT "+deadline+" FROM mcp_oauth_grants WHERE id=?", id).Scan(ctx, &saved))
			exec(t, "UPDATE mcp_oauth_grants SET "+deadline+"=0 WHERE id=?", id)
			must(store.RecordUse(ctx, digest(next.Access)))
			unused(t, id, "an expired "+deadline)
			exec(t, "UPDATE mcp_oauth_grants SET "+deadline+"=? WHERE id=?", saved, id)
		}
		exec(t, "UPDATE users SET active=0 WHERE id=?", user.ID)
		must(store.RecordUse(ctx, digest(next.Access)))
		unused(t, id, "an inactive owner")
		exec(t, "UPDATE users SET active=1 WHERE id=?", user.ID)
		must(owner.RevokeOwned(ctx, user.ID, id))
		must(store.RecordUse(ctx, digest(next.Access)))
		unused(t, id, "revocation")
		var pending int64
		code, err := codes.IssueAfterConsent(ctx, user.ID, binding)
		must(err)
		must(f.db.NewRaw("SELECT id FROM mcp_oauth_grants WHERE code_digest=?", digest(code)).Scan(ctx, &pending))
		unused(t, pending, "a pending code")

	case "RecordedUse":
		idle, _ := issue(t)
		id, pair := issue(t)
		before := now(t)
		accept(t, pair)
		after := now(t)
		first := lastUse(t, id)
		if !first.Valid || first.Int64 < before || first.Int64 > after {
			t.Fatalf("use %v outside database time [%d, %d]", first, before, after)
		}
		unused(t, idle, "another grant's use")
		accept(t, pair)
		if lastUse(t, id) != first {
			t.Fatal("use rewritten within the activity interval")
		}
		// A margin of ten seconds keeps the not-yet-due case off the boundary.
		recent := now(t) - domain.MCPOAuthActivityIntervalSeconds + 10
		exec(t, "UPDATE mcp_oauth_grants SET last_used_at=? WHERE id=?", recent, id)
		accept(t, pair)
		if v := lastUse(t, id); v.Int64 != recent {
			t.Fatal("use rewritten before the interval elapsed:", v.Int64-recent)
		}
		due := now(t) - domain.MCPOAuthActivityIntervalSeconds
		exec(t, "UPDATE mcp_oauth_grants SET last_used_at=? WHERE id=?", due, id)
		accept(t, pair)
		if v := lastUse(t, id); v.Int64 < due+domain.MCPOAuthActivityIntervalSeconds {
			t.Fatal("use not advanced after the interval:", v.Int64-due)
		}
		// A database clock that moved backward never rewinds a recorded use.
		future := now(t) + 3600
		exec(t, "UPDATE mcp_oauth_grants SET last_used_at=? WHERE id=?", future, id)
		accept(t, pair)
		if v := lastUse(t, id); v.Int64 != future {
			t.Fatal("recorded use moved backward")
		}
		page, err := owner.ListOwned(ctx, user.ID, 0)
		must(err)
		seen := map[int64]int64{}
		for _, app := range page.Applications {
			seen[app.GrantID] = app.LastUsedAt.Unix()
			if app.GrantID == idle && !app.LastUsedAt.IsZero() {
				t.Fatal("unused grant listed with a last use")
			}
		}
		if seen[id] != future {
			t.Fatal("listing omitted the recorded use")
		}

	case "OwnerLockOrder":
		// Writing the grant row before locking the owner deadlocks InnoDB
		// against a concurrent refresh (observed as Error 1213). The race is
		// too rare to catch by repetition, so check the order directly: a due
		// write must wait for the owner. SQLite serializes every writer, so
		// only MariaDB can tell the two orders apart.
		id, pair := issue(t)
		tx, err := f.db.BeginTx(ctx, nil)
		must(err)
		defer func() { _ = tx.Rollback() }()
		_, err = tx.ExecContext(ctx, "UPDATE users SET id=id WHERE id=?", user.ID)
		must(err)
		done := make(chan error, 1)
		go func() { done <- store.RecordUse(ctx, digest(pair.Access)) }()
		select {
		case err := <-done:
			t.Fatal("use recorded without waiting for the owner lock:", err)
		case <-time.After(300 * time.Millisecond):
		}
		must(tx.Commit())
		select {
		case err := <-done:
			must(err)
		case <-time.After(30 * time.Second):
			t.Fatal("use still blocked after the owner lock was released")
		}
		if !lastUse(t, id).Valid {
			t.Fatal("use not recorded after the owner lock was released")
		}

	case "ConcurrentRefresh":
		// Neither recording nor rotation may fail when they race.
		for range 24 {
			id, pair := issue(t)
			var wg sync.WaitGroup
			start := make(chan struct{})
			errs := make(chan error, 4)
			for range 3 {
				wg.Go(func() { <-start; errs <- store.RecordUse(ctx, digest(pair.Access)) })
			}
			var next services.MCPOAuthTokens
			wg.Go(func() {
				<-start
				var err error
				next, err = codes.Refresh(ctx, pair.Refresh, refresh)
				errs <- err
			})
			close(start)
			wg.Wait()
			close(errs)
			for err := range errs {
				must(err)
			}
			// Whichever committed first, the replacement is live and recordable.
			exec(t, "UPDATE mcp_oauth_grants SET last_used_at=NULL WHERE id=?", id)
			accept(t, next)
			if !lastUse(t, id).Valid {
				t.Fatal("replacement access not recorded")
			}
		}

	case "ActivityMigration":
		id, pair := issue(t)
		accept(t, pair)
		if !lastUse(t, id).Valid {
			t.Fatal("accepted access not recorded")
		}
		activityMigration(t, f, "down")
		var v sql.NullInt64
		if err := f.db.NewRaw("SELECT last_used_at FROM mcp_oauth_grants WHERE id=?", id).Scan(ctx, &v); err == nil {
			t.Fatal("down migration retained last use")
		}
		activityMigration(t, f, "up")
		// Upgrading never backfills activity from issuance or refresh dates.
		unused(t, id, "the upgrade")
		accept(t, pair)
		if !lastUse(t, id).Valid {
			t.Fatal("use not recorded after upgrade")
		}
	}
}
