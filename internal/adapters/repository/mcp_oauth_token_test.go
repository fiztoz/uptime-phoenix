package repository_test

import (
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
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

// verifyTokenTransport runs the whole flow a client sees, over HTTP only:
// authorize, consent, code exchange and refresh, on two replicas that share
// nothing but installation settings and the database. NewRouter mounts none
// of these routes yet.
func verifyTokenTransport(t *testing.T, f totpReplayFixture) {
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
	member := &domain.User{Username: rand.Text(), Active: true, Timezone: "UTC"}
	must(users.Create(ctx, member))
	session, err := auth.NewJWTAuthenticator(installation, 1, users).IssueSession(ctx, member.ID)
	must(err)

	replica := func() *echo.Echo {
		t.Helper()
		db := f.open(t)
		repo := f.users(db)
		svc := services.NewAuthService(repo, nil, auth.NewJWTAuthenticator(installation, 1, repo), nil)
		store := repository.NewMCPOAuthStore(db)
		browser, err := services.NewMCPOAuthBrowser(policy, installation, store)
		must(err)
		consent := handlers.NewMCPOAuthBrowserHandlers(browser, nil)
		token := handlers.NewMCPOAuthTokenHandlers(services.NewMCPOAuthCodes(policy, store), nil)
		e := echo.New()
		e.IPExtractor = echo.ExtractIPDirect()
		e.GET("/oauth/authorize", consent.Begin)
		e.POST("/oauth/token", token.Token, middleware.MCPOAuthTokenAdmission(""))
		g := e.Group("/api/auth/mcp-consent", middleware.AuthMiddleware(svc))
		g.POST("/review", consent.Review)
		g.POST("/decision", consent.Decide)
		return e
	}
	a, b := replica(), replica()
	access := services.NewMCPOAuthAccess(policy, repository.NewMCPOAuthStore(f.open(t)))
	const origin = "https://phoenix.example"

	// authorize completes one consent on a and returns the callback's code.
	authorize := func() string {
		t.Helper()
		q := url.Values{"response_type": {"code"}, "client_id": {binding.ClientID}, "redirect_uri": {binding.RedirectURI},
			"resource": {binding.Resource}, "scope": {binding.Scope}, "code_challenge": {binding.CodeChallenge},
			"code_challenge_method": {"S256"}, "state": {"s"}}
		w := httptest.NewRecorder()
		a.ServeHTTP(w, httptest.NewRequest(http.MethodGet, origin+"/oauth/authorize?"+q.Encode(), nil))
		rsp := w.Result()
		jar := rsp.Cookies()
		must(rsp.Body.Close())
		if w.Code != http.StatusSeeOther || len(jar) != 1 {
			t.Fatal("missing browser handoff")
		}
		post := func(path, body string) map[string]json.RawMessage {
			t.Helper()
			r := httptest.NewRequest(http.MethodPost, origin+"/api/auth/mcp-consent/"+path, strings.NewReader(body))
			r.AddCookie(jar[0])
			r.Header.Set("Origin", origin)
			r.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
			r.Header.Set(echo.HeaderAuthorization, "Bearer "+session)
			out := httptest.NewRecorder()
			a.ServeHTTP(out, r)
			if out.Code != http.StatusOK {
				t.Fatalf("%s: status %d", path, out.Code)
			}
			var data map[string]json.RawMessage
			must(json.Unmarshal(out.Body.Bytes(), &data))
			return data
		}
		body, err := json.Marshal(map[string]any{"decision": "allow", "review_id": post("review", "")["review_id"]})
		must(err)
		var callback string
		must(json.Unmarshal(post("decision", string(body))["redirect_uri"], &callback))
		values, err := url.ParseQuery(strings.TrimPrefix(callback, binding.RedirectURI+"?"))
		must(err)
		return values.Get("code")
	}

	type pair struct{ access, refresh string }
	// token posts one form to the token endpoint of server.
	token := func(server *echo.Echo, form url.Values) (int, map[string]string, http.Header) {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, origin+"/oauth/token", strings.NewReader(form.Encode()))
		r.Header.Set(echo.HeaderContentType, echo.MIMEApplicationForm)
		w := httptest.NewRecorder()
		server.ServeHTTP(w, r)
		if w.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("token response may be cached")
		}
		var body map[string]string
		must(json.Unmarshal(w.Body.Bytes(), &body))
		return w.Code, body, w.Header()
	}
	codeForm := func(code string) url.Values {
		return url.Values{"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {exchange.RedirectURI},
			"client_id": {exchange.ClientID}, "code_verifier": {exchange.Verifier}, "resource": {exchange.Resource}}
	}
	refreshForm := func(refresh string) url.Values {
		return url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh},
			"client_id": {exchange.ClientID}, "resource": {exchange.Resource}}
	}
	issued := func(server *echo.Echo, form url.Values) pair {
		t.Helper()
		status, body, _ := token(server, form)
		if status != http.StatusOK || len(body) != 4 || body["token_type"] != "Bearer" || body["scope"] != "mcp:read" {
			t.Fatalf("token request: status %d, %d fields", status, len(body))
		}
		return pair{body["access_token"], body["refresh_token"]}
	}
	rejected := func(server *echo.Echo, form url.Values) {
		t.Helper()
		if status, body, _ := token(server, form); status != http.StatusBadRequest || body["error"] != "invalid_grant" {
			t.Fatalf("replay: status %d, error %q", status, body["error"])
		}
	}
	works := func(p pair, want bool) {
		t.Helper()
		principal, _, err := access.Authenticate(ctx, p.access)
		if want && (err != nil || principal.UserID != member.ID || principal.Scope != "mcp:read") {
			t.Fatal("issued access token does not authenticate as its owner")
		}
		if !want && err == nil {
			t.Fatal("revoked or superseded access token still authenticates")
		}
	}

	// A code works once, on either replica. Rotation supersedes the old pair.
	code := authorize()
	first := issued(b, codeForm(code))
	works(first, true)
	second := issued(a, refreshForm(first.refresh))
	works(first, false)
	works(second, true)
	// Replaying the spent code, even with the right proof, revokes its grant.
	rejected(a, codeForm(code))
	works(second, false)
	rejected(b, refreshForm(second.refresh))

	// Reusing a superseded refresh token revokes the grant's newest pair too.
	third := issued(a, codeForm(authorize()))
	fourth := issued(b, refreshForm(third.refresh))
	rejected(a, refreshForm(third.refresh))
	works(fourth, false)

	// Three rotations in a burst, then a delay. The throttled token is not spent.
	latest := issued(b, codeForm(authorize()))
	for range 3 {
		latest = issued(a, refreshForm(latest.refresh))
	}
	status, body, header := token(b, refreshForm(latest.refresh))
	wait, err := strconv.Atoi(header.Get("Retry-After"))
	if status != http.StatusTooManyRequests || body["error"] != "temporarily_unavailable" || err != nil || wait < 1 || wait > 300 {
		t.Fatalf("burst limit: status %d, Retry-After %q", status, header.Get("Retry-After"))
	}
	works(latest, true)
}
