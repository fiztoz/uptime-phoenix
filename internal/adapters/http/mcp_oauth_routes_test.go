package http_test

import (
	"embed"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/auth"
	httppkg "github.com/fiztoz/uptime-phoenix/internal/adapters/http"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/http/handlers"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository/memory"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

// routerWithOptions builds the production router and signs in one user.
func routerWithOptions(t *testing.T, opts httppkg.RouterOptions) (http.Handler, string) {
	t.Helper()
	users := memory.NewUserRepo()
	jwt := auth.NewJWTAuthenticator(strings.Repeat("oauth-routes-test-key-", 2), 1, users)
	user := &domain.User{Username: "oauth-routes", Active: true, Timezone: "UTC"}
	if err := users.Create(t.Context(), user); err != nil {
		t.Fatal(err)
	}
	session, err := jwt.IssueSession(t.Context(), user.ID)
	if err != nil {
		t.Fatal(err)
	}
	authSvc := services.NewAuthService(users, nil, jwt, nil)
	return httppkg.NewRouter(
		handlers.NewHealthHandlers(func() bool { return true }), handlers.NewAuthHandlers(authSvc), nil, nil, nil,
		nil, nil, nil, nil, nil,
		nil, nil, nil, nil, nil,
		nil, nil, nil, nil, nil,
		nil, nil, nil, nil, nil,
		authSvc, nil, nil, nil, embed.FS{}, opts, nil, ""), session
}

// With MCP_OAUTH_ENABLED off nothing OAuth is mounted. Its protocol paths
// answer a bare 404 from their own route, never the SPA fallback's HTML, so
// a client probing for OAuth learns there is none, and the session APIs the
// consent page and the Connected apps section probe stay 404 so both hide.
func TestMCPOAuthRoutesOff(t *testing.T) {
	type router struct {
		h       http.Handler
		session string
	}
	routers := map[string]router{}
	h, session := routerWithOptions(t, httppkg.RouterOptions{})
	routers["default"] = router{h, session}
	// Routes without the bearer check would issue tokens /api/mcp refuses.
	h, session = routerWithOptions(t, httppkg.RouterOptions{MCPOAuthRoutes: &httppkg.MCPOAuthRoutes{}})
	routers["routes-without-access"] = router{h, session}
	for name, rt := range routers {
		h := rt.h
		for _, probe := range []struct{ method, path string }{
			{http.MethodGet, handlers.MCPOAuthResourceMetadataPath + "/api/mcp"},
			{http.MethodGet, handlers.MCPOAuthResourceMetadataPath},
			{http.MethodGet, handlers.MCPOAuthServerMetadataPath},
			{http.MethodGet, handlers.MCPOAuthAuthorizePath + "?client_id=x"},
			{http.MethodPost, handlers.MCPOAuthTokenPath},
		} {
			w := httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequest(probe.method, probe.path, nil))
			if w.Code != http.StatusNotFound || w.Body.Len() != 0 {
				t.Errorf("%s: %s %s = %d %q, want a bare 404", name, probe.method, probe.path, w.Code, w.Body.String())
			}
		}
		for _, probe := range []struct{ method, path string }{
			{http.MethodGet, "/api/auth/connected-applications"},
			{http.MethodPost, "/api/auth/mcp-consent/review"},
		} {
			// The pages probe with the signed-in session, as here.
			r := httptest.NewRequest(probe.method, probe.path, nil)
			r.Header.Set("Authorization", "Bearer "+rt.session)
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != http.StatusNotFound && w.Code != http.StatusMethodNotAllowed {
				t.Errorf("%s: %s %s = %d, want 404 or 405 so the UI stays hidden", name, probe.method, probe.path, w.Code)
			}
		}
	}
}
