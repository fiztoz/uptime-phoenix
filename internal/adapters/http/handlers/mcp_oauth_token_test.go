package handlers_test

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"testing"

	"github.com/labstack/echo/v4"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/http/handlers"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

// tokenStore runs the service's binding check against one stored binding, or
// fails with err before it. It counts calls so a rejected request can be shown
// never to have reached storage.
type tokenStore struct {
	binding domain.MCPOAuthBinding
	err     error
	calls   int
}

func (s *tokenStore) CreatePending(context.Context, int64, string, domain.MCPOAuthBinding) error {
	return nil
}

func (s *tokenStore) Redeem(_ context.Context, _ string, _ domain.MCPOAuthTokenDigests, verify func(domain.MCPOAuthBinding) error) error {
	s.calls++
	if s.err != nil {
		return s.err
	}
	return verify(s.binding)
}

func (s *tokenStore) Rotate(_ context.Context, _ string, _ domain.MCPOAuthTokenDigests, verify func(domain.MCPOAuthBinding) error) error {
	s.calls++
	if s.err != nil {
		return s.err
	}
	return verify(s.binding)
}

func TestMCPOAuthTokenHTTP(t *testing.T) {
	const origin = "https://phoenix.example"
	const resource = origin + "/api/mcp"
	client := services.MCPOAuthClient{ID: "desktop", Name: "Desktop", RedirectURI: "http://127.0.0.1:8001/callback"}
	policy, err := services.NewMCPOAuthPolicy(origin, []services.MCPOAuthClient{client})
	if err != nil {
		t.Fatal(err)
	}
	verifier := strings.Repeat("v", 43)
	sum := sha256.Sum256([]byte(verifier))
	binding := domain.MCPOAuthBinding{ClientID: client.ID, RedirectURI: client.RedirectURI, Resource: resource,
		Scope: "mcp:read", CodeChallenge: base64.RawURLEncoding.EncodeToString(sum[:])}
	code := "mcpc_" + base64.RawURLEncoding.EncodeToString(make([]byte, 32))
	refresh := "mcpr_" + base64.RawURLEncoding.EncodeToString(make([]byte, 32))

	exchange := url.Values{"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {client.RedirectURI},
		"client_id": {client.ID}, "code_verifier": {verifier}, "resource": {resource}}
	rotate := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}, "client_id": {client.ID}, "resource": {resource}}
	with := func(base url.Values, edits ...string) string {
		v := url.Values{}
		for k, vs := range base {
			v[k] = append([]string(nil), vs...)
		}
		for i := 0; i+1 < len(edits); i += 2 {
			if edits[i+1] == "\x00" {
				v.Del(edits[i])
			} else {
				v.Set(edits[i], edits[i+1])
			}
		}
		return v.Encode()
	}

	type request struct {
		target, body string
		header       http.Header
		peer         string
		// directTLS keeps the connection's own TLS state. Otherwise HTTPS can
		// only come from X-Forwarded-Proto through a trusted proxy.
		directTLS bool
	}
	send := func(t *testing.T, store *tokenStore, req request) *httptest.ResponseRecorder {
		t.Helper()
		h := handlers.NewMCPOAuthTokenHandlers(services.NewMCPOAuthCodes(policy, store),
			[]netip.Prefix{netip.MustParsePrefix("192.0.2.0/24")})
		e := echo.New()
		e.POST("/oauth/token", h.Token)
		target := req.target
		if target == "" {
			target = origin + "/oauth/token"
		}
		r := httptest.NewRequest(http.MethodPost, target, strings.NewReader(req.body))
		r.RemoteAddr = "192.0.2.10:5000"
		if req.peer != "" {
			r.RemoteAddr = req.peer
		}
		if req.directTLS {
			if r.TLS == nil {
				t.Fatal("direct TLS case needs an https target")
			}
		} else {
			// httptest attaches TLS state to any https:// target; drop it.
			r.TLS = nil
			r.Header.Set("X-Forwarded-Proto", "https")
		}
		r.Header.Set(echo.HeaderContentType, echo.MIMEApplicationForm)
		for k, vs := range req.header {
			r.Header.Del(k)
			for _, v := range vs {
				r.Header.Add(k, v)
			}
		}
		w := httptest.NewRecorder()
		e.ServeHTTP(w, r)
		if got := w.Header().Get("Cache-Control"); got != "no-store" {
			t.Fatalf("Cache-Control %q, want no-store", got)
		}
		return w
	}
	errorOf := func(t *testing.T, w *httptest.ResponseRecorder) string {
		t.Helper()
		var body map[string]string
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || len(body) != 1 {
			t.Fatalf("error body %q is not exactly {\"error\":...}", w.Body.String())
		}
		return body["error"]
	}

	t.Run("IssuesPairs", func(t *testing.T) {
		for name, body := range map[string]string{
			"code":                 exchange.Encode(),
			"refresh":              rotate.Encode(),
			"refresh-same-scope":   with(rotate, "scope", "mcp:read"),
			"refresh-empty-scope":  with(rotate, "scope", ""),
			"code-ignores-unknown": with(exchange, "audience", "anything"),
		} {
			store := &tokenStore{binding: binding}
			w := send(t, store, request{body: body, directTLS: name == "refresh",
				header: http.Header{echo.HeaderContentType: {"application/x-www-form-urlencoded; charset=UTF-8"}}})
			if w.Code != http.StatusOK || store.calls != 1 || w.Header().Get("Pragma") != "no-cache" {
				t.Fatalf("%s: status %d after %d store calls", name, w.Code, store.calls)
			}
			var view map[string]string
			if err := json.Unmarshal(w.Body.Bytes(), &view); err != nil || len(view) != 4 || view["scope"] != "mcp:read" ||
				view["token_type"] != "Bearer" || !strings.HasPrefix(view["access_token"], "mcpa_") ||
				!strings.HasPrefix(view["refresh_token"], "mcpr_") {
				t.Fatalf("%s: unexpected token response shape", name)
			}
		}
	})

	t.Run("RejectsBeforeStorage", func(t *testing.T) {
		big := with(exchange, "padding", strings.Repeat("p", 4096))
		many := exchange.Encode()
		for i := range 11 {
			many += "&x" + string(rune('a'+i)) + "=1"
		}
		cases := map[string]request{
			"query":             {target: origin + "/oauth/token?grant_type=authorization_code", body: exchange.Encode()},
			"json":              {body: `{"grant_type":"authorization_code"}`, header: http.Header{echo.HeaderContentType: {echo.MIMEApplicationJSON}}},
			"multipart":         {body: exchange.Encode(), header: http.Header{echo.HeaderContentType: {"multipart/form-data; boundary=x"}}},
			"no-content-type":   {body: exchange.Encode(), header: http.Header{echo.HeaderContentType: nil}},
			"two-content-types": {body: exchange.Encode(), header: http.Header{echo.HeaderContentType: {echo.MIMEApplicationForm, echo.MIMEApplicationForm}}},
			"latin1":            {body: exchange.Encode(), header: http.Header{echo.HeaderContentType: {echo.MIMEApplicationForm + "; charset=latin1"}}},
			"extra-media-param": {body: exchange.Encode(), header: http.Header{echo.HeaderContentType: {echo.MIMEApplicationForm + "; x=1"}}},
			"gzip":              {body: exchange.Encode(), header: http.Header{"Content-Encoding": {"gzip"}}},
			"oversized":         {body: big},
			"too-many-params":   {body: many},
			"semicolon":         {body: strings.Replace(exchange.Encode(), "&", ";", 1)},
			"duplicate":         {body: exchange.Encode() + "&grant_type=authorization_code"},
			"encoded-duplicate": {body: exchange.Encode() + "&%63ode=" + url.QueryEscape(code)},
			"bad-escape":        {body: exchange.Encode() + "&x=%zz"},
			"client-secret":     {body: with(exchange, "client_secret", "s")},
			"client-assertion":  {body: with(exchange, "client_assertion", "a")},
			"authorization":     {body: exchange.Encode(), header: http.Header{echo.HeaderAuthorization: {"Basic ZGVza3RvcDo="}}},
			"no-grant-type":     {body: with(exchange, "grant_type", "\x00")},
			"empty-grant-type":  {body: with(exchange, "grant_type", "")},
		}
		for _, name := range []string{"code", "redirect_uri", "client_id", "code_verifier", "resource"} {
			cases["code-missing-"+name] = request{body: with(exchange, name, "\x00")}
			cases["code-empty-"+name] = request{body: with(exchange, name, "")}
		}
		for _, name := range []string{"refresh_token", "client_id", "resource"} {
			cases["refresh-missing-"+name] = request{body: with(rotate, name, "\x00")}
		}
		for name, req := range cases {
			store := &tokenStore{binding: binding}
			w := send(t, store, req)
			if w.Code != http.StatusBadRequest || errorOf(t, w) != "invalid_request" || store.calls != 0 {
				t.Fatalf("%s: status %d body %q after %d store calls", name, w.Code, w.Body.String(), store.calls)
			}
		}
		for _, grant := range []string{"password", "client_credentials", "urn:ietf:params:oauth:grant-type:device_code", "implicit"} {
			store := &tokenStore{binding: binding}
			w := send(t, store, request{body: with(exchange, "grant_type", grant)})
			if w.Code != http.StatusBadRequest || errorOf(t, w) != "unsupported_grant_type" || store.calls != 0 {
				t.Fatalf("%s: status %d", grant, w.Code)
			}
		}
	})

	t.Run("RequiresConfiguredHTTPS", func(t *testing.T) {
		for name, req := range map[string]request{
			"other-host":      {target: "https://elsewhere.example/oauth/token", body: exchange.Encode()},
			"other-host-tls":  {target: "https://elsewhere.example/oauth/token", body: exchange.Encode(), directTLS: true},
			"plain-http-peer": {target: "http://phoenix.example/oauth/token", body: exchange.Encode(), header: http.Header{"X-Forwarded-Proto": nil}},
			"untrusted-proxy": {peer: "198.51.100.7:5000", body: exchange.Encode()},
			"plain-http":      {body: exchange.Encode(), header: http.Header{"X-Forwarded-Proto": {"http"}}},
		} {
			store := &tokenStore{binding: binding}
			w := send(t, store, req)
			if w.Code != http.StatusForbidden || w.Body.Len() != 0 || store.calls != 0 {
				t.Fatalf("%s: status %d", name, w.Code)
			}
		}
	})

	t.Run("MapsOutcomes", func(t *testing.T) {
		cases := []struct {
			name   string
			body   string
			err    error
			status int
			code   string
		}{
			{"wrong-verifier", with(exchange, "code_verifier", strings.Repeat("w", 43)), nil, 400, "invalid_grant"},
			{"wrong-redirect", with(exchange, "redirect_uri", "http://127.0.0.1:8002/callback"), nil, 400, "invalid_grant"},
			{"wrong-resource", with(exchange, "resource", origin+"/api/other"), nil, 400, "invalid_grant"},
			{"wrong-client", with(rotate, "client_id", "other"), nil, 400, "invalid_grant"},
			{"wider-scope", with(rotate, "scope", "mcp:read mcp:write"), nil, 400, "invalid_grant"},
			{"not-a-code", with(exchange, "code", "mcpr_"+strings.Repeat("A", 43)), nil, 400, "invalid_grant"},
			{"spent-or-unknown", exchange.Encode(), services.ErrMCPOAuthGrant, 400, "invalid_grant"},
			{"storage", exchange.Encode(), errors.New("database unavailable"), 503, "temporarily_unavailable"},
		}
		for _, tc := range cases {
			store := &tokenStore{binding: binding, err: tc.err}
			w := send(t, store, request{body: tc.body})
			if w.Code != tc.status || errorOf(t, w) != tc.code || w.Header().Get("Retry-After") != "" {
				t.Fatalf("%s: status %d body %q", tc.name, w.Code, w.Body.String())
			}
		}

		store := &tokenStore{binding: binding, err: &domain.MCPOAuthRefreshLimit{RetryAfterSeconds: 120}}
		w := send(t, store, request{body: rotate.Encode()})
		if w.Code != http.StatusTooManyRequests || errorOf(t, w) != "temporarily_unavailable" || w.Header().Get("Retry-After") != "120" {
			t.Fatalf("refresh limit: status %d, Retry-After %q", w.Code, w.Header().Get("Retry-After"))
		}
	})
}
