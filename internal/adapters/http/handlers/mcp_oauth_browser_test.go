package handlers_test

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"testing"

	"github.com/labstack/echo/v4"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/http/handlers"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/http/middleware"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

type httpDecisionStore struct {
	calls int
	err   error
}

func (s *httpDecisionStore) ConsumeDecision(_ context.Context, _ domain.MCPOAuthDecision) error {
	s.calls++
	return s.err
}

func TestMCPOAuthBrowserHTTP(t *testing.T) {
	const origin = "https://phoenix.example"
	const start = origin + "/oauth/authorize?"
	const review = origin + "/api/auth/mcp-consent/review"
	h := newHarness(t)
	login := h.registerAndLogin(t)
	uid, err := h.svc.VerifyToken(t.Context(), login)
	if err != nil {
		t.Fatal(err)
	}
	client := services.MCPOAuthClient{ID: "reader", Name: "Read-only client", RedirectURI: "http://127.0.0.1:8765/callback"}
	policy, err := services.NewMCPOAuthPolicy(origin, []services.MCPOAuthClient{client})
	if err != nil {
		t.Fatal(err)
	}
	installation := rand.Text() + rand.Text()
	store := new(httpDecisionStore)
	hub := func() *handlers.MCPOAuthBrowserHandlers {
		t.Helper()
		browser, err := services.NewMCPOAuthBrowser(policy, installation, store)
		if err != nil {
			t.Fatal(err)
		}
		return handlers.NewMCPOAuthBrowserHandlers(browser, []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24")})
	}
	// Only this test router mounts the handlers, on independent replicas.
	h.router.GET("/oauth/authorize", hub().Begin)
	sum := sha256.Sum256([]byte(rand.Text()))
	q := url.Values{"client_id": {client.ID}, "redirect_uri": {client.RedirectURI}, "response_type": {"code"}, "resource": {origin + "/api/mcp"},
		"scope": {"mcp:read"}, "code_challenge_method": {"S256"}, "code_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])}, "state": {rand.Text()}}
	serve := func(r *http.Request, want int) *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		h.router.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s returned %d, want %d", r.Method, r.URL.Path, w.Code, want)
		}
		if want >= 400 && (w.Header().Get("Location") != "" || len(w.Header().Values("Set-Cookie")) != 0) {
			t.Fatal("failure redirected or changed the browser handoff")
		}
		return w
	}
	begin := func() *http.Request { return httptest.NewRequest(http.MethodGet, start+q.Encode(), nil) }
	for _, suffix := range []string{"&state=second", "&%73cope=mcp", "&unapproved=1", "&invalid=%zz", "&client_name=other", "&state="} {
		serve(httptest.NewRequest(http.MethodGet, start+q.Encode()+suffix, nil), 400)
	}
	for name, value := range map[string]string{"redirect_uri": client.RedirectURI + "/", "client_id": "unknown", "scope": "mcp", "response_type": "token", "code_challenge_method": "plain", "resource": origin, "state": ""} {
		bad := begin()
		values := bad.URL.Query()
		values.Set(name, value)
		bad.URL.RawQuery = values.Encode()
		serve(bad, 400)
	}
	wrong := begin()
	wrong.Host = "other.example"
	serve(wrong, 403)
	proxy := begin()
	proxy.TLS = nil
	proxy.RemoteAddr = "198.51.100.1:1234"
	proxy.Header.Set("X-Forwarded-Proto", "https")
	serve(proxy, 403)
	proxy.RemoteAddr = "192.0.2.1:1234"
	w := serve(proxy, 303)
	if w.Header().Get("Location") != "/oauth/consent" || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Referrer-Policy") != "no-referrer" {
		t.Fatal("unsafe handoff redirect")
	}
	response := w.Result()
	defer func() { _ = response.Body.Close() }()
	jar := response.Cookies()
	if len(jar) != 1 {
		t.Fatal("expected one handoff cookie")
	}
	entry := jar[0]
	if !strings.HasPrefix(entry.Name, "__Host-") || !entry.HttpOnly || !entry.Secure || entry.Domain != "" || entry.Path != "/" || entry.SameSite != http.SameSiteLaxMode || entry.MaxAge != 600 {
		t.Fatal("invalid cookie policy")
	}
	// Simulate the browser supplying its own origin and host-only cookies. The
	// existing login harness supplies the same bearer transport used by the SPA.
	from := origin
	browserHeaders := func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			c.Request().Header.Set("Origin", from)
			for _, item := range jar {
				c.Request().AddCookie(item)
			}
			return next(c)
		}
	}
	h.router.POST("/api/auth/mcp-consent/review", hub().Review, browserHeaders, middleware.AuthMiddleware(h.svc))
	check := func(path string, want int) *httptest.ResponseRecorder {
		t.Helper()
		got := h.do(t, http.MethodPost, path, nil, login)
		if got.Code != want {
			t.Fatalf("review status %d, want %d", got.Code, want)
		}
		return got
	}
	serve(httptest.NewRequest(http.MethodPost, review, nil), 401)
	from = "https://other.example"
	check(review, 403)
	from = origin
	jar = nil
	check(review, 400)
	jar = []*http.Cookie{entry, entry}
	check(review, 400)
	jar = jar[:1]
	check(review+"?scope=mcp", 400)
	if got := h.do(t, http.MethodPost, review, map[string]string{"scope": "mcp"}, login); got.Code != http.StatusBadRequest {
		t.Fatal("review accepted a request body")
	}
	result := check(review, 200)
	var view map[string]any
	if err := json.Unmarshal(result.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	id, _ := view["review_id"].(string)
	left, _ := view["expires_in"].(float64)
	if len(view) != 9 || left < 1 || left > 600 || left != float64(int64(left)) || view["client_id"] != client.ID || view["client_name"] != client.Name ||
		view["redirect_uri"] != client.RedirectURI || view["scope"] != "mcp:read" ||
		view["resource"] != origin+"/api/mcp" || view["user_id"] != float64(uid) ||
		len(id) != 43 || result.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("unexpected review projection")
	}
	if options, ok := view["options"].([]any); !ok || len(options) != 0 {
		t.Fatalf("a member was offered %v", view["options"])
	}
	for _, hidden := range []string{entry.Value, login, q.Get("state"), q.Get("code_challenge")} {
		if strings.Contains(result.Body.String(), hidden) {
			t.Fatal("private authorization data escaped")
		}
	}
	const decide = origin + "/api/auth/mcp-consent/decision"
	h.router.POST("/api/auth/mcp-consent/decision", hub().Decide, browserHeaders, middleware.AuthMiddleware(h.svc))
	post := func(path string, body any, want int) *httptest.ResponseRecorder {
		t.Helper()
		w := h.do(t, http.MethodPost, path, body, login)
		if w.Code != want || w.Header().Get("Location") != "" || (want != 200 && (w.Body.Len() != 0 || w.Header().Get("Set-Cookie") != "")) {
			t.Fatalf("unsafe decision response or wrong status %d, want %d", w.Code, want)
		}
		return w
	}
	body := map[string]string{"review_id": id, "decision": "deny"}
	from = "https://other.example"
	post(decide, body, 403)
	from = origin
	post(decide+"?decision=allow", body, 400)
	post(decide, map[string]string{"review_id": id, "decision": "allow", "user_id": "1"}, 400)
	post(decide, map[string]string{"review_id": id, "Decision": "allow"}, 400)
	post(decide, map[string]string{"review_id": id}, 400)
	post(decide, map[string]string{"review_id": id, "decision": "deny", "scope": "mcp:read"}, 400)
	// This account was not offered anything beyond reading.
	post(decide, map[string]string{"review_id": id, "decision": "allow", "scope": "mcp:read mcp"}, 400)
	post(decide, json.RawMessage(`{"review_id":"`+id+`","decision":"allow","scope":"mcp:read","scope":"mcp:read mcp"}`), 400)
	post(decide, map[string]string{"review_id": id, "decision": "yes"}, 400)
	post(decide, map[string]string{"review_id": strings.Repeat("a", 600), "decision": "deny"}, 400)
	post(decide, json.RawMessage(`{"review_id":"`+id+`","decision":"deny","decis\u0069on":"allow"}`), 400)
	if store.calls != 0 {
		t.Fatal("invalid decision reached storage")
	}
	store.err = context.DeadlineExceeded
	post(decide, body, 503)
	store.err = ports.ErrNotFound
	post(decide, body, 400)
	store.err = nil
	responseBody := post(decide, body, 200)
	if store.calls != 3 || responseBody.Header().Get("Cache-Control") != "no-store" || !strings.Contains(responseBody.Header().Get("Set-Cookie"), "Max-Age=0") || !strings.Contains(responseBody.Body.String(), "access_denied") {
		t.Fatal("missing committed denial or cookie cleanup")
	}
	user, err := h.users.GetByID(t.Context(), uid)
	if err != nil {
		t.Fatal(err)
	}
	user.Active = false
	if err := h.users.Update(t.Context(), user); err != nil {
		t.Fatal(err)
	}
	check(review, 401)
	if got := h.do(t, http.MethodPost, decide, body, login); got.Code != 401 || store.calls != 3 {
		t.Fatal("inactive user reached decision storage")
	}
}
