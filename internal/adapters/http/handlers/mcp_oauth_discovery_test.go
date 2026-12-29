package handlers_test

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/labstack/echo/v4"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/http/handlers"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

func TestMCPOAuthDiscoveryHTTP(t *testing.T) {
	const origin = "https://phoenix.example"
	client := services.MCPOAuthClient{ID: "desktop", Name: "Desktop", RedirectURI: "http://127.0.0.1:8001/callback"}
	policy, err := services.NewMCPOAuthPolicy(origin, []services.MCPOAuthClient{client})
	if err != nil {
		t.Fatal(err)
	}
	browser, err := services.NewMCPOAuthBrowser(policy, rand.Text()+rand.Text(), new(httpDecisionStore))
	if err != nil {
		t.Fatal(err)
	}
	store := &tokenStore{err: services.ErrMCPOAuthGrant}
	discovery := handlers.NewMCPOAuthDiscoveryHandlers(policy)
	e := echo.New()
	// Mount exactly as a release that enables OAuth must.
	e.GET(handlers.MCPOAuthResourceMetadataPath, discovery.ProtectedResource)
	e.GET(handlers.MCPOAuthResourceMetadataPath+"/api/mcp", discovery.ProtectedResource)
	e.GET(handlers.MCPOAuthServerMetadataPath, discovery.AuthorizationServer)
	e.GET(handlers.MCPOAuthAuthorizePath, handlers.NewMCPOAuthBrowserHandlers(browser, nil).Begin)
	e.POST(handlers.MCPOAuthTokenPath, handlers.NewMCPOAuthTokenHandlers(services.NewMCPOAuthCodes(policy, store), nil).Token)

	get := func(t *testing.T, path string) map[string]any {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, origin+path, nil)
		// Request headers must not steer any advertised value.
		r.Host = "attacker.example"
		r.Header.Set("X-Forwarded-Host", "attacker.example")
		r.Header.Set("X-Forwarded-Proto", "http")
		w := httptest.NewRecorder()
		e.ServeHTTP(w, r)
		if w.Code != http.StatusOK || w.Header().Get("Cache-Control") != "public, max-age=300" ||
			!strings.HasPrefix(w.Header().Get(echo.HeaderContentType), echo.MIMEApplicationJSON) {
			t.Fatalf("%s: status %d, Cache-Control %q", path, w.Code, w.Header().Get("Cache-Control"))
		}
		var doc map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &doc); err != nil {
			t.Fatal(err)
		}
		return doc
	}
	same := func(t *testing.T, got map[string]any, want string) {
		t.Helper()
		var expected map[string]any
		if err := json.Unmarshal([]byte(want), &expected); err != nil {
			t.Fatal(err)
		}
		a, _ := json.Marshal(got)
		b, _ := json.Marshal(expected)
		if string(a) != string(b) {
			t.Fatalf("metadata\n got %s\nwant %s", a, b)
		}
	}

	resource := `{
		"resource": "https://phoenix.example/api/mcp",
		"authorization_servers": ["https://phoenix.example"],
		"scopes_supported": ["mcp:read"],
		"bearer_methods_supported": ["header"]
	}`
	same(t, get(t, "/.well-known/oauth-protected-resource"), resource)
	same(t, get(t, "/.well-known/oauth-protected-resource/api/mcp"), resource)
	server := get(t, "/.well-known/oauth-authorization-server")
	same(t, server, `{
		"issuer": "https://phoenix.example",
		"authorization_endpoint": "https://phoenix.example/oauth/authorize",
		"token_endpoint": "https://phoenix.example/oauth/token",
		"response_types_supported": ["code"],
		"response_modes_supported": ["query"],
		"grant_types_supported": ["authorization_code", "refresh_token"],
		"token_endpoint_auth_methods_supported": ["none"],
		"code_challenge_methods_supported": ["S256"],
		"scopes_supported": ["mcp:read"],
		"authorization_response_iss_parameter_supported": true
	}`)

	// Apps identify themselves only where Phoenix accepts the ones it knows.
	e.GET("/known", handlers.NewMCPOAuthDiscoveryHandlers(policy.WithKnownApps()).AuthorizationServer)
	if known := get(t, "/known"); known["client_id_metadata_document_supported"] != true {
		t.Fatalf("known apps are not advertised: %v", known)
	}

	// What is advertised is what the mounted endpoints actually do.
	authorize := func(method, scope string) int {
		t.Helper()
		verifier := strings.Repeat("v", 43)
		sum := sha256.Sum256([]byte(verifier))
		challenge := base64.RawURLEncoding.EncodeToString(sum[:])
		if method == "plain" {
			challenge = verifier
		}
		q := url.Values{"response_type": {"code"}, "client_id": {client.ID}, "redirect_uri": {client.RedirectURI},
			"resource": {server["issuer"].(string) + "/api/mcp"}, "scope": {scope}, "code_challenge": {challenge},
			"code_challenge_method": {method}, "state": {"s"}}
		u, err := url.Parse(server["authorization_endpoint"].(string))
		if err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		e.ServeHTTP(w, httptest.NewRequest(http.MethodGet, u.String()+"?"+q.Encode(), nil))
		return w.Code
	}
	if code := authorize("S256", "mcp:read"); code != http.StatusSeeOther {
		t.Fatalf("advertised S256 and mcp:read: status %d", code)
	}
	if code := authorize("plain", "mcp:read"); code == http.StatusSeeOther {
		t.Fatal("unadvertised plain PKCE was accepted")
	}
	if code := authorize("S256", "mcp"); code == http.StatusSeeOther {
		t.Fatal("unadvertised scope was accepted")
	}

	token := func(form url.Values, auth string) (int, string) {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, server["token_endpoint"].(string), strings.NewReader(form.Encode()))
		r.Header.Set(echo.HeaderContentType, echo.MIMEApplicationForm)
		if auth != "" {
			r.Header.Set(echo.HeaderAuthorization, auth)
		}
		w := httptest.NewRecorder()
		e.ServeHTTP(w, r)
		var body map[string]string
		_ = json.Unmarshal(w.Body.Bytes(), &body)
		return w.Code, body["error"]
	}
	refresh := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {"mcpr_" + strings.Repeat("A", 43)},
		"client_id": {client.ID}, "resource": {origin + "/api/mcp"}}
	// Advertised grants reach the grant check; "none" means no client authentication.
	if status, code := token(refresh, ""); status != http.StatusBadRequest || code != "invalid_grant" || store.calls != 1 {
		t.Fatalf("advertised refresh grant: status %d, error %q", status, code)
	}
	if status, code := token(refresh, "Basic ZGVza3RvcDo="); status != http.StatusBadRequest || code != "invalid_request" {
		t.Fatalf("client_secret_basic was not refused: status %d, error %q", status, code)
	}
	for _, grant := range []string{"client_credentials", "password", "urn:ietf:params:oauth:grant-type:device_code"} {
		form := url.Values{"grant_type": {grant}, "client_id": {client.ID}}
		if status, code := token(form, ""); status != http.StatusBadRequest || code != "unsupported_grant_type" {
			t.Fatalf("unadvertised %s: status %d, error %q", grant, status, code)
		}
	}
}
