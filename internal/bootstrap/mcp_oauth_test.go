package bootstrap

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/auth"
	httppkg "github.com/fiztoz/uptime-phoenix/internal/adapters/http"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/http/handlers"
	sqliterepo "github.com/fiztoz/uptime-phoenix/internal/adapters/repository/sqlite"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

const mcpTestClients = `[{"id":"desktop","name":"Desktop Client","redirect_uri":"http://127.0.0.1:8001/callback"}]`

func TestParseMCPOAuthClients(t *testing.T) {
	t.Parallel()
	clients, err := parseMCPOAuthClients(` [{"id":"desktop","name":"Desktop Client","redirect_uri":"http://127.0.0.1:8001/callback"},
		{"id":"ide","name":"IDE","redirect_uri":"https://ide.example/oauth/callback"}] `)
	if err != nil || len(clients) != 2 || clients[1].ID != "ide" || clients[1].Name != "IDE" ||
		clients[1].RedirectURI != "https://ide.example/oauth/callback" {
		t.Fatalf("valid registry: %v, %+v", err, clients)
	}
	many := "[" + strings.TrimSuffix(strings.Repeat(`{"id":"a","name":"a","redirect_uri":"https://a.example/cb"},`, maxMCPOAuthClients+1), ",") + "]"
	for name, raw := range map[string]string{
		"object":        `{"id":"desktop"}`,
		"null":          `null`,
		"null-entry":    `[null]`,
		"unknown-field": `[{"id":"d","name":"D","redirect_uri":"https://d.example/cb","secret":"s"}]`,
		"trailing-data": mcpTestClients + `[]`,
		"two-arrays":    mcpTestClients + mcpTestClients,
		"not-json":      `desktop=http://127.0.0.1:8001/callback`,
		"too-many":      many,
		"too-large":     `[` + strings.Repeat(" ", maxMCPOAuthClientsBytes) + `]`,
	} {
		if _, err := parseMCPOAuthClients(raw); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// Without a list, or next to one when asked, the apps Phoenix knows may connect.
func TestMCPOAuthKnownAppsConfig(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		clients   string
		knownApps bool
		want      bool
	}{{"", false, true}, {" ", false, true}, {"[]", false, true}, {mcpTestClients, false, false}, {mcpTestClients, true, true}} {
		policy, err := mcpOAuthPolicy("https://phoenix.example", c.clients, c.knownApps)
		if err != nil || policy.KnownApps() != c.want {
			t.Errorf("%q with known apps %v: %v", c.clients, c.knownApps, err)
		}
	}
}

func TestMCPOAuthOrigin(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"https://phoenix.example":      "https://phoenix.example",
		"https://phoenix.example/":     "https://phoenix.example",
		" https://phoenix.example ":    "https://phoenix.example",
		"https://Phoenix.Example":      "https://phoenix.example",
		"https://phoenix.example:443":  "https://phoenix.example",
		"https://phoenix.example:8443": "https://phoenix.example:8443",
		"https://[2001:db8::1]:443":    "https://[2001:db8::1]",
		"https://[2001:db8::1]:8443/":  "https://[2001:db8::1]:8443",
	} {
		if got, err := mcpOAuthOrigin(in); err != nil || got != want {
			t.Errorf("%q: got %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{
		"", "http://phoenix.example", "https://", "https://phoenix.example/phoenix", "https://phoenix.example/?x=1",
		"https://phoenix.example?", "https://phoenix.example#top", "https://user@phoenix.example", "phoenix.example",
		"https:phoenix.example",
	} {
		if got, err := mcpOAuthOrigin(in); err == nil {
			t.Errorf("%q: accepted as %q", in, got)
		}
	}
}

func TestMCPOAuthPolicyConfig(t *testing.T) {
	t.Parallel()
	if _, err := mcpOAuthPolicy("https://phoenix.example", mcpTestClients, false); err != nil {
		t.Fatalf("valid configuration: %v", err)
	}
	for name, raw := range map[string]string{
		"duplicate-id":     `[{"id":"d","name":"D","redirect_uri":"https://d.example/cb"},{"id":"d","name":"E","redirect_uri":"https://e.example/cb"}]`,
		"bad-id":           `[{"id":"d d","name":"D","redirect_uri":"https://d.example/cb"}]`,
		"no-name":          `[{"id":"d","name":" ","redirect_uri":"https://d.example/cb"}]`,
		"http-callback":    `[{"id":"d","name":"D","redirect_uri":"http://d.example/cb"}]`,
		"callback-query":   `[{"id":"d","name":"D","redirect_uri":"https://d.example/cb?x=1"}]`,
		"callback-missing": `[{"id":"d","name":"D"}]`,
	} {
		if _, err := mcpOAuthPolicy("https://phoenix.example", raw, false); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestLoadConfigMCPOAuth(t *testing.T) {
	proxies := "10.0.0.2/32"
	load := func(enabled, clients, publicURL string) error {
		t.Helper()
		t.Setenv("JWT_SECRET", testJWTSecret)
		t.Setenv("PROBE_HUB_ID", "")
		t.Setenv("PROBE_SECRET_KEY_FILE", "")
		t.Setenv("MCP_OAUTH_ENABLED", enabled)
		t.Setenv("MCP_OAUTH_CLIENTS", clients)
		t.Setenv("PUBLIC_URL", publicURL)
		t.Setenv("TRUSTED_PROXY_CIDRS", proxies)
		_, err := LoadConfig()
		return err
	}
	// Off by default, and nothing else is required for it to stay off.
	if err := load("", "", ""); err != nil {
		t.Fatalf("default: %v", err)
	}
	if err := load("false", "", "http://localhost:3000"); err != nil {
		t.Fatalf("explicitly off: %v", err)
	}
	// A registry can be prepared and is checked as soon as it is set.
	if err := load("false", mcpTestClients, "https://phoenix.example"); err != nil {
		t.Fatalf("prepared registry: %v", err)
	}
	for name, args := range map[string][3]string{
		"registry-without-https": {"false", mcpTestClients, "http://phoenix.example"},
		"registry-without-url":   {"false", mcpTestClients, ""},
		"malformed-registry":     {"false", `[{"id":"desktop"}`, "https://phoenix.example"},
		"enabled-without-https":  {"true", "", "http://phoenix.example"},
		"enabled-not-boolean":    {"maybe", mcpTestClients, "https://phoenix.example"},
	} {
		if err := load(args[0], args[1], args[2]); err == nil || errors.Is(err, errMCPOAuthNeedsProxy) {
			t.Errorf("%s: want a configuration error, got %v", name, err)
		}
	}
	// A complete, valid configuration switches it on.
	if err := load("true", mcpTestClients, "https://phoenix.example"); err != nil {
		t.Fatalf("enabled: %v", err)
	}
	if err := load("true", "", "https://phoenix.example"); err != nil {
		t.Fatalf("enabled for the known apps: %v", err)
	}
	// Phoenix sees HTTPS only through a trusted proxy, so enabling it without
	// one is refused; a prepared registry does not need one yet.
	proxies = ""
	if err := load("true", mcpTestClients, "https://phoenix.example"); !errors.Is(err, errMCPOAuthNeedsProxy) {
		t.Fatalf("enabled without a trusted proxy: got %v", err)
	}
	if err := load("false", mcpTestClients, "https://phoenix.example"); err != nil {
		t.Fatalf("prepared registry without a proxy: %v", err)
	}
}

// The runtime builds from the validated configuration alone: one policy for
// the bearer check and every route, and the browser key from JWT_SECRET.
func TestNewMCPOAuthRuntime(t *testing.T) {
	t.Parallel()
	db, err := sqliterepo.NewDB("file:" + t.TempDir() + "/oauth.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	cfg := Config{PublicURL: "https://phoenix.example", MCPOAuthClients: mcpTestClients, JWTSecret: testJWTSecret}
	access, routes, err := newMCPOAuthRuntime(cfg, db, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if access == nil || routes == nil || routes.Browser == nil || routes.Token == nil || routes.Discovery == nil || routes.Applications == nil {
		t.Fatalf("incomplete runtime: %v %+v", access, routes)
	}
	if access.Resource() != "https://phoenix.example/api/mcp" {
		t.Fatalf("audience %q", access.Resource())
	}
	// Mounted as run.go mounts it, behind the one trusted proxy.
	proxies := []netip.Prefix{netip.MustParsePrefix("10.0.0.2/32")}
	access, routes, err = newMCPOAuthRuntime(cfg, db, nil, proxies)
	if err != nil {
		t.Fatal(err)
	}
	users := sqliterepo.NewUserRepo(db)
	authSvc := services.NewAuthService(users, nil, auth.NewJWTAuthenticator(testJWTSecret, 1, users), nil)
	router := httppkg.NewRouter(handlers.NewHealthHandlers(func() bool { return true }), handlers.NewAuthHandlers(authSvc), nil, nil, nil,
		nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, authSvc, nil, nil, nil, embed.FS{},
		httppkg.RouterOptions{MCPOAuth: access, MCPOAuthRoutes: routes, TrustedProxyCIDRs: proxies}, nil, "")
	serve := func(path, peer string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, "http://phoenix.example"+path, nil)
		r.RemoteAddr = peer + ":4000"
		r.Header.Set("X-Forwarded-Proto", "https")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		return w
	}
	if w := serve(handlers.MCPOAuthServerMetadataPath, "10.0.0.2"); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"issuer":"https://phoenix.example"`) {
		t.Fatalf("discovery: %d %s", w.Code, w.Body)
	}
	authorize := handlers.MCPOAuthAuthorizePath + "?" + url.Values{"response_type": {"code"}, "client_id": {"desktop"},
		"redirect_uri": {"http://127.0.0.1:8001/callback"}, "resource": {"https://phoenix.example/api/mcp"}, "scope": {"mcp:read"},
		"code_challenge": {strings.Repeat("A", 43)}, "code_challenge_method": {"S256"}, "state": {"s"}}.Encode()
	if w := serve(authorize, "10.0.0.2"); w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/oauth/consent" {
		t.Fatalf("authorize via the trusted proxy: %d %q", w.Code, w.Header().Get("Location"))
	}
	// The same claim of HTTPS from any other peer is not believed.
	if w := serve(authorize, "10.0.0.3"); w.Code != http.StatusForbidden {
		t.Fatalf("authorize from an untrusted peer: %d", w.Code)
	}
	cfg.JWTSecret = "short"
	if _, _, err := newMCPOAuthRuntime(cfg, db, nil, nil); err == nil {
		t.Fatal("accepted a weak browser key")
	}
}

type countingPruner struct {
	mu    sync.Mutex
	calls int
	fail  int
}

func (p *countingPruner) PruneExpired(context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls++
	if p.calls <= p.fail {
		return fmt.Errorf("pass %d failed", p.calls)
	}
	return nil
}

func (p *countingPruner) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

type recordingLog struct {
	mu    sync.Mutex
	warns []string
}

func (l *recordingLog) Warn(msg string, _ ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.warns = append(l.warns, msg)
}

func TestMCPOAuthCleanupLoop(t *testing.T) {
	t.Parallel()
	pruner := &countingPruner{fail: 2}
	log := &recordingLog{}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		mcpOAuthCleanupLoop(ctx, pruner, 5*time.Millisecond, log)
	}()

	// It keeps going after failed passes, one pass per tick.
	deadline := time.Now().Add(5 * time.Second)
	for pruner.count() < 5 {
		if time.Now().After(deadline) {
			t.Fatalf("only %d passes", pruner.count())
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("cleanup did not stop with its context")
	}
	stopped := pruner.count()
	time.Sleep(30 * time.Millisecond)
	if pruner.count() != stopped {
		t.Fatal("cleanup ran after its context ended")
	}
	log.mu.Lock()
	defer log.mu.Unlock()
	if len(log.warns) != 2 {
		t.Fatalf("logged %d warnings for 2 failed passes", len(log.warns))
	}

	// No pass happens before the first interval elapses.
	idle := &countingPruner{}
	quick, stop := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer stop()
	mcpOAuthCleanupLoop(quick, idle, time.Hour, log)
	if idle.count() != 0 {
		t.Fatal("cleanup ran before its first interval")
	}
}
