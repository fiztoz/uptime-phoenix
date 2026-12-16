package http

import (
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/auth"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/http/handlers"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/mcp"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository/memory"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

type gatewayFixtureTransport struct {
	http.RoundTripper
	key string
}

func (tr gatewayFixtureTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.Header.Set("X-API-Key", tr.key)
	return tr.RoundTripper.RoundTrip(req)
}

// The receiver SDK requires a loopback Host on a loopback listener. Verify
// Phoenix's actual Service authority and path before mapping to that listener.
func gatewayFixturePort(t *testing.T, dir, receiver, service, path string) int {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, receiver+".address"))
	if err != nil {
		t.Fatal(err)
	}
	raw, httpURL := strings.CutPrefix(string(data), "http://")
	addr, err := netip.ParseAddrPort(raw)
	if !httpURL || err != nil || addr.Addr() != netip.MustParseAddr("127.0.0.1") || addr.Port() == 0 {
		t.Fatalf("invalid %s fixture listener", receiver)
	}
	target := &url.URL{Scheme: "http", Host: addr.String()}
	proxy := &httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) { r.SetURL(target) }}
	bridge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		local := r.Context().Value(http.LocalAddrContextKey).(*net.TCPAddr)
		if r.Host != fmt.Sprintf("%s.fixture.svc:%d", service, local.Port) || r.URL.RequestURI() != path || r.Method != http.MethodPost {
			t.Errorf("unexpected %s Service route", receiver)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(bridge.Close)
	return bridge.Listener.Addr().(*net.TCPAddr).Port
}

// TestFederationRollbackRealReceivers runs via scripts/test-federation-receivers.sh.
// Swap stateless routers behind one origin, without changing the API key, grants,
// deployed catalog or receivers. Existing clients must observe the rollback.
func TestFederationRollbackRealReceivers(t *testing.T) {
	dir := os.Getenv("PHOENIX_FEDERATION_FIXTURE_DIR")
	if dir == "" {
		t.Skip("run scripts/test-federation-receivers.sh for the real-receiver gate")
	}
	ctx := t.Context()
	resolveFixtureServices(t, net.IPv4(127, 0, 0, 1))
	ecsPort := gatewayFixturePort(t, dir, "ecs", "storage", "/storage/mcp")
	kafkaPort := gatewayFixturePort(t, dir, "kafka", "kafka", "/kafka/mcp")
	t.Setenv("PHOENIX_EXT_IDENTITY_STORAGE", strings.Repeat("e", 32))
	t.Setenv("PHOENIX_EXT_IDENTITY_KAFKA_PHOENIX_EXT", strings.Repeat("k", 32))
	users, keys := memory.NewUserRepo(), memory.NewAPIKeyRepo()
	access := services.NewAccessService(users, memory.NewUserPermissionRepo(), nil, nil)
	entries := handlers.NewExtensionHandlers(fmt.Sprintf(`[
		{"id":"storage","title":"ECS","path":"/storage","gateway":{"service":"storage","namespace":"fixture","port":%d,"mcpPath":"/mcp"}},
		{"id":"kafka-phoenix-ext","title":"Kafka","path":"/kafka","gateway":{"service":"kafka","namespace":"fixture","port":%d,"mcpPath":"/mcp"}}
	]`, ecsPort, kafkaPort), access)
	svc := services.NewAuthService(users, keys, auth.NewJWTAuthenticator(strings.Repeat("j", 32), 24, users), auth.NewTOTPProvider("Phoenix"))
	admin, err := svc.CreateUser(ctx, "admin", "FixturePassword", true, true, "UTC", services.UserCapabilities{})
	if err != nil {
		t.Fatal(err)
	}
	member, err := svc.CreateUser(ctx, "reader", "FixturePassword", true, false, "UTC", services.UserCapabilities{CanCreateAPIKeys: true})
	if err != nil {
		t.Fatal(err)
	}
	const ecsID, kafkaID = "storage", "kafka-phoenix-ext"
	if err := access.ReplaceExtensionAccess(ctx, admin.ID, member.ID, []domain.ExtensionGrant{
		{ExtensionID: ecsID, Level: domain.ExtensionWrite}, {ExtensionID: kafkaID, Level: domain.ExtensionWrite},
	}); err != nil {
		t.Fatal(err)
	}
	key, _, err := svc.CreateAPIKey(ctx, member.ID, "rollback", []string{"mcp:read", "ext:" + ecsID + ":read", "ext:" + kafkaID + ":read"}, new(time.Now().Add(time.Hour)))
	if err != nil {
		t.Fatal(err)
	}
	router := func(ecs, kafka string) *echo.Echo {
		f := mcp.NewFederation(
			mcp.FederationTarget{ID: ecs, Gateway: entries.MCPGateway(ecs)},
			mcp.FederationTarget{ID: kafka, Gateway: entries.MCPGateway(kafka)},
		)
		reads := &mcp.Reads{Access: access, Federation: f, CatalogReads: mcp.CatalogReads{Auth: svc, Extensions: entries}}
		return NewRouter(handlers.NewHealthHandlers(func() bool { return true }), handlers.NewAuthHandlers(svc), nil, nil, nil,
			nil, nil, nil, nil, nil, nil, nil, nil, nil, nil,
			nil, nil, nil, nil, nil, nil, nil, nil, nil, entries,
			svc, access, keys, nil, embed.FS{}, RouterOptions{MCP: mcp.NewHandler(reads)}, nil, "")
	}
	var active atomic.Pointer[echo.Echo]
	active.Store(router(ecsID, kafkaID))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		active.Load().ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	client := server.Client()
	client.Timeout = 10 * time.Second
	client.Transport = gatewayFixtureTransport{client.Transport, key}
	connect := func(path string) *sdk.ClientSession {
		t.Helper()
		c := sdk.NewClient(&sdk.Implementation{Name: "rollback-fixture", Version: "1"}, nil)
		session, err := c.Connect(ctx, &sdk.StreamableClientTransport{
			Endpoint: server.URL + path, HTTPClient: client, DisableStandaloneSSE: true, MaxRetries: -1,
		}, &sdk.ClientSessionOptions{ProtocolVersion: "2025-11-25"})
		if err != nil {
			t.Fatalf("initialize %s: %v", path, err)
		}
		t.Cleanup(func() { _ = session.Close() })
		return session
	}
	const ecsPath, kafkaPath = "/api/extensions/storage/call/mcp", "/api/extensions/kafka-phoenix-ext/call/mcp"
	core := connect("/api/mcp")
	ecs, kafka := connect(ecsPath), connect(kafkaPath)
	const ecsTool, kafkaTool = "ecs_namespace_summary", "kafka_clusters_summary"
	const federatedECS, federatedKafka = "ext__" + ecsID + "__" + ecsTool, "ext__" + kafkaID + "__" + kafkaTool
	for _, enabled := range []bool{true, false} {
		if !enabled {
			active.Store(router("", ""))
		}
		tools := gatewayFixtureTools(t, core)
		if !tools["phoenix_list_extensions"] || tools[federatedECS] != enabled || tools[federatedKafka] != enabled {
			t.Fatalf("wrong public tool inventory with federation enabled=%t", enabled)
		}
		var catalog struct {
			Extensions []handlers.ExtensionView `json:"extensions"`
		}
		gatewayFixtureRead(t, core, "phoenix_list_extensions", &catalog)
		paths := map[string]string{}
		for _, entry := range catalog.Extensions {
			if entry.Level == domain.ExtensionRead {
				paths[entry.ID] = entry.MCP
			}
		}
		if paths[ecsID] != ecsPath || paths[kafkaID] != kafkaPath {
			t.Fatal("read-scoped gateway paths disappeared from the core catalog")
		}
		kafkaTools := gatewayFixtureTools(t, kafka)
		if !gatewayFixtureTools(t, ecs)[ecsTool] || !kafkaTools[kafkaTool] || kafkaTools["kafka_set_threshold"] || kafkaTools["kafka_delete_threshold"] {
			t.Fatal("direct gateway lost a summary or advertised a mutation to the read key")
		}
		var storage struct {
			Used int64 `json:"namespace_used_bytes"`
		}
		var queue struct {
			Clusters []struct {
				Bytes int64 `json:"total_bytes"`
			} `json:"clusters"`
		}
		gatewayFixtureRead(t, ecs, ecsTool, &storage)
		gatewayFixtureRead(t, kafka, kafkaTool, &queue)
		if storage.Used != 4096 || len(queue.Clusters) != 2 || queue.Clusters[0].Bytes != 35 || queue.Clusters[1].Bytes != 35 {
			t.Fatalf("direct gateway evidence missing with federation enabled=%t", enabled)
		}
		if enabled {
			var namespace struct {
				Used int64 `json:"used_bytes"`
			}
			var fleet struct {
				Bytes int64 `json:"total_bytes"`
			}
			gatewayFixtureRead(t, core, federatedECS, &namespace)
			gatewayFixtureRead(t, core, federatedKafka, &fleet)
			if namespace.Used != storage.Used || fleet.Bytes != queue.Clusters[0].Bytes+queue.Clusters[1].Bytes {
				t.Fatal("federated summaries did not match direct evidence before rollback")
			}
		}
	}
	for _, name := range []string{federatedECS, federatedKafka} {
		_, err := core.CallTool(ctx, &sdk.CallToolParams{Name: name})
		var rpcErr *jsonrpc.Error
		if !errors.As(err, &rpcErr) || rpcErr.Code != jsonrpc.CodeInvalidParams || !strings.Contains(rpcErr.Message, "unknown tool") {
			t.Fatalf("cached tool %s was not rejected as unknown after rollback", name)
		}
	}
}

func gatewayFixtureTools(t *testing.T, session *sdk.ClientSession) map[string]bool {
	t.Helper()
	list, err := session.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]bool{}
	for _, tool := range list.Tools {
		found[tool.Name] = true
	}
	return found
}

func gatewayFixtureRead(t *testing.T, session *sdk.ClientSession, name string, out any) {
	t.Helper()
	res, err := session.CallTool(t.Context(), &sdk.CallToolParams{Name: name})
	if err != nil || res.IsError {
		t.Fatalf("read %s failed: %v", name, err)
	}
	data, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, out); err != nil {
		t.Fatalf("invalid structured result for %s: %v", name, err)
	}
}
