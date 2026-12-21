package repository_test

import (
	"embed"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/auth"
	httppkg "github.com/fiztoz/uptime-phoenix/internal/adapters/http"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/http/handlers"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/http/middleware"
	phoenixmcp "github.com/fiztoz/uptime-phoenix/internal/adapters/mcp"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

// TestMCPOAuthEnablement drives OAuth for external MCP clients through the
// production router, mounted as bootstrap mounts it when MCP_OAUTH_ENABLED is
// true: behind a trusted TLS-terminating proxy, on two replicas with separate
// database handles. Each step runs on the other replica from the last, so
// nothing passes on in-process state.
func TestMCPOAuthEnablement(t *testing.T) {
	for _, engine := range []string{"sqlite", "mariadb"} {
		t.Run(engine, func(t *testing.T) { verifyMCPOAuthEnablement(t, newTOTPReplayFixture(t, engine)) })
	}
}

func verifyMCPOAuthEnablement(t *testing.T, f totpReplayFixture) {
	ctx := t.Context()
	policy, binding, exchange := oauthContractPolicy(t)
	installation := strings.Repeat("enablement-key-", 3)
	proxies := []netip.Prefix{netip.MustParsePrefix("10.0.0.2/32")}
	const origin = "https://phoenix.example"
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}

	repos, setupKeys := bearerRepos(f.engine, f.open(t))
	setupAuth := services.NewAuthService(repos.users, setupKeys, auth.NewJWTAuthenticator(installation, 1, repos.users), nil)
	owner, err := setupAuth.CreateUser(ctx, "enable-owner", "SafePassword1", true, false, "UTC", services.UserCapabilities{})
	must(err)
	admin, err := setupAuth.CreateUser(ctx, "enable-admin", "SafePassword1", true, true, "UTC", services.UserCapabilities{})
	must(err)
	visible := createMonitor(t, ctx, repos, admin.ID, "enable-visible")
	createMonitor(t, ctx, repos, admin.ID, "enable-hidden")
	must(repos.userPermissions.Grant(ctx, &domain.UserPermission{UserID: owner.ID, MonitorID: &visible.ID}))
	session, err := auth.NewJWTAuthenticator(installation, 1, repos.users).IssueSession(ctx, owner.ID)
	must(err)

	replica := func() *echo.Echo {
		t.Helper()
		db := f.open(t)
		repos, keys := bearerRepos(f.engine, db)
		authSvc := services.NewAuthService(repos.users, keys, auth.NewJWTAuthenticator(installation, 1, repos.users), nil)
		access := services.NewAccessService(repos.users, repos.userPermissions, repos.monitorGroups, repos.monitors)
		store := repository.NewMCPOAuthStore(db)
		browser, err := services.NewMCPOAuthBrowser(policy, installation, store)
		must(err)
		oauth := services.NewMCPOAuthAccess(policy, store)
		routes := &httppkg.MCPOAuthRoutes{
			Browser:      handlers.NewMCPOAuthBrowserHandlers(browser, proxies),
			Token:        handlers.NewMCPOAuthTokenHandlers(services.NewMCPOAuthCodes(policy, store), proxies),
			Discovery:    handlers.NewMCPOAuthDiscoveryHandlers(policy),
			Applications: handlers.NewMCPOAuthApplicationHandlers(oauth, proxies),
		}
		ext := handlers.NewExtensionHandlers("[]", access)
		reads := &phoenixmcp.Reads{Access: access, Monitors: services.NewMonitorService(repos.monitors, nil),
			CatalogReads: phoenixmcp.CatalogReads{Auth: authSvc, Extensions: ext}}
		return httppkg.NewRouter(handlers.NewHealthHandlers(func() bool { return true }), handlers.NewAuthHandlers(authSvc), nil, nil, nil,
			nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, ext, authSvc, access, keys, nil, embed.FS{},
			httppkg.RouterOptions{MCP: phoenixmcp.NewHandler(reads), MCPOAuth: oauth, MCPOAuthRoutes: routes, TrustedProxyCIDRs: proxies}, nil, "")
	}
	a, b := replica(), replica()

	// send arrives the way production traffic does: plain HTTP from the trusted
	// proxy, which reports the client and the HTTPS it terminated.
	send := func(server *echo.Echo, method, path string, body io.Reader, client string, headers map[string]string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, "http://phoenix.example"+path, body)
		r.RemoteAddr = "10.0.0.2:4000"
		r.Header.Set("X-Forwarded-Proto", "https")
		r.Header.Set("X-Forwarded-For", client)
		for k, v := range headers {
			r.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		server.ServeHTTP(w, r)
		return w
	}
	const browserIP = "198.51.100.10"
	sessionHeaders := map[string]string{"Authorization": "Bearer " + session, "Origin": origin}
	mcp := func(server *echo.Echo, authorization, tool string) *httptest.ResponseRecorder {
		t.Helper()
		params, _ := json.Marshal(map[string]any{"name": tool, "arguments": map[string]any{}})
		headers := map[string]string{"Content-Type": "application/json", "Accept": "application/json, text/event-stream",
			"MCP-Protocol-Version": "2025-06-18"}
		if authorization != "" {
			headers["Authorization"] = authorization
		}
		return send(server, http.MethodPost, "/api/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":`+string(params)+`}`), browserIP, headers)
	}
	const challenge = `Bearer resource_metadata="https://phoenix.example/.well-known/oauth-protected-resource/api/mcp", scope="mcp:read"`

	t.Run("Discovery", func(t *testing.T) {
		var resource struct {
			Resource             string   `json:"resource"`
			AuthorizationServers []string `json:"authorization_servers"`
		}
		w := send(a, http.MethodGet, handlers.MCPOAuthResourceMetadataPath+"/api/mcp", nil, browserIP, nil)
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &resource) != nil ||
			resource.Resource != origin+"/api/mcp" || len(resource.AuthorizationServers) != 1 || resource.AuthorizationServers[0] != origin {
			t.Fatalf("protected resource: %d %s", w.Code, w.Body)
		}
		var server struct {
			Issuer, AuthorizationEndpoint, TokenEndpoint string
		}
		w = send(b, http.MethodGet, handlers.MCPOAuthServerMetadataPath, nil, browserIP, nil)
		raw := map[string]json.RawMessage{}
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &raw) != nil {
			t.Fatalf("authorization server: %d %s", w.Code, w.Body)
		}
		_ = json.Unmarshal(raw["issuer"], &server.Issuer)
		_ = json.Unmarshal(raw["authorization_endpoint"], &server.AuthorizationEndpoint)
		_ = json.Unmarshal(raw["token_endpoint"], &server.TokenEndpoint)
		if server.Issuer != origin || server.AuthorizationEndpoint != origin+"/oauth/authorize" || server.TokenEndpoint != origin+"/oauth/token" {
			t.Fatalf("authorization server: %+v", server)
		}
		// An unauthenticated MCP request is pointed at that metadata.
		if w := mcp(a, "", "phoenix_whoami"); w.Code != http.StatusUnauthorized || w.Header().Get("WWW-Authenticate") != challenge {
			t.Fatalf("unauthenticated MCP: %d %q", w.Code, w.Header().Get("WWW-Authenticate"))
		}
	})

	var tokens map[string]string
	t.Run("ConsentAndExchange", func(t *testing.T) {
		q := url.Values{"response_type": {"code"}, "client_id": {binding.ClientID}, "redirect_uri": {binding.RedirectURI},
			"resource": {binding.Resource}, "scope": {binding.Scope}, "code_challenge": {binding.CodeChallenge},
			"code_challenge_method": {"S256"}, "state": {"opaque-state"}}
		w := send(a, http.MethodGet, "/oauth/authorize?"+q.Encode(), nil, browserIP, nil)
		cookies := w.Result().Cookies()
		if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/oauth/consent" || len(cookies) != 1 {
			t.Fatalf("authorize: %d %q %d cookies", w.Code, w.Header().Get("Location"), len(cookies))
		}
		handoff := cookies[0].Name + "=" + cookies[0].Value
		consent := func(server *echo.Echo, step, body string) map[string]json.RawMessage {
			t.Helper()
			headers := map[string]string{"Cookie": handoff, "Content-Type": "application/json"}
			for k, v := range sessionHeaders {
				headers[k] = v
			}
			w := send(server, http.MethodPost, "/api/auth/mcp-consent/"+step, strings.NewReader(body), browserIP, headers)
			out := map[string]json.RawMessage{}
			if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &out) != nil {
				t.Fatalf("%s: %d %s", step, w.Code, w.Body)
			}
			return out
		}
		review := consent(b, "review", "")
		decision, _ := json.Marshal(map[string]any{"review_id": review["review_id"], "decision": "allow"})
		var callback string
		must(json.Unmarshal(consent(a, "decision", string(decision))["redirect_uri"], &callback))
		values, err := url.ParseQuery(strings.TrimPrefix(callback, binding.RedirectURI+"?"))
		if err != nil || !strings.HasPrefix(callback, binding.RedirectURI+"?") || values.Get("state") != "opaque-state" || values.Get("iss") != origin {
			t.Fatalf("callback %q", callback)
		}
		form := url.Values{"grant_type": {"authorization_code"}, "code": {values.Get("code")}, "redirect_uri": {exchange.RedirectURI},
			"client_id": {exchange.ClientID}, "code_verifier": {exchange.Verifier}, "resource": {exchange.Resource}}
		w = send(b, http.MethodPost, "/oauth/token", strings.NewReader(form.Encode()), "203.0.113.20",
			map[string]string{"Content-Type": "application/x-www-form-urlencoded"})
		if w.Code != http.StatusOK || w.Header().Get("Cache-Control") != "no-store" || json.Unmarshal(w.Body.Bytes(), &tokens) != nil || tokens["token_type"] != "Bearer" {
			t.Fatalf("token: %d %s", w.Code, w.Body)
		}
	})
	if tokens == nil {
		t.FailNow()
	}
	bearer := "Bearer " + tokens["access_token"]

	t.Run("BearerAcrossReplicas", func(t *testing.T) {
		for _, server := range []*echo.Echo{a, b} {
			w := mcp(server, bearer, "phoenix_whoami")
			if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"kind":"oauth"`) || !strings.Contains(w.Body.String(), `"client_id":"desktop"`) {
				t.Fatalf("whoami: %d %s", w.Code, w.Body)
			}
		}
		w := mcp(a, bearer, "phoenix_list_monitors")
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "enable-visible") || strings.Contains(w.Body.String(), "enable-hidden") {
			t.Fatalf("list monitors: %d %s", w.Code, w.Body)
		}
	})

	var grantID string
	t.Run("ConnectedApplications", func(t *testing.T) {
		w := send(b, http.MethodGet, "/api/auth/connected-applications", nil, browserIP, map[string]string{"Authorization": "Bearer " + session})
		var page struct {
			Applications []struct {
				GrantID    string  `json:"grant_id"`
				ClientID   string  `json:"client_id"`
				LastUsedAt *string `json:"last_used_at"`
			} `json:"applications"`
		}
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &page) != nil || len(page.Applications) != 1 ||
			page.Applications[0].ClientID != "desktop" || page.Applications[0].LastUsedAt == nil {
			t.Fatalf("list: %d %s", w.Code, w.Body)
		}
		grantID = page.Applications[0].GrantID
		// Neither the app's own token nor an API key can see or manage grants:
		// these routes are session-only.
		exp := time.Now().Add(time.Hour)
		key, _, err := setupAuth.CreateAPIKey(ctx, admin.ID, "enable-key", []string{"read", "write"}, &exp)
		must(err)
		for name, credential := range map[string]string{"oauth": bearer, "api-key": "ApiKey " + key} {
			if w := send(a, http.MethodGet, "/api/auth/connected-applications", nil, browserIP, map[string]string{"Authorization": credential}); w.Code != http.StatusUnauthorized {
				t.Fatalf("%s listed connections: %d", name, w.Code)
			}
			if w := send(b, http.MethodDelete, "/api/auth/connected-applications/"+grantID, nil, browserIP,
				map[string]string{"Authorization": credential, "Origin": origin}); w.Code != http.StatusUnauthorized {
				t.Fatalf("%s revoked a connection: %d", name, w.Code)
			}
		}
	})

	t.Run("RevocationEverywhere", func(t *testing.T) {
		if w := send(a, http.MethodDelete, "/api/auth/connected-applications/"+grantID, nil, browserIP, sessionHeaders); w.Code != http.StatusNoContent {
			t.Fatalf("revoke: %d %s", w.Code, w.Body)
		}
		w := mcp(b, bearer, "phoenix_whoami")
		if w.Code != http.StatusUnauthorized || w.Header().Get("WWW-Authenticate") != challenge+`, error="invalid_token"` {
			t.Fatalf("revoked token at /api/mcp: %d %q", w.Code, w.Header().Get("WWW-Authenticate"))
		}
		form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {tokens["refresh_token"]},
			"client_id": {exchange.ClientID}, "resource": {exchange.Resource}}
		w = send(a, http.MethodPost, "/oauth/token", strings.NewReader(form.Encode()), "203.0.113.21",
			map[string]string{"Content-Type": "application/x-www-form-urlencoded"})
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), `"invalid_grant"`) {
			t.Fatalf("refresh after revoke: %d %s", w.Code, w.Body)
		}
	})

	// Admission runs before any handler, per client IP as the trusted proxy
	// reports it, and each endpoint has its own budget.
	t.Run("Admission", func(t *testing.T) {
		const client = "203.0.113.99"
		for i := range middleware.MCPOAuthTokenAttempts {
			if w := send(a, http.MethodPost, "/oauth/token", nil, client, nil); w.Code != http.StatusBadRequest {
				t.Fatalf("token request %d: %d", i+1, w.Code)
			}
		}
		w := send(a, http.MethodPost, "/oauth/token", nil, client, nil)
		if w.Code != http.StatusTooManyRequests || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("token over budget: %d", w.Code)
		}
		for i := range middleware.MCPOAuthAuthorizeAttempts {
			if w := send(a, http.MethodGet, "/oauth/authorize", nil, client, nil); w.Code != http.StatusBadRequest {
				t.Fatalf("authorize request %d: %d", i+1, w.Code)
			}
		}
		if w := send(a, http.MethodGet, "/oauth/authorize", nil, client, nil); w.Code != http.StatusTooManyRequests {
			t.Fatalf("authorize over budget: %d", w.Code)
		}
		// Another client behind the same proxy keeps its own budget.
		if w := send(a, http.MethodPost, "/oauth/token", nil, "203.0.113.98", nil); w.Code != http.StatusBadRequest {
			t.Fatalf("other client: %d", w.Code)
		}
	})
}
