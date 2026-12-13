package mcp

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/labstack/echo/v4"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/auth"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/extensiongateway"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/http/middleware"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

// TestFederationRealReceivers is opt-in via scripts/test-federation-receivers.sh.
// It runs actual receiver muxes over loopback, not Kubernetes or broker traffic.
func TestFederationRealReceivers(t *testing.T) {
	dir := os.Getenv("PHOENIX_FEDERATION_FIXTURE_DIR")
	if dir == "" {
		t.Skip("run scripts/test-federation-receivers.sh for the real-receiver gate")
	}
	ctx := t.Context()
	const ecsID, kafkaID = "storage", "kafka-phoenix-ext"
	loopbackTransport := http.DefaultTransport.(*http.Transport).Clone()
	loopbackTransport.Proxy = nil
	t.Cleanup(loopbackTransport.CloseIdleConnections)
	var outage atomic.Bool
	fixtureTarget := func(file, id, path, label, secret string) FederationTarget {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(dir, file))
		if err != nil {
			t.Fatal(err)
		}
		local, err := url.Parse(string(data))
		if err != nil || local.Scheme != "http" || local.User != nil || local.Hostname() != "127.0.0.1" || local.Port() == "" || local.Path != "" || local.RawQuery != "" || local.Fragment != "" {
			t.Fatal("receiver fixture must be an IPv4 loopback HTTP listener")
		}
		if _, err := net.ResolveTCPAddr("tcp4", local.Host); err != nil {
			t.Fatal("receiver fixture has an invalid port")
		}
		cfg := extensiongateway.Config{Service: label, Namespace: "fixture", Port: 8080, MCPPath: "/mcp"}
		gateway, err := extensiongateway.New(id, path, cfg, secret, ecsRoundTrip(func(req *http.Request) (*http.Response, error) {
			if want := "http://" + label + ".fixture.svc:8080" + path + "/mcp"; req.URL.String() != want {
				_ = req.Body.Close()
				return nil, errors.New("unexpected receiver route")
			}
			if label == "ecs" && outage.Load() {
				defer func() { _ = req.Body.Close() }()
				<-req.Context().Done()
				return nil, req.Context().Err()
			}
			// Keep the production gateway route checked above. Rewrite only the
			// in-process dial target to the isolated receiver test listener.
			req = req.Clone(req.Context())
			req.URL.Host = local.Host
			req.Host = local.Host
			return loopbackTransport.RoundTrip(req)
		}))
		if err != nil {
			t.Fatal(err)
		}
		return FederationTarget{ID: id, Gateway: gateway}
	}
	ecs := fixtureTarget("ecs.address", ecsID, "/storage", "ecs", strings.Repeat("e", 32))
	kafka := fixtureTarget("kafka.address", kafkaID, "/kafka", "kafka", strings.Repeat("k", 32))
	federation := NewFederation(ecs, kafka)
	if federation == nil || federation.ecs == nil || federation.kafka == nil {
		t.Fatal("expected both registered receivers")
	}
	repos, access := newFederationTestRepository(t)
	users, keys := repos.UserRepo, repos.APIKeyRepo
	access.SetExtensionCatalog([]string{ecsID, kafkaID})
	authSvc := services.NewAuthService(users, keys, auth.NewJWTAuthenticator(strings.Repeat("j", 32), 24, users), auth.NewTOTPProvider("Phoenix"))
	createUser := func(name string, admin bool) *domain.User {
		t.Helper()
		u, err := authSvc.CreateUser(ctx, name, "FixturePassword", true, admin, "UTC", services.UserCapabilities{CanCreateAPIKeys: true})
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	admin, member := createUser("fixture-admin", true), createUser("fixture-member", false)
	investigation, monitorID, _ := seedFederationInvestigation(t, repos, access, admin.ID, member.ID)
	grant := func(ids ...string) {
		t.Helper()
		entries := make([]domain.ExtensionGrant, 0, len(ids))
		for _, id := range ids {
			entries = append(entries, domain.ExtensionGrant{ExtensionID: id, Level: domain.ExtensionWrite})
		}
		if err := access.ReplaceExtensionAccess(ctx, admin.ID, member.ID, entries); err != nil {
			t.Fatal(err)
		}
	}
	grant(ecsID, kafkaID)
	key, meta, err := authSvc.CreateAPIKey(ctx, member.ID, "federation-fixture", []string{"mcp:read", "ext:" + ecsID, "ext:" + kafkaID}, new(time.Now().Add(time.Hour)))
	if err != nil {
		t.Fatal(err)
	}
	connect := func(f *Federation) *sdk.ClientSession {
		t.Helper()
		e := echo.New()
		e.POST("/api/mcp", NewHandler(&Reads{Access: access, Federation: f, Investigation: investigation, CatalogReads: CatalogReads{Auth: authSvc}}), middleware.SessionOrAPIKey(authSvc, keys, "mcp"))
		server := httptest.NewServer(e)
		t.Cleanup(server.Close)
		client := sdk.NewClient(&sdk.Implementation{Name: "phoenix-receiver-fixture", Version: "1"}, nil)
		session, err := client.Connect(ctx, &sdk.StreamableClientTransport{
			Endpoint: server.URL + "/api/mcp", DisableStandaloneSSE: true, MaxRetries: -1,
			HTTPClient: &http.Client{Timeout: 12 * time.Second, Transport: ecsRoundTrip(func(req *http.Request) (*http.Response, error) {
				req = req.Clone(req.Context())
				req.Header.Set("X-API-Key", key)
				return loopbackTransport.RoundTrip(req)
			})},
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = session.Close() })
		return session
	}
	wantTools := func(session *sdk.ClientSession, wantECS, wantKafka bool) {
		t.Helper()
		list, err := session.ListTools(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		found := map[string]bool{}
		for _, tool := range list.Tools {
			if strings.HasPrefix(tool.Name, "ext__") && tool.Name != federation.ecs.name && tool.Name != federation.kafka.name {
				t.Fatalf("unexpected federated tool: %s", tool.Name)
			}
			found[tool.Name] = true
		}
		if !found["phoenix_whoami"] || found[federation.ecs.name] != wantECS || found[federation.kafka.name] != wantKafka {
			t.Fatal("discovery did not respect the active receiver set")
		}
	}
	call := func(session *sdk.ClientSession, name string, args, out any) {
		t.Helper()
		res, err := session.CallTool(ctx, &sdk.CallToolParams{Name: name, Arguments: args})
		if err != nil || res.IsError {
			t.Fatalf("approved tool %s failed: %v", name, err)
		}
		wire, err := json.Marshal(res)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(wire), "fixture-private-") {
			t.Fatal("private receiver content escaped the projection")
		}
		data, err := json.Marshal(res.StructuredContent)
		if err != nil {
			t.Fatal(err)
		}
		decoder := json.NewDecoder(strings.NewReader(string(data)))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(out); err != nil {
			t.Fatal(err)
		}
	}
	deny := func(session *sdk.ClientSession, name string) {
		t.Helper()
		if res, err := session.CallTool(ctx, &sdk.CallToolParams{Name: name, Arguments: struct{}{}}); err == nil && !res.IsError {
			t.Fatalf("unauthorized tool %s returned success", name)
		}
	}
	client := connect(federation)
	wantTools(client, true, true)
	var es ecsSummary
	var ks kafkaSummary
	call(client, federation.ecs.name, struct{}{}, &es)
	call(client, federation.kafka.name, struct{}{}, &ks)
	if es.Source != ecsID || es.TraceID == "" || es.UsedBytes == nil || *es.UsedBytes != 4096 || ks.Source != kafkaID || ks.TraceID == "" || !ks.Complete || ks.TotalBytes == nil || *ks.TotalBytes != 70 {
		t.Fatal("real receiver evidence was missing or changed")
	}
	args := map[string]any{"monitor_id": monitorID, "extension_ids": []string{ecsID, kafkaID}}
	var combined investigationContextView
	call(client, investigationContextTool, args, &combined)
	if combined.Monitor == nil || combined.Monitor.MonitorID != monitorID || len(combined.Monitor.Observations) != 1 || len(combined.Extensions) != 2 || combined.Extensions[0].ECS == nil || combined.Extensions[1].Kafka == nil {
		t.Fatal("combined read lost monitor evidence or a receiver")
	}
	for _, name := range []string{"kafka_set_threshold", "kafka_delete_threshold"} {
		deny(client, fmt.Sprintf("ext__%s__%s", kafkaID, name))
	}
	// The receiver also withholds mutations under the same signing ceiling.
	downstream, err := kafka.Gateway.ConnectReadMCP(ctx, member.ID, meta.ID, "fixture-kafka-read")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = downstream.Close() }()
	list, err := downstream.ListTools(ctx, nil)
	if err != nil || len(list.Tools) != 4 {
		t.Fatalf("expected Kafka read tools only: %v", err)
	}
	for _, tool := range list.Tools {
		if tool.Name == "kafka_set_threshold" || tool.Name == "kafka_delete_threshold" {
			t.Fatal("read identity advertised a Kafka mutation")
		}
	}
	outage.Store(true)
	wantTools(client, false, true)
	deny(client, federation.ecs.name)
	var partial investigationContextView
	call(client, investigationContextTool, args, &partial)
	if partial.Monitor == nil || len(partial.Monitor.Observations) != 1 || len(partial.Extensions) != 2 || partial.Extensions[0].Status != "timed_out" || partial.Extensions[0].ECS != nil || partial.Extensions[1].Status != "available" || partial.Extensions[1].Kafka == nil {
		t.Fatal("ECS timeout swallowed other evidence or populated stale data")
	}
	outage.Store(false)
	grant(ecsID)
	wantTools(client, true, false)
	deny(client, federation.kafka.name)
	call(client, federation.ecs.name, struct{}{}, &es)
	disabled := connect(nil)
	wantTools(disabled, false, false)
	deny(disabled, federation.ecs.name)
}
