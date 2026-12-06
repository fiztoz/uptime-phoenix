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
