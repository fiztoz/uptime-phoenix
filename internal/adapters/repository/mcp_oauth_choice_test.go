package repository_test

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/labstack/echo/v4"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/auth"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/http/handlers"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/http/middleware"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

// Exercise the future routing boundary without enabling it in NewRouter. Two
// replicas share only the installation settings and the actual database.
func verifyBrowserChoice(t *testing.T, f totpReplayFixture) {
	ctx := t.Context()
	policy, binding, exchange := oauthContractPolicy(t)
	installation := rand.Text() + rand.Text()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	users := f.users(f.db)
	signer := auth.NewJWTAuthenticator(installation, 1, users)
	login := func(admin bool) (int64, string) {
		t.Helper()
		member := &domain.User{Username: rand.Text(), Active: true, IsAdmin: admin, Timezone: "UTC"}
		must(users.Create(ctx, member))
		value, err := signer.IssueSession(ctx, member.ID)
		must(err)
		return member.ID, value
	}
	member, first := login(false)
	admin, second := login(true)
	_, other := login(false)
	hub := func() *echo.Echo {
		t.Helper()
		db := f.open(t)
		repo := f.users(db)
		svc := services.NewAuthService(repo, nil, auth.NewJWTAuthenticator(installation, 1, repo), nil)
		browser, err := services.NewMCPOAuthBrowser(policy, installation, repository.NewMCPOAuthStore(db))
		must(err)
		browser.SetOwners(services.NewAccessService(repo, nil, nil, nil))
		h := handlers.NewMCPOAuthBrowserHandlers(browser, nil)
		e := echo.New()
		e.GET("/oauth/authorize", h.Begin)
		g := e.Group("/api/auth/mcp-consent", middleware.AuthMiddleware(svc))
		g.POST("/review", h.Review)
		g.POST("/decision", h.Decide)
		return e
	}
	a, b := hub(), hub()
	const origin = "https://phoenix.example"
	const state = "opaque + &code=not-a-code#tail"
	q := url.Values{"response_type": {"code"}, "client_id": {binding.ClientID}, "redirect_uri": {binding.RedirectURI},
		"resource": {binding.Resource}, "scope": {binding.Scope}, "code_challenge": {binding.CodeChallenge}, "code_challenge_method": {"S256"}, "state": {state}}
	const everything = "mcp:read regional:read mcp"
	for _, tc := range []struct {
		decision, scope, session string
		owner                    int64
	}{{"allow", "", first, member}, {"deny", "", first, member}, {"allow", everything, second, admin}} {
		decision, first := tc.decision, tc.session
		w := httptest.NewRecorder()
		a.ServeHTTP(w, httptest.NewRequest(http.MethodGet, origin+"/oauth/authorize?"+q.Encode(), nil))
		rsp := w.Result()
		jar := rsp.Cookies()
		must(rsp.Body.Close())
		if w.Code != 303 || len(jar) != 1 {
			t.Fatal("missing browser handoff")
		}
		// Keep a copy even after deletion to assert replay protection in storage.
		post := func(server *echo.Echo, path, login, body string, want int) map[string]json.RawMessage {
			t.Helper()
			r := httptest.NewRequest(http.MethodPost, origin+"/api/auth/mcp-consent/"+path, strings.NewReader(body))
			r.AddCookie(jar[0])
			r.Header.Set("Origin", origin)
			r.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
			r.Header.Set(echo.HeaderAuthorization, "Bearer "+login)
			out := httptest.NewRecorder()
			server.ServeHTTP(out, r)
			if out.Code != want || out.Header().Get("Location") != "" {
				t.Fatalf("%s: status %d, want %d without redirect", path, out.Code, want)
			}
			if want != 200 {
				if out.Body.Len() != 0 || out.Header().Get("Set-Cookie") != "" {
					t.Fatal("rejected decision released evidence or changed handoff")
				}
				return nil
			}
			var data map[string]json.RawMessage
			must(json.Unmarshal(out.Body.Bytes(), &data))
			return data
		}
		choose := func(login, action string) string {
			t.Helper()
			id := post(b, "review", login, "", 200)["review_id"]
			fields := map[string]any{"decision": action, "review_id": id}
			if tc.scope != "" {
				fields["scope"] = tc.scope
			}
			body, err := json.Marshal(fields)
			must(err)
			return string(body)
		}
		body := choose(first, decision)
		post(a, "decision", other, body, 400)
		alternative := choose(other, "allow")
		result := post(a, "decision", first, body, 200)
		post(b, "decision", first, body, 400)
		post(b, "decision", other, alternative, 400)
		var callback string
		must(json.Unmarshal(result["redirect_uri"], &callback))
		if len(result) != 1 || !strings.HasPrefix(callback, binding.RedirectURI+"?") {
			t.Fatal("unexpected callback")
		}
		values, err := url.ParseQuery(strings.TrimPrefix(callback, binding.RedirectURI+"?"))
		if err != nil || len(values) != 3 || values.Get("state") != state || values.Get("iss") != origin {
			t.Fatal("invalid response parameters")
		}
		if decision == "deny" {
			if values.Has("code") || values.Get("error") != "access_denied" {
				t.Fatal("denial issued a code")
			}
			continue
		}
		store := repository.NewMCPOAuthStore(f.open(t))
		codes := services.NewMCPOAuthCodes(policy, store)
		pair, err := codes.Exchange(ctx, values.Get("code"), exchange)
		must(err)
		want := tc.scope
		if want == "" {
			want = "mcp:read"
		}
		// The app learns what it got, keeps it through every refresh and can
		// name what it first asked for, but never something it was not given.
		for _, asked := range []string{"", "mcp:read", want} {
			principal, _, err := services.NewMCPOAuthAccess(policy, store).Authenticate(ctx, pair.Access)
			must(err)
			if principal.UserID != tc.owner || principal.Scope != want || pair.Scope != want {
				t.Fatalf("wrong account or scope: %+v, app was told %q, want %q", principal, pair.Scope, want)
			}
			refresh := services.MCPOAuthRefreshRequest{ClientID: binding.ClientID, Resource: binding.Resource, Scope: want + " ext:*"}
			if _, err := codes.Refresh(ctx, pair.Refresh, refresh); !errors.Is(err, services.ErrMCPOAuthGrant) {
				t.Fatal("a refresh enlarged the scope:", err)
			}
			refresh.Scope = asked
			pair, err = codes.Refresh(ctx, pair.Refresh, refresh)
			must(err)
		}
	}
}
