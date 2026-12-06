package repository_test

import (
	"embed"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/auth"
	httppkg "github.com/fiztoz/uptime-phoenix/internal/adapters/http"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/http/handlers"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository/mariadb"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository/sqlite"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

// Only the HTTP Handler port is exercised by the production router in this contract.
type scopedKeyMetrics struct{ ports.MetricsExporter }

func (scopedKeyMetrics) Handler() (any, error) {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }), nil
}

func TestScopedAPIKeyLifecycle(t *testing.T) {
	for _, engine := range []string{"sqlite", "mariadb"} {
		t.Run(engine, func(t *testing.T) { testScopedAPIKeyLifecycle(t, engine) })
	}
}

func testScopedAPIKeyLifecycle(t *testing.T, engine string) {
	ctx := t.Context()
	f := newProbeRegistryFixture(t, engine)
	var repos repositorySet
	var keys ports.APIKeyRepository
	if engine == "sqlite" {
		r := sqlite.NewRepository(f.db)
		repos = sqliteRepositorySet(r)
		keys = r.APIKeyRepo
	} else {
		r := mariadb.NewRepository(f.db)
		repos = mariadbRepositorySet(r)
		keys = r.APIKeyRepo
	}
	users, permissions, groups, monitors := repos.users, repos.userPermissions, repos.monitorGroups, repos.monitors
	svc := services.NewAuthService(users, keys, auth.NewJWTAuthenticator(strings.Repeat("scoped-key-tests-", 3), 1, users), nil)
	access := services.NewAccessService(users, permissions, groups, monitors)
	createUser := func(name string, admin bool) (*domain.User, string) {
		t.Helper()
		u, err := svc.CreateUser(ctx, name, "Password123", true, admin, "UTC", services.UserCapabilities{})
		if err != nil {
			t.Fatal(err)
		}
		token, err := svc.Login(ctx, name, "Password123")
		if err != nil {
			t.Fatal(err)
		}
		return u, "Bearer " + token
	}
	admin, adminSession := createUser("admin", true)
	member, session := createUser("reader", false)
	createMonitor := func(name string) int64 {
		t.Helper()
		m := &domain.Monitor{UserID: admin.ID, Name: name, Type: "push", Interval: 60, RetryInterval: 5, Timeout: 5, Active: true, Config: map[string]any{"push_token": "redact-this-fixture-secret"}}
		if err := monitors.Create(ctx, m); err != nil {
			t.Fatal(err)
		}
		return m.ID
	}
	visible, hidden := createMonitor("visible"), createMonitor("hidden")
	if err := permissions.Grant(ctx, &domain.UserPermission{UserID: member.ID, MonitorID: &visible}); err != nil {
		t.Fatal(err)
	}
	eh := handlers.NewExtensionHandlers(`[{"id":"service-a","title":"A","path":"/service-a"},{"id":"service-b","title":"B","path":"/service-b"}]`, access)
	router := httppkg.NewRouter(handlers.NewHealthHandlers(func() bool { return true }), handlers.NewAuthHandlers(svc), handlers.NewMonitorHandlers(services.NewMonitorService(monitors, nil), access, nil, groups), nil, nil,
		nil, nil, nil, nil, nil,
		nil, handlers.NewAPIKeyHandlers(svc, access), nil, handlers.NewUserHandlers(svc, access), nil,
		nil, nil, nil, nil, nil,
		nil, nil, nil, nil, eh,
		svc, access, keys, scopedKeyMetrics{}, embed.FS{}, httppkg.RouterOptions{}, nil, "")
	call := func(method, path, credential, body string, want int) string {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", credential)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s returned %d, want %d: %s", method, path, w.Code, want, w.Body.String())
		}
		return w.Body.String()
	}
	memberPath := fmt.Sprintf("/api/users/%d", member.ID)
	capability := memberPath + "/extension-access"
	expires := time.Now().UTC().Add(24 * time.Hour).Format(time.RFC3339)
	makeBody := func(scopes string) string {
		return fmt.Sprintf(`{"name":"reader","scopes":%s,"expires_at":%q}`, scopes, expires)
	}
	mint := func(path, credential, body string) (string, int64) {
		t.Helper()
		raw := call(http.MethodPost, path, credential, body, http.StatusCreated)
		var got handlers.CreateAPIKeyResponse
		if err := json.Unmarshal([]byte(raw), &got); err != nil || got.Key == "" || got.APIKey.ID == 0 {
			t.Fatal("key not created")
		}
		return "ApiKey " + got.Key, got.APIKey.ID
	}
	self := "/api/me/api-keys"
	all := "/api/api-keys"
	call("POST", self, session, makeBody(`["read"]`), 403)
	call("PUT", memberPath, adminSession, `{"can_create_api_keys":true}`, 200)
	call("POST", self, session, `{"scopes":["read"]}`, 400)
	call("POST", self, session, fmt.Sprintf(`{"expires_at":%q}`, time.Now().AddDate(0, 0, 92).Format(time.RFC3339)), 400)
	call("POST", self, session, makeBody(`["invalid"]`), 400)
	call("POST", all, adminSession, makeBody(`["invalid"]`), 400)
	for _, scopes := range []string{`["write"]`, `["metrics"]`, `["ext:*"]`, `["ext:service-a"]`} {
		call("POST", self, session, makeBody(scopes), 403)
	}
	call("PUT", capability, session, `{"grants":[]}`, 403)
	call("PUT", capability, adminSession, `{"grants":[{"extension_id":"service-a","level":"read"}]}`, 200)
	key, keyID := mint(self, session, makeBody(`["read","ext:service-a:read"]`))
	readAdmin, _ := mint(all, adminSession, makeBody(`["read"]`))
	metricKey, metricID := mint(all, adminSession, makeBody(`["metrics"]`))
	call("GET", "/metrics", metricKey, "", 200)
	call("GET", "/metrics", readAdmin, "", 401)
	call("GET", "/metrics", key, "", 401)
	call("GET", "/api/monitors", metricKey, "", 401)
	rows := call("GET", "/api/monitors", key, "", 200)
	var gotMonitors []handlers.MonitorView
	if err := json.Unmarshal([]byte(rows), &gotMonitors); err != nil || len(gotMonitors) != 1 || gotMonitors[0].ID != visible {
		t.Fatalf("wrong visible monitors: %s", rows)
	}
	call("GET", fmt.Sprintf("/api/monitors/%d", hidden), key, "", 404)
	for _, path := range []string{"/api/monitors", fmt.Sprintf("/api/monitors/%d", visible)} {
		if strings.Contains(call("GET", path, readAdmin, "", 200), "redact-this-fixture-secret") {
			t.Fatal("monitor credential leaked")
		}
	}
	call("PUT", fmt.Sprintf("/api/monitors/%d", visible), key, `{}`, 401)
	call("GET", self, key, "", 401)
	catalog := call("GET", "/api/extensions", key, "", 200)
	var entries []handlers.ExtensionView
	if err := json.Unmarshal([]byte(catalog), &entries); err != nil || len(entries) != 1 || entries[0].ID != "service-a" || entries[0].Level != domain.ExtensionRead {
		t.Fatalf("incorrect catalog: %s", catalog)
	}
	call("GET", "/api/extensions/service-a/frame", session, "", 302)
	call("GET", "/api/extensions/service-b/frame", session, "", 404)
	call("PUT", capability, adminSession, `{"grants":[]}`, 200)
	if body := call("GET", "/api/extensions", key, "", 200); strings.TrimSpace(body) != "[]" {
		t.Fatalf("revoked catalog: %s", body)
	}
	call("POST", self, session, makeBody(`["ext:service-a"]`), 403)
	current := call("GET", all, adminSession, "", 200)
	var overview []handlers.APIKeyView
	if err := json.Unmarshal([]byte(current), &overview); err != nil || len(overview) != 3 {
		t.Fatalf("unexpected admin overview %s", current)
	}
	var owned []handlers.APIKeyView
	if err := json.Unmarshal([]byte(call("GET", self, session, "", 200)), &owned); err != nil || len(owned) != 1 || owned[0].UserID != member.ID {
		t.Fatal("self-service included another owner")
	}
	call("DELETE", fmt.Sprintf("%s/%d", self, metricID), session, "", 404)
	call("PUT", memberPath, adminSession, `{"can_create_api_keys":false}`, 200)
	call("GET", "/api/monitors", key, "", 403)
	call("DELETE", fmt.Sprintf("%s/%d", all, keyID), adminSession, "", 204)
	call("GET", "/api/monitors", key, "", 401)
}
