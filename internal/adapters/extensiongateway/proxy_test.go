package extensiongateway

import (
	"bufio"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const vectorSecret = "0123456789abcdef0123456789abcdef"

func verifyVector(t *testing.T, token string) map[string]any {
	t.Helper()
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		t.Fatal("expected a signed identity")
	}
	mac := hmac.New(sha256.New, []byte(vectorSecret))
	_, _ = io.WriteString(mac, parts[0]+"."+parts[1])
	signature, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || !hmac.Equal(mac.Sum(nil), signature) {
		t.Fatal("identity signature differs from independent verifier")
	}
	header, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil || string(header) != `{"alg":"HS256","typ":"JWT"}` {
		t.Fatal("unexpected identity signing header")
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatal(err)
	}
	var claims map[string]any
	if err := json.Unmarshal(payload, &claims); err != nil {
		t.Fatal(err)
	}
	return claims
}

func TestExtensionIdentityVector(t *testing.T) {
	const issued = 1793534400
	proxy := &Proxy{id: "ecs-phoenix-ext", secret: []byte(vectorSecret)}
	token, err := proxy.sign(Identity{UserID: 42, KeyID: 7}, time.Unix(issued, 0))
	if err != nil {
		t.Fatal(err)
	}
	claims := verifyVector(t, token)
	for k, want := range map[string]any{"iss": "uptime-phoenix", "sub": "42", "aud": "ecs-phoenix-ext", "kind": "api_key", "scope": "read", "iat": float64(issued), "exp": float64(issued + 60)} {
		if claims[k] != want {
			t.Errorf("claim %s=%v, want %v", k, claims[k], want)
		}
	}
}

func fixtureProxy(t *testing.T, upstream http.Handler, limit int64) *Proxy {
	t.Helper()
	server := httptest.NewServer(upstream)
	t.Cleanup(server.Close)
	transport := &http.Transport{DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr != "storage-ext.test.svc:8080" {
			t.Errorf("unexpected target %q", addr)
		}
		return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
	}}
	t.Cleanup(transport.CloseIdleConnections)
	p, err := New("storage", "/storage", Config{Service: "storage-ext", Namespace: "test", Port: 8080, MCPPath: "/mcp", MaxRequestBytes: limit}, vectorSecret, transport)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestGatewayReadOnlyMCPAndHeaderBoundaries(t *testing.T) {
	p := fixtureProxy(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RequestURI() != "/storage/mcp?limit=2" || r.Host != "storage-ext.test.svc:8080" {
			t.Errorf("upstream target %s %s", r.Host, r.URL.RequestURI())
		}
		for _, k := range []string{"Authorization", "Cookie", "X-API-Key", "X-Phoenix-User", "Origin", "Sec-Fetch-Site", "X-Forwarded-Host", "Mcp-Removed"} {
			if r.Header.Get(k) != "" {
				t.Errorf("upstream received %s", k)
			}
		}
		if r.Header.Get("X-Forwarded-For") != "192.0.2.30" || r.Header.Get("Mcp-Protocol-Version") != "2026-07-28" || r.Header.Get("X-Request-ID") != "fixture-id" {
			t.Error("missing verified proxy metadata")
		}
		claims := verifyVector(t, r.Header.Get("X-Phoenix-Identity"))
		if claims["scope"] != "read" || claims["aud"] != "storage" || claims["kind"] != "api_key" {
			t.Error("incorrect effective grant")
		}
		b, err := io.ReadAll(r.Body)
		if err != nil || string(b) != "{}" {
			t.Error("request body changed")
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Set-Cookie", "upstream=fixture")
		w.Header().Set("Mcp-Session-Id", "fixture-id")
		_, _ = io.WriteString(w, `{"ok":true}`)
	}), 64)
	req := httptest.NewRequest("POST", "/api/extensions/storage/call/mcp?limit=2", strings.NewReader("{}"))
	for _, k := range []string{"Authorization", "Cookie", "X-API-Key", "X-Phoenix-Identity", "X-Phoenix-User", "Origin", "Sec-Fetch-Site", "X-Forwarded-Host", "X-Forwarded-For", "Mcp-Removed"} {
		req.Header.Set(k, "fixture")
	}
	req.Header.Set("Connection", "Mcp-Removed")
	req.Header.Set("Mcp-Protocol-Version", "2026-07-28")
	rec := httptest.NewRecorder()
	p.Serve(rec, req, "/mcp", "fixture-id", "192.0.2.30", Identity{UserID: 42, KeyID: 1})
	if rec.Code != 200 || rec.Body.String() != `{"ok":true}` || rec.Header().Get("Set-Cookie") != "" || rec.Header().Get("Mcp-Session-Id") != "fixture-id" {
		t.Errorf("bad proxy response %d %s %v", rec.Code, rec.Body, rec.Header())
	}
}

func TestGatewayLimitsAndResponses(t *testing.T) {
	calls := 0
	p := fixtureProxy(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		switch r.URL.Path {
		case "/storage/api/v1/redirect":
			http.Redirect(w, r, "/storage/", http.StatusFound)
		case "/storage/api/v1/html":
			w.Header().Set("Content-Type", "text/html")
			_, _ = io.WriteString(w, "<h1>dashboard</h1>")
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}), 4)
	for _, tc := range []struct {
		path, method, body string
		size               int64
		write              bool
		status             int
	}{
		{"/api/v1/buckets", "POST", "12345", -1, true, 413}, {"/api/v1/buckets", "POST", "12345", 5, true, 413},
		{"/api/v1/buckets", "POST", "", 0, false, 403}, {"/session", "POST", "", 0, true, 404},
		{"/api/v1/redirect", "GET", "", 0, false, 502}, {"/api/v1/html", "GET", "", 0, false, 502}, {"/api/v1/buckets", "DELETE", "", 0, true, 204},
	} {
		req := httptest.NewRequest(tc.method, "/unused", strings.NewReader(tc.body))
		req.ContentLength = tc.size
		rec := httptest.NewRecorder()
		p.Serve(rec, req, tc.path, "r", "", Identity{UserID: 1, Write: tc.write})
		if rec.Code != tc.status {
			t.Errorf("%s %s = %d, want %d", tc.method, tc.path, rec.Code, tc.status)
		}
	}
	if calls != 3 {
		t.Errorf("unexpected upstream call count %d", calls)
	}
	for _, path := range []string{"/api/v1/../session", "/api/v1//buckets", "/api/v1/%2Fbucket"} {
		if ValidRequestPath(path, path) {
			t.Errorf("accepted unclean path %s", path)
		}
	}
	if ValidRequestPath("/api/v1/buckets", "/api%2fv1/buckets") {
		t.Error("accepted encoded separator")
	}
}

func TestGatewayStreamsBeforeCompletion(t *testing.T) {
	release := make(chan struct{})
	p := fixtureProxy(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: first\n\n")
		if err := http.NewResponseController(w).Flush(); err != nil {
			t.Error(err)
		}
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}), 16)
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.Serve(w, r, "/mcp", "r", "", Identity{UserID: 1})
	}))
	defer gateway.Close()
	defer close(release)
	client := gateway.Client()
	client.Timeout = 3 * time.Second
	resp, err := client.Get(gateway.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	line, err := bufio.NewReader(resp.Body).ReadString('\n')
	if err != nil || line != "data: first\n" {
		t.Fatalf("first event %q, %v", line, err)
	}
}

func TestGatewayDeadlineIncludesInboundBody(t *testing.T) {
	p := fixtureProxy(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("expired request reached extension") }), 64)
	reader, writer := io.Pipe()
	defer func() { _ = writer.Close() }()
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	req := httptest.NewRequestWithContext(ctx, "POST", "/proxy", reader)
	rec := httptest.NewRecorder()
	p.Serve(rec, req, "/mcp", "r", "", Identity{UserID: 1})
	if rec.Code != http.StatusRequestTimeout {
		t.Fatalf("got %d, want 408", rec.Code)
	}
}
