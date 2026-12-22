package repository_test

import (
	"embed"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/auth"
	httppkg "github.com/fiztoz/uptime-phoenix/internal/adapters/http"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/http/handlers"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository/mariadb"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository/sqlite"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

// TestProbeAlertChannelsAPIContract drives the list through the production
// router, auth middleware and real store on both engines: only an admin session
// or an admin write key may use it, refused requests change nothing, and a save
// prepares a new probe configuration without claiming that it was applied.
func TestProbeAlertChannelsAPIContract(t *testing.T) {
	for _, engine := range []string{"sqlite", "mariadb"} {
		t.Run(engine, func(t *testing.T) {
			h := newHubWatchdogFixture(t, engine)
			f, ctx := h.f, t.Context()
			var users ports.UserRepository
			var apiKeys ports.APIKeyRepository
			if engine == "sqlite" {
				users, apiKeys = sqlite.NewRepository(f.db).UserRepo, sqlite.NewAPIKeyRepo(f.db)
			} else {
				users, apiKeys = mariadb.NewRepository(f.db).UserRepo, mariadb.NewAPIKeyRepo(f.db)
			}
			admin, viewer := f.user(t), f.user(t)
			adminUser, err := users.GetByID(ctx, admin)
			if err != nil {
				t.Fatal(err)
			}
			adminUser.IsAdmin = true
			if err := users.Update(ctx, adminUser); err != nil {
				t.Fatal(err)
			}
			jwt := auth.NewJWTAuthenticator(strings.Repeat("alert-list-signing-", 4), 1, users)
			authSvc := services.NewAuthService(users, apiKeys, jwt, nil)
			session := func(id int64) string {
				token, err := jwt.IssueSession(ctx, id)
				if err != nil {
					t.Fatal(err)
				}
				return "Bearer " + token
			}
			key := func(owner int64, scope string) string {
				k, _, err := authSvc.CreateAPIKey(ctx, owner, "alert-list-"+scope, []string{scope}, nil)
				if err != nil {
					t.Fatal(err)
				}
				return "ApiKey " + k
			}
			adminSession, adminWrite := session(admin), key(admin, "write")
			store := repository.NewProbeAlertChannelStore(f.db)
			router := func(opts httppkg.RouterOptions) http.Handler {
				return httppkg.NewRouter(
					handlers.NewHealthHandlers(func() bool { return true }), handlers.NewAuthHandlers(authSvc), nil, nil, nil,
					nil, nil, nil, nil, nil,
					nil, nil, nil, nil, nil,
					nil, nil, nil, nil, nil,
					nil, nil, nil, nil, nil,
					authSvc, services.NewAccessService(users, nil, nil, nil), apiKeys, nil, embed.FS{}, opts, nil, "")
			}
			live := router(httppkg.RouterOptions{ProbeAlertChannels: handlers.NewProbeAlertChannelHandlers(store, true)})
			do := func(e http.Handler, method, path, authorization, body string) *httptest.ResponseRecorder {
				req := httptest.NewRequest(method, path, strings.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				if authorization != "" {
					req.Header.Set("Authorization", authorization)
				}
				rec := httptest.NewRecorder()
				e.ServeHTTP(rec, req)
				return rec
			}
			expect := func(rec *httptest.ResponseRecorder, status int, code, what string) {
				t.Helper()
				if rec.Code != status || (code != "" && !strings.Contains(rec.Body.String(), `"code":"`+code+`"`)) {
					t.Fatalf("%s: %d %s; want %d %s", what, rec.Code, rec.Body.String(), status, code)
				}
			}
			view := func(rec *httptest.ResponseRecorder, what string) handlers.ProbeAlertChannelsView {
				t.Helper()
				expect(rec, http.StatusOK, "", what)
				var out handlers.ProbeAlertChannelsView
				if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
					t.Fatal(err)
				}
				return out
			}
			saved := func(want int64, what string) {
				t.Helper()
				if got, err := store.Get(ctx, h.authority.ProbeID); err != nil || got.Revision != want {
					t.Fatalf("%s: list %+v %v; want revision %d", what, got, err, want)
				}
			}
			path := "/api/probes/" + h.authority.ProbeID + "/alert-channels"
			own := webhookChannel(t, f, "own")
			valid := fmt.Sprintf(`{"expected_revision":"0","channels":[{"notification_id":%d,"include_target":false}]}`, own)

			if got := view(do(live, "GET", path, adminSession, ""), "default list"); got.Revision != "0" || got.Channels == nil || len(got.Channels) != 0 {
				t.Fatalf("default list: %+v", got)
			}
			for _, principal := range []struct {
				header string
				status int
			}{{"", 401}, {key(admin, "read"), 401}, {session(viewer), 403}, {key(viewer, "write"), 403}} {
				expect(do(live, "GET", path, principal.header, ""), principal.status, "", "refused GET")
				expect(do(live, "PUT", path, principal.header, valid), principal.status, "", "refused PUT")
			}
			expect(do(router(httppkg.RouterOptions{}), "PUT", path, adminSession, valid), 501, "alert_channels_unavailable", "unwired hub")
			expect(do(router(httppkg.RouterOptions{ProbeAlertChannels: handlers.NewProbeAlertChannelHandlers(store, false)}), "PUT", path, adminSession, valid), 503, "probes_disabled", "probes disabled")
			expect(do(live, "PUT", path, adminWrite, strings.Replace(valid, fmt.Sprint(own), "987654321", 1)), 400, "invalid_alert_channels", "unknown channel")
			expect(do(live, "PUT", "/api/probes/00000000-0000-4000-8000-000000000000/alert-channels", adminWrite, valid), 404, "probe_not_found", "unknown probe")
			saved(0, "refused requests")

			configs := repository.NewProbeConfigStore(f.db)
			prepared, err := configs.Latest(ctx, h.authority.ProbeID)
			if err != nil {
				t.Fatal(err)
			}
			want := handlers.ProbeAlertChannelsView{Revision: "1", Channels: []handlers.ProbeAlertChannelView{{NotificationID: own}}}
			rec := do(live, "PUT", path, adminWrite, valid)
			if got := view(rec, "save"); !reflect.DeepEqual(got, want) || strings.Contains(rec.Body.String(), "applied") {
				t.Fatalf("save: %s", rec.Body.String())
			}
			if got := view(do(live, "GET", path, adminSession, ""), "read back"); !reflect.DeepEqual(got, want) {
				t.Fatalf("read back: %+v", got)
			}
			next, err := h.syncer.RefreshRemote(ctx, domain.ProbeConfigTarget{HubID: h.authority.HubID, ProbeID: h.authority.ProbeID}, h.at)
			if err != nil || next.Revision != prepared.Revision+1 {
				t.Fatalf("saved list prepared revision %d after %d: %v", next.Revision, prepared.Revision, err)
			}
			var applied int64
			if err := f.db.NewSelect().Table("probe_active_configs").Column("revision").Where("probe_id = ?", h.authority.ProbeID).Scan(ctx, &applied); err != nil || applied != prepared.Revision {
				t.Fatalf("save invented an applied receipt: revision %d %v", applied, err)
			}

			expect(do(live, "PUT", path, adminWrite, valid), 409, "alert_channels_revision_conflict", "stale revision")
			saved(1, "stale revision")
			if _, err := f.db.NewUpdate().Table("probes").Set("enabled = ?", false).Where("id = ?", h.authority.ProbeID).Exec(ctx); err != nil {
				t.Fatal(err)
			}
			expect(do(live, "PUT", path, adminWrite, `{"expected_revision":"1","channels":[]}`), 409, "probe_disabled", "disabled probe")
			saved(1, "disabled probe")
		})
	}
}
