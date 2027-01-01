package repository_test

import (
	"testing"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository/mariadb"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository/sqlite"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

// What a caller gives to Create is what is stored, also where the value is the
// zero value and the column has another default.
func TestCreateStoresTheGivenValues(t *testing.T) {
	for _, engine := range []string{"sqlite", "mariadb"} {
		t.Run(engine, func(t *testing.T) {
			f := newProbeRegistryFixture(t, engine)
			var repos repositorySet
			var incidents ports.IncidentRepository
			var proxies ports.ProxyRepository
			var keys ports.APIKeyRepository
			if engine == "sqlite" {
				r := sqlite.NewRepository(f.db)
				repos, incidents, proxies, keys = sqliteRepositorySet(r), r.IncidentRepo, r.ProxyRepo, r.APIKeyRepo
			} else {
				r := mariadb.NewRepository(f.db)
				repos, incidents, proxies, keys = mariadbRepositorySet(r), r.IncidentRepo, r.ProxyRepo, r.APIKeyRepo
			}
			ctx := t.Context()
			userID, monitorID := f.user(t), f.monitor(t)
			check := func(t *testing.T, err error, name string, got, want any) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
				if got != want {
					t.Errorf("%s = %v, want %v", name, got, want)
				}
			}
			for _, on := range []bool{false, true} {
				name := map[bool]string{false: "off", true: "on"}[on]
				t.Run(name, func(t *testing.T) {
					user := &domain.User{Username: "user-" + name, PasswordHash: "x", Timezone: "UTC", Active: on}
					if err := repos.users.Create(ctx, user); err != nil {
						t.Fatal(err)
					}
					storedUser, err := repos.users.GetByID(ctx, user.ID)
					check(t, err, "user active", storedUser != nil && storedUser.Active, on)

					window := &domain.MaintenanceWindow{UserID: userID, Title: "window", Strategy: "cron", CronExpr: "0 2 * * *", Duration: 60, Timezone: "UTC", Active: on}
					if err := repos.maintenance.Create(ctx, window); err != nil {
						t.Fatal(err)
					}
					storedWindow, err := repos.maintenance.GetByID(ctx, window.ID)
					check(t, err, "maintenance window active", storedWindow != nil && storedWindow.Active, on)

					page := &domain.StatusPage{Slug: "page-" + name, Title: "Page", Theme: "auto", Published: on, ShowPoweredBy: on}
					if err := repos.statusPages.Create(ctx, page); err != nil {
						t.Fatal(err)
					}
					storedPage, err := repos.statusPages.GetByID(ctx, page.ID)
					check(t, err, "powered-by mark", storedPage != nil && storedPage.ShowPoweredBy, on)

					incident := &domain.Incident{StatusPageID: page.ID, Title: "incident", Style: "info", Active: on, Pinned: on}
					if err := incidents.Create(ctx, incident); err != nil {
						t.Fatal(err)
					}
					storedIncident, err := incidents.GetByID(ctx, incident.ID)
					check(t, err, "incident active", storedIncident != nil && storedIncident.Active, on)
					check(t, err, "incident pinned", storedIncident != nil && storedIncident.Pinned, on)

					proxy := &domain.Proxy{UserID: userID, Protocol: "http", Host: "proxy.test", Port: 8080, Active: on}
					if err := proxies.Create(ctx, proxy); err != nil {
						t.Fatal(err)
					}
					storedProxy, err := proxies.GetByID(ctx, proxy.ID)
					check(t, err, "proxy active", storedProxy != nil && storedProxy.Active, on)

					key := &domain.APIKey{UserID: userID, Name: "key", KeyHash: "digest-" + name, Scopes: []string{"read"}, Active: on}
					if err := keys.Create(ctx, key); err != nil {
						t.Fatal(err)
					}
					storedKey, err := keys.GetByHash(ctx, key.KeyHash)
					check(t, err, "API key active", storedKey != nil && storedKey.Active, on)
				})
			}
			t.Run("first place", func(t *testing.T) {
				group := &domain.MonitorGroup{UserID: userID, Name: "first", Condition: domain.GroupConditionWorstOfChildren, Weight: 0}
				if err := repos.monitorGroups.Create(ctx, group); err != nil {
					t.Fatal(err)
				}
				stored, err := repos.monitorGroups.GetByID(ctx, group.ID)
				if err != nil {
					t.Fatal(err)
				}
				check(t, nil, "group weight", stored.Weight, 0)

				page := &domain.StatusPage{Slug: "order", Title: "Page", Theme: "auto"}
				if err := repos.statusPages.Create(ctx, page); err != nil {
					t.Fatal(err)
				}
				if err := repos.statusPageMonitors.AddMonitor(ctx, page.ID, monitorID, 0); err != nil {
					t.Fatal(err)
				}
				links, err := repos.statusPageMonitors.ListByStatusPage(ctx, page.ID)
				if err != nil || len(links) != 1 {
					t.Fatalf("monitors of the page: %v, %v", links, err)
				}
				check(t, nil, "display order", links[0].DisplayOrder, 0)
			})
		})
	}
}
