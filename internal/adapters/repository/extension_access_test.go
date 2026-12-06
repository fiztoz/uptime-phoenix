package repository_test

import (
	"errors"
	"testing"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository/mariadb"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository/sqlite"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

func TestExtensionAccessStoreContract(t *testing.T) {
	for _, engine := range []string{"sqlite", "mariadb"} {
		t.Run(engine, func(t *testing.T) {
			f := newProbeRegistryFixture(t, engine)
			migration := "100_user_extension_access"
			var users ports.UserRepository = mariadb.NewUserRepo(f.db)
			if engine == "sqlite" {
				migration = "101_user_extension_access"
				users = sqlite.NewUserRepo(f.db)
			}
			ctx := t.Context()
			create := func(name string, admin, view bool) *domain.User {
				t.Helper()
				u := &domain.User{Username: name, IsAdmin: admin, Active: true, PasswordHash: "hash", Timezone: "UTC", CanViewExtensions: view}
				if err := users.Create(ctx, u); err != nil {
					t.Fatal(err)
				}
				return u
			}
			admin := create("grant-admin", true, false)
			member := create("grant-member", false, true)
			// Rehearse migration on a populated predecessor, including the legacy grant.
			if err := runEngineMigration(t, f.db, engine, migration, "down"); err != nil {
				t.Fatal(err)
			}
			if err := runEngineMigration(t, f.db, engine, migration, "up"); err != nil {
				t.Fatal(err)
			}
			svc := services.NewAccessService(users, nil, nil, nil)
			svc.SetExtensionCatalog([]string{"one", "two"})
			grants, err := svc.ListExtensionAccess(ctx, admin.ID, member.ID)
			if err != nil || len(grants) != 1 || grants[0].ExtensionID != "*" || grants[0].Level != domain.ExtensionView || grants[0].GrantedBy != 0 {
				t.Fatalf("backfill: %+v %v", grants, err)
			}
			stale, err := users.GetByID(ctx, member.ID)
			if err != nil {
				t.Fatal(err)
			}
			if err = svc.ReplaceExtensionAccess(ctx, admin.ID, member.ID, []domain.ExtensionGrant{{ExtensionID: "one", Level: domain.ExtensionRead, GrantedBy: member.ID}, {ExtensionID: "two", Level: domain.ExtensionWrite}}); err != nil {
				t.Fatal(err)
			}
			if err = svc.ReplaceExtensionAccess(ctx, member.ID, member.ID, nil); !errors.Is(err, domain.ErrUnauthorized) {
				t.Fatalf("non-admin edit: %v", err)
			}
			if err = users.(ports.ExtensionGrantRepository).ReplaceExtensionGrants(ctx, member.ID, member.ID, nil, time.Now().UTC()); !errors.Is(err, domain.ErrUnauthorized) {
				t.Fatalf("database admin fence: %v", err)
			}
			grants, err = svc.ListExtensionAccess(ctx, admin.ID, member.ID)
			if err != nil || len(grants) != 2 || grants[0].ExtensionID != "one" || grants[0].GrantedBy != admin.ID || grants[0].GrantedAt.IsZero() {
				t.Fatalf("save metadata: %+v %v", grants, err)
			}
			if _, err = f.db.ExecContext(ctx, "UPDATE users SET can_create_api_keys=1 WHERE id=?", member.ID); err != nil {
				t.Fatal(err)
			}
			// An unrelated legacy/OIDC profile update holding an older snapshot must
			// preserve a concurrent key permission change and the revoked global view.
			writer := users.(ports.UserAccessUpdater)
			if err = writer.UpdateWithAccess(ctx, stale, false, false); err != nil {
				t.Fatal(err)
			}
			reloaded, err := users.GetByID(ctx, member.ID)
			if err != nil || reloaded.CanViewExtensions || !reloaded.CanCreateAPIKeys {
				t.Fatalf("stale profile update: %+v %v", reloaded, err)
			}
			var auditCount int
			if err = f.db.NewRaw("SELECT COUNT(*) FROM user_extension_access_audit WHERE user_id=? AND granted_by=?", member.ID, admin.ID).Scan(ctx, &auditCount); err != nil || auditCount != 3 {
				t.Fatalf("audit=%d %v", auditCount, err)
			}
			// Setting a legacy/OIDC view flag adds wildcard view. Removing it keeps
			// both named grants and does not overwrite administrator-managed levels.
			reloaded.CanViewExtensions = true
			if err = writer.UpdateWithAccess(ctx, reloaded, true, false); err != nil {
				t.Fatal(err)
			}
			reloaded.CanViewExtensions = false
			if err = writer.UpdateWithAccess(ctx, reloaded, true, false); err != nil {
				t.Fatal(err)
			}
			if gs, err := svc.ListExtensionAccess(ctx, admin.ID, member.ID); err != nil || len(gs) != 2 {
				t.Fatalf("legacy update: %+v %v", gs, err)
			}
			// A database error on the new insert also rolls back revocations/audits made
			// earlier in this replacement. Exercise the adapter's atomicity boundary.
			err = users.(ports.ExtensionGrantRepository).ReplaceExtensionGrants(ctx, admin.ID, member.ID, []domain.ExtensionGrant{{ExtensionID: "z", Level: "invalid"}}, time.Now().UTC())
			if err == nil {
				t.Fatal("invalid persisted grant accepted")
			}
			if gs, err := svc.ListExtensionAccess(ctx, admin.ID, member.ID); err != nil || len(gs) != 2 || gs[1].Level != domain.ExtensionWrite {
				t.Fatalf("partial grant change: %+v %v", gs, err)
			}
			if err = f.db.NewRaw("SELECT COUNT(*) FROM user_extension_access_audit WHERE user_id=? AND granted_by=?", member.ID, admin.ID).Scan(ctx, &auditCount); err != nil || auditCount != 3 {
				t.Fatalf("partial audit=%d %v", auditCount, err)
			}
		})
	}
}

// TestExtensionAccessStoreSetGrantPreservesOtherGrants proves the single-grant
// mutation writes exactly one row: unrelated grants keep their level, grantor
// and timestamp, the legacy wildcard capability is never re-derived, and a level
// the schema rejects rolls the whole change back.
func TestExtensionAccessStoreSetGrantPreservesOtherGrants(t *testing.T) {
	for _, engine := range []string{"sqlite", "mariadb"} {
		t.Run(engine, func(t *testing.T) {
			f := newProbeRegistryFixture(t, engine)
			var users ports.UserRepository = mariadb.NewUserRepo(f.db)
			if engine == "sqlite" {
				users = sqlite.NewUserRepo(f.db)
			}
			ctx := t.Context()
			create := func(name string, admin bool) *domain.User {
				t.Helper()
				u := &domain.User{Username: name, IsAdmin: admin, Active: true, PasswordHash: "hash", Timezone: "UTC"}
				if err := users.Create(ctx, u); err != nil {
					t.Fatal(err)
				}
				return u
			}
			first := create("exact-first-admin", true)
			second := create("exact-second-admin", true)
			member := create("exact-member", false)
			grants := users.(ports.ExtensionGrantRepository)
			svc := services.NewAccessService(users, nil, nil, nil)
			if err := svc.ReplaceExtensionAccess(ctx, first.ID, member.ID, []domain.ExtensionGrant{
				{ExtensionID: "*", Level: domain.ExtensionView},
				{ExtensionID: "one", Level: domain.ExtensionView},
				{ExtensionID: "two", Level: domain.ExtensionWrite},
			}); err != nil {
				t.Fatal(err)
			}
			stored := func(id string) domain.ExtensionGrant {
				t.Helper()
				rows := []domain.ExtensionGrant{}
				if err := f.db.NewRaw("SELECT extension_id, level, granted_by, granted_at FROM user_extension_access WHERE user_id=? AND extension_id=?", member.ID, id).Scan(ctx, &rows); err != nil {
					t.Fatal(err)
				}
				if len(rows) != 1 {
					t.Fatalf("grant %q rows: %+v", id, rows)
				}
				return rows[0]
			}
			audits := func(id string) int {
				t.Helper()
				var n int
				if err := f.db.NewRaw("SELECT COUNT(*) FROM user_extension_access_audit WHERE user_id=? AND extension_id=?", member.ID, id).Scan(ctx, &n); err != nil {
					t.Fatal(err)
				}
				return n
			}
			legacyFlag := func() bool {
				t.Helper()
				u, err := users.GetByID(ctx, member.ID)
				if err != nil {
					t.Fatal(err)
				}
				return u.CanViewExtensions
			}
			wildcardBefore, twoBefore := stored("*"), stored("two")
			if !legacyFlag() {
				t.Fatal("seeded wildcard view did not set can_view_extensions")
			}
			// A different administrator raises exactly one exact grant.
			out, err := svc.SetExtensionAccess(ctx, second.ID, member.ID, "one", domain.ExtensionWrite)
			if err != nil {
				t.Fatal(err)
			}
			if len(out) != 3 || out[0].ExtensionID != "*" || out[1].ExtensionID != "one" || out[2].ExtensionID != "two" {
				t.Fatalf("resulting grants: %+v", out)
			}
			if out[1].Level != domain.ExtensionWrite || out[1].GrantedBy != second.ID {
				t.Fatalf("changed grant attribution: %+v", out[1])
			}
			oneAfter := stored("one")
			if oneAfter.Level != domain.ExtensionWrite || oneAfter.GrantedBy != second.ID {
				t.Fatalf("persisted change: %+v", oneAfter)
			}
			// Unrelated rows keep their original grantor and timestamp, so the audit
			// trail of the first administrator is not rewritten.
			if got := stored("*"); got.Level != wildcardBefore.Level || got.GrantedBy != wildcardBefore.GrantedBy || !got.GrantedAt.Equal(wildcardBefore.GrantedAt) {
				t.Fatalf("wildcard rewritten: before %+v after %+v", wildcardBefore, got)
			}
			if got := stored("two"); got.Level != twoBefore.Level || got.GrantedBy != twoBefore.GrantedBy || !got.GrantedAt.Equal(twoBefore.GrantedAt) {
				t.Fatalf("unrelated grant rewritten: before %+v after %+v", twoBefore, got)
			}
			if !legacyFlag() {
				t.Fatal("exact mutation resynchronized the legacy wildcard capability")
			}
			if n := audits("one"); n != 2 {
				t.Fatalf("audit rows for one=%d want 2", n)
			}
			if n := audits("*"); n != 1 {
				t.Fatalf("audit rows for wildcard=%d want 1", n)
			}
			// Re-applying the stored level is a no-op, not a new grant seen.
			if _, err := svc.SetExtensionAccess(ctx, second.ID, member.ID, "one", domain.ExtensionWrite); err != nil {
				t.Fatal(err)
			}
			if n := audits("one"); n != 2 {
				t.Fatalf("idempotent set wrote audit rows=%d want 2", n)
			}
			if got := stored("one"); !got.GrantedAt.Equal(oneAfter.GrantedAt) || got.GrantedBy != second.ID {
				t.Fatalf("idempotent set rewrote attribution: before %+v after %+v", oneAfter, got)
			}
			// A level the schema rejects must roll back the revocation performed
			// earlier in the same transaction.
			if _, err := grants.SetExtensionGrant(ctx, second.ID, member.ID, "one", "invalid", time.Now().UTC()); err == nil {
				t.Fatal("invalid level accepted")
			}
			if got := stored("one"); got.Level != domain.ExtensionWrite || !got.GrantedAt.Equal(oneAfter.GrantedAt) {
				t.Fatalf("failed level left a partial change: %+v", got)
			}
			if n := audits("one"); n != 2 {
				t.Fatalf("failed level wrote audit rows=%d want 2", n)
			}
			// An empty level revokes the exact grant only.
			out, err = svc.SetExtensionAccess(ctx, second.ID, member.ID, "one", "")
			if err != nil {
				t.Fatal(err)
			}
			if len(out) != 2 || out[0].ExtensionID != "*" || out[1].ExtensionID != "two" {
				t.Fatalf("revoked grants: %+v", out)
			}
			var remaining int
			if err := f.db.NewRaw("SELECT COUNT(*) FROM user_extension_access WHERE user_id=? AND extension_id='one'", member.ID).Scan(ctx, &remaining); err != nil || remaining != 0 {
				t.Fatalf("revoked row still present: %d %v", remaining, err)
			}
			var last struct {
				OldLevel  string    `bun:"old_level"`
				NewLevel  string    `bun:"new_level"`
				GrantedBy int64     `bun:"granted_by"`
				GrantedAt time.Time `bun:"granted_at"`
			}
			if err := f.db.NewRaw("SELECT old_level, new_level, granted_by, granted_at FROM user_extension_access_audit WHERE user_id=? AND extension_id='one' ORDER BY id DESC LIMIT 1", member.ID).Scan(ctx, &last); err != nil {
				t.Fatal(err)
			}
			if last.OldLevel != string(domain.ExtensionWrite) || last.NewLevel != "" || last.GrantedBy != second.ID || last.GrantedAt.IsZero() {
				t.Fatalf("revoke audit: %+v", last)
			}
			if !legacyFlag() {
				t.Fatal("revoke dropped the legacy wildcard capability")
			}
			// The database, not only the service, refuses an unauthorized actor and
			// an unknown target.
			if _, err := grants.SetExtensionGrant(ctx, member.ID, member.ID, "two", domain.ExtensionRead, time.Now().UTC()); !errors.Is(err, domain.ErrUnauthorized) {
				t.Fatalf("database admin fence: %v", err)
			}
			if _, err := grants.SetExtensionGrant(ctx, second.ID, 987654, "two", domain.ExtensionRead, time.Now().UTC()); !errors.Is(err, ports.ErrNotFound) {
				t.Fatalf("unknown target: %v", err)
			}
			if got := stored("two"); got.Level != domain.ExtensionWrite {
				t.Fatalf("rejected mutation changed a grant: %+v", got)
			}
		})
	}
}
