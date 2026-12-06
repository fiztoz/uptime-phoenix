package http

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/miekg/dns"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/auth"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/http/handlers"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/http/middleware"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository/memory"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

// resolveFixtureServices maps the registered names only inside the test process.
// Keeping the real dialer also exercises the configured Service name, port and path.
func resolveFixtureServices(t *testing.T, storageIP net.IP) {
	t.Helper()
	conn, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ready := make(chan struct{})
	server := &dns.Server{PacketConn: conn, NotifyStartedFunc: func() { close(ready) }, Handler: dns.HandlerFunc(func(w dns.ResponseWriter, r *dns.Msg) {
		answer := new(dns.Msg)
		answer.SetReply(r)
		for _, q := range r.Question {
			if strings.HasSuffix(q.Name, ".fixture.svc.") && q.Qtype == dns.TypeA {
				ip := net.IPv4(127, 0, 0, 1)
				if q.Name == "storage.fixture.svc." {
					ip = storageIP
				}
				answer.Answer = append(answer.Answer, &dns.A{Hdr: dns.RR_Header{Name: q.Name, Rrtype: dns.TypeA, Class: dns.ClassINET}, A: ip})
			}
		}
		_ = w.WriteMsg(answer)
	})}
	done := make(chan error, 1)
	go func() { done <- server.ActivateAndServe() }()
	<-ready
	old := net.DefaultResolver
	net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, conn.LocalAddr().String())
	}}
	t.Cleanup(func() {
		net.DefaultResolver = old
		if err := server.Shutdown(); err != nil {
			t.Error(err)
		}
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
}

func TestRegisteredGatewayAuthAndDiscovery(t *testing.T) {
	signing := "0123456789abcdef0123456789abcdef"
	storageIP := net.IPv4(127, 0, 0, 1)
	if addr := os.Getenv("PHOENIX_TEST_ECS_GATEWAY_ADDR"); addr != "" {
		ip, err := netip.ParseAddrPort(addr)
		if err != nil || !ip.Addr().IsPrivate() || !ip.Addr().Is4() {
			t.Fatal("invalid private ECS fixture endpoint")
		}
		storageIP = net.IP(ip.Addr().AsSlice())
		signing = os.Getenv("PHOENIX_TEST_ECS_SIGNING_KEY")
		if len(signing) < 32 {
			t.Fatal("missing fixture key")
		}
	}
	resolveFixtureServices(t, storageIP)
	t.Setenv("PHOENIX_EXT_IDENTITY_STORAGE", signing)
	t.Setenv("PHOENIX_EXT_IDENTITY_QUEUE", "abcdefghijklmnop0123456789abcdef")
	finishStream := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/queue/mcp" {
			w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
			w.Header().Set("X-Accel-Buffering", "yes")
			_, _ = io.WriteString(w, "data: ready\n\n")
			if err := http.NewResponseController(w).Flush(); err != nil {
				t.Error(err)
			}
			select {
			case <-finishStream:
			case <-r.Context().Done():
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"forwarded":true}`)
	}))
	defer upstream.Close()
	port := upstream.Listener.Addr().(*net.TCPAddr).Port
	// Optionally run the same authenticated route against the production ECS binary.
	// Bind the receiver to a private interface, as an in-cluster Service would be.
	storagePort := port
	if addr := os.Getenv("PHOENIX_TEST_ECS_GATEWAY_ADDR"); addr != "" {
		storagePort = int(netip.MustParseAddrPort(addr).Port())
	}
	catalog := fmt.Sprintf(`[
 {"id":"storage","title":"Storage","path":"/storage","gateway":{"service":"storage","namespace":"fixture","port":%d,"mcpPath":"/mcp"}},
 {"id":"queue","title":"Queue","path":"/queue","gateway":{"service":"queue","namespace":"fixture","port":%d,"mcpPath":"/mcp"}},
 {"id":"legacy","title":"Legacy","path":"/legacy"}]`, storagePort, port)
	users, keys := memory.NewUserRepo(), memory.NewAPIKeyRepo()
	access := services.NewAccessService(users, memory.NewUserPermissionRepo(), nil, nil)
	svc := services.NewAuthService(users, keys, auth.NewJWTAuthenticator("fixture-session-signing-key", 24, users), auth.NewTOTPProvider("Phoenix"))
	ctx := t.Context()
	admin, err := svc.CreateUser(ctx, "admin", "example-password", true, true, "UTC", services.UserCapabilities{})
	if err != nil {
		t.Fatal(err)
	}
	member, err := svc.CreateUser(ctx, "member", "example-password", true, false, "UTC", services.UserCapabilities{CanCreateAPIKeys: true})
	if err != nil {
		t.Fatal(err)
	}
	eh := handlers.NewExtensionHandlers(catalog, access)
	e := echo.New()
	e.IPExtractor = clientIPExtractor([]netip.Prefix{})
	e.Use(middleware.RequestID())
	registerExtensionGateway(e, eh, svc, keys, "")
	e.GET("/api/extensions", eh.List, middleware.SessionOrAPIKey(svc, keys, "read"))
	grant := func(level domain.ExtensionLevel) {
		t.Helper()
		if err := access.ReplaceExtensionAccess(ctx, admin.ID, member.ID, []domain.ExtensionGrant{{ExtensionID: "storage", Level: level}}); err != nil {
			t.Fatal(err)
		}
	}
	grant(domain.ExtensionWrite)
	expiry := time.Now().Add(time.Hour)
	newKey := func(owner int64, scopes ...string) string {
		t.Helper()
		raw, _, err := svc.CreateAPIKey(ctx, owner, "fixture", scopes, &expiry)
		if err != nil {
			t.Fatal(err)
		}
		return "ApiKey " + raw
	}
	readKey := newKey(member.ID, "read", "ext:storage:read")
	adminKey := newKey(admin.ID, "ext:*")
	t.Run("first SSE event reaches the authenticated Echo client before upstream completion", func(t *testing.T) {
		gateway := httptest.NewServer(e)
		defer gateway.Close()
		defer close(finishStream)
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, gateway.URL+"/api/extensions/queue/call/mcp", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", adminKey)
		resp, err := gateway.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK || resp.Header.Get("X-Accel-Buffering") != "no" {
			t.Fatalf("unexpected event-stream response: status=%d buffering=%q", resp.StatusCode, resp.Header.Get("X-Accel-Buffering"))
		}
		reader := bufio.NewReader(resp.Body)
		for _, want := range []string{"data: ready\n", "\n"} {
			if got, err := reader.ReadString('\n'); err != nil || got != want {
				t.Fatalf("streamed event line %q, want %q: %v", got, want, err)
			}
		}
	})
	token, err := svc.Login(ctx, "member", "example-password")
	if err != nil {
		t.Fatal(err)
	}
	call := func(method, path, credential, body string, expected int) string {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		switch credential {
		case "cookie", "cookie-and-invalid":
			req.AddCookie(&http.Cookie{Name: middleware.SessionCookieName, Value: token})
			if credential == "cookie-and-invalid" {
				req.Header.Set("Authorization", "Bearer fixture-invalid")
			}
		case "foreign":
			req.Header.Set("Sec-Fetch-Site", "cross-site")
			req.Header.Set("Authorization", readKey)
		default:
			req.Header.Set("Authorization", credential)
		}
		w := httptest.NewRecorder()
		e.ServeHTTP(w, req)
		if w.Code != expected {
			t.Fatalf("%s %s = %d, want %d: %s", method, path, w.Code, expected, w.Body.String())
		}
		return w.Body.String()
	}
	visible := call("GET", "/api/extensions", readKey, "", 200)
	if !strings.Contains(visible, `"mcp":"/api/extensions/storage/call/mcp"`) || !strings.Contains(visible, `"api":true`) {
		t.Fatal("missing programmatic catalog fields")
	}
	for _, word := range []string{"gateway", signing, "fixture", "namespace", "service", "queue"} {
		if strings.Contains(visible, word) {
			t.Errorf("private or ungranted catalog data %q", word)
		}
	}
	const route = "/api/extensions/storage/call"
	who := call("GET", route+"/api/v1/whoami", readKey, "", 200)
	if storagePort != port {
		var v struct {
			Subject string `json:"subject"`
			Kind    string `json:"kind"`
		}
		if err := json.Unmarshal([]byte(who), &v); err != nil || v.Subject != strconv.FormatInt(member.ID, 10) || v.Kind != "api_key" {
			t.Fatalf("real ECS identity %s: %v", who, err)
		}
		init := call("POST", route+"/mcp", readKey, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"phoenix-gateway-test","version":"1"}}}`, 200)
		if !strings.Contains(init, "ecs-phoenix-ext") {
			t.Fatal("ECS did not initialize MCP")
		}
		list := call("POST", route+"/mcp", readKey, `{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`, 200)
		if !strings.Contains(list, "ecs_list_buckets") {
			t.Fatalf("real ECS tools missing: %.400s", list)
		}
		result := call("POST", route+"/mcp", readKey, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"ecs_namespace_summary","arguments":{}}}`, 200)
		if strings.Contains(result, `"error"`) || !strings.Contains(result, "fixture") {
			t.Fatalf("real ECS tool failed: %.400s", result)
		}
	}
	call("GET", route+"/api/v1/whoami", "cookie", "", 200)
	call("GET", route+"/api/v1/whoami", "cookie-and-invalid", "", 401)
	call("POST", route+"/mcp", "cookie", "{}", 401)
	call("POST", route+"/mcp", "foreign", "{}", 403)
	call("GET", route+"/api/v1/whoami", "foreign", "", 403)
	call("PUT", route+"/api/v1/thresholds", readKey, "{}", 403)
	call("GET", "/api/extensions/queue/call/api/v1/whoami", readKey, "", 403)
	call("GET", "/api/extensions/unknown/call/api/v1/whoami", adminKey, "", 404)
	call("GET", "/api/extensions/legacy/call/api/v1/whoami", adminKey, "", 404)
	call("GET", route+"/api/v1/whoami", adminKey, "", 200)
	call("GET", "/api/extensions/queue/call/api/v1/whoami", adminKey, "", 200)
	grant(domain.ExtensionView)
	call("GET", route+"/api/v1/whoami", readKey, "", 403)
	for range 30 {
		call("POST", "/api/extensions/queue/call/api/v1/items", adminKey, "{}", 200)
	}
	call("POST", "/api/extensions/queue/call/api/v1/items", adminKey, "{}", 429)
	call("GET", "/api/extensions/queue/call/api/v1/items", adminKey, "", 200)
}
