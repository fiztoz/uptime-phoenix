package mcp

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/labstack/echo/v4"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/auth"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/extensiongateway"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/http/middleware"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

// Schemas captured from the signed ECS 381dba1 fixture via the SDK, not inferred
// from the Phoenix projection. Changing them during discovery must fail closed.
const ecsInputFixture = `{"additionalProperties":false,"type":"object"}`
const ecsOutputFixture = `{"additionalProperties":false,"properties":{"activity_window_seconds":{"type":"integer"},"at_quota_buckets":{"type":"integer"},"bucket_count":{"type":"integer"},"confirmed_over_buckets":{"type":"integer"},"hot_buckets":{"type":"integer"},"inventory_error":{"type":"string"},"inventory_ok":{"type":"boolean"},"last_error":{"type":"string"},"namespace":{"type":"string"},"namespace_at_quota":{"type":"boolean"},"namespace_block_size":{"type":["null","integer"]},"namespace_confirmed_over":{"type":"boolean"},"namespace_default_block_size":{"type":["null","integer"]},"namespace_metering_age_seconds":{"type":["null","integer"]},"namespace_notification_size":{"type":["null","integer"]},"namespace_objects":{"type":"integer"},"namespace_quota_bytes":{"type":["null","integer"]},"namespace_uptodate_till":{"type":["null","string"]},"namespace_used_bytes":{"type":"integer"},"namespace_used_percent":{"type":["null","number"]},"poll_ok":{"type":"boolean"},"polled_at":{"type":"string"},"stale_after_seconds":{"type":"integer"},"stale_buckets":{"type":"integer"}},"required":["namespace","polled_at","poll_ok","last_error","inventory_ok","inventory_error","namespace_used_bytes","namespace_objects","namespace_uptodate_till","namespace_metering_age_seconds","namespace_quota_bytes","namespace_used_percent","namespace_default_block_size","namespace_block_size","namespace_notification_size","namespace_at_quota","namespace_confirmed_over","stale_after_seconds","activity_window_seconds","hot_buckets","bucket_count","at_quota_buckets","confirmed_over_buckets","stale_buckets"],"type":"object"}`

type ecsRoundTrip func(*http.Request) (*http.Response, error)

func (f ecsRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestECSFederationProjectionMissingEvidence(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	cold := []byte(`{"polled_at":"0001-01-01T00:00:00Z","poll_ok":false,"inventory_ok":false,"stale_after_seconds":60,"namespace_used_bytes":0,"namespace_quota_bytes":null,"bucket_count":0,"at_quota_buckets":0,"stale_buckets":0}`)
	view, err := projectECSSummary(cold, "storage", "fixture", now)
	if err != nil || view.Complete || view.ObservedAt != nil || view.MeteredAt != nil || view.UsedBytes != nil || view.BucketCount != nil {
		t.Fatal("cold start presented missing data as observations")
	}
	stale := []byte(`{"polled_at":"2026-12-13T12:00:00Z","poll_ok":true,"inventory_ok":true,"stale_after_seconds":60,"namespace_uptodate_till":"2026-12-13T11:55:00Z","namespace_used_bytes":0,"namespace_quota_bytes":null,"bucket_count":0,"at_quota_buckets":0,"stale_buckets":0}`)
	view, err = projectECSSummary(stale, "storage", "fixture", now)
	if err != nil || view.Complete || view.ObservedAt == nil || view.MeteredAt == nil || view.UsedBytes == nil || *view.UsedBytes != 0 || view.BucketCount == nil {
		t.Fatal("a recent poll did not preserve stale but measured usage")
	}
}

func TestExtensionFederationMCP(t *testing.T) {
	ctx := t.Context()
	repos, access := newFederationTestRepository(t)
	users, keys := repos.UserRepo, repos.APIKeyRepo
	access.SetExtensionCatalog([]string{"storage", "queue"})
	fixtureKey := strings.Repeat("f", 32)
	authSvc := services.NewAuthService(users, keys, auth.NewJWTAuthenticator(fixtureKey, 24, users), auth.NewTOTPProvider("Phoenix"))
	admin, err := authSvc.CreateUser(ctx, "federation-admin", "ExamplePassword", true, true, "UTC", services.UserCapabilities{})
	if err != nil {
		t.Fatal(err)
	}
	member, err := authSvc.CreateUser(ctx, "federation-reader", "ExamplePassword", true, false, "UTC", services.UserCapabilities{CanCreateAPIKeys: true})
	if err != nil {
		t.Fatal(err)
	}
	investigation, visible, hidden := seedFederationInvestigation(t, repos, access, admin.ID, member.ID)
	grant := func(grants ...domain.ExtensionGrant) {
		t.Helper()
		if err := access.ReplaceExtensionAccess(ctx, admin.ID, member.ID, grants); err != nil {
			t.Fatal(err)
		}
	}
	grant(domain.ExtensionGrant{ExtensionID: "storage", Level: domain.ExtensionWrite}, domain.ExtensionGrant{ExtensionID: "queue", Level: domain.ExtensionWrite})
	mint := func(scopes ...string) (string, *domain.APIKey) {
		t.Helper()
		raw, key, err := authSvc.CreateAPIKey(ctx, member.ID, "fixture", scopes, new(time.Now().Add(time.Hour)))
		if err != nil {
			t.Fatal(err)
		}
		return raw, key
	}
	rawKey, key := mint("mcp:read", "ext:storage")
	both, bothKey := mint("mcp:read", "ext:storage", "ext:queue")
	unscoped, _ := mint("mcp:read")
	var mode atomic.Int32
	var calls, kafkaCalls, requests atomic.Int32
	const (
		safe int32 = iota
		drift
		unavailable
		oversized
		revokeWhileListing
		revokeWhileCallingKafka
		revokeKeyWhileCallingECS
	)
	observed := time.Now().UTC().Add(-time.Second).Format(time.RFC3339)
	transport := ecsRoundTrip(func(req *http.Request) (*http.Response, error) {
		requests.Add(1)
		id, tool, shape, unreviewed := "storage", ecsSummaryTool, ecsOutputFixture, "ecs_unreviewed_tool"
		isKafka := req.URL.Host == "queue.fixture.svc:8080"
		if isKafka {
			id, tool, shape, unreviewed = "queue", kafkaSummaryTool, kafkaOutputFixture, "kafka_set_threshold"
		}
		if req.URL.String() != "http://"+id+".fixture.svc:8080/"+id+"/mcp" || req.Header.Get("Authorization") != "" || req.Header.Get("X-API-Key") != "" || req.Header.Get("Cookie") != "" || req.Header.Get("X-Request-ID") == "" {
			t.Error("request escaped the registered transport boundary")
		}
		var signed jwt.MapClaims
		_, err := jwt.ParseWithClaims(req.Header.Get("X-Phoenix-Identity"), &signed, func(*jwt.Token) (any, error) {
			return []byte(fixtureKey), nil
		}, jwt.WithValidMethods([]string{"HS256"}), jwt.WithIssuer("uptime-phoenix"), jwt.WithAudience(id), jwt.WithExpirationRequired())
		if err != nil || signed["scope"] != "read" || signed["kind"] != "api_key" || signed["sub"] != strconv.FormatInt(member.ID, 10) {
			t.Error("missing signed read-only owner identity")
			return nil, errors.New("identity rejected")
		}
		defer func() { _ = req.Body.Close() }()
		if !isKafka && mode.Load() == unavailable {
			return nil, errors.New("unavailable fixture")
		}
		var message struct {
			Method string          `json:"method"`
			ID     json.RawMessage `json:"id"`
			Params struct {
				Name string `json:"name"`
			} `json:"params"`
		}
		if err := json.NewDecoder(req.Body).Decode(&message); err != nil {
			return nil, err
		}
		response := func(code int, body string) (*http.Response, error) {
			return &http.Response{StatusCode: code, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), ContentLength: -1, Request: req}, nil
		}
		if !isKafka && mode.Load() == oversized {
			return response(http.StatusOK, strings.Repeat(" ", (128<<10)+1))
		}
		var result any
		switch message.Method {
		case "initialize":
			result = map[string]any{"protocolVersion": "2025-11-25", "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]any{"name": "ecs-fixture", "version": "1"}}
		case "notifications/initialized":
			return response(http.StatusAccepted, "")
		case "tools/list":
			if !isKafka && mode.Load() == drift {
				shape = ecsInputFixture
			}
			if !isKafka && mode.Load() == revokeWhileListing {
				if err := keys.Delete(ctx, key.ID); err != nil {
					t.Error(err)
				}
			}
			result = &sdk.ListToolsResult{Tools: []*sdk.Tool{
				{Name: tool, InputSchema: json.RawMessage(ecsInputFixture), OutputSchema: json.RawMessage(shape), Annotations: &sdk.ToolAnnotations{ReadOnlyHint: true}},
				{Name: unreviewed, InputSchema: json.RawMessage(ecsInputFixture), Annotations: &sdk.ToolAnnotations{ReadOnlyHint: true}},
			}}
		case "tools/call":
			if message.Params.Name != tool {
				t.Error("called a non-allowlisted tool")
			}
			var data map[string]any
			if isKafka {
				kafkaCalls.Add(1)
				if mode.Load() == revokeWhileCallingKafka {
					if err := access.ReplaceExtensionAccess(req.Context(), admin.ID, member.ID, []domain.ExtensionGrant{{ExtensionID: "storage", Level: domain.ExtensionRead}}); err != nil {
						t.Error(err)
					}
				}
				data = map[string]any{"stale_after_seconds": 60, "clusters": []map[string]any{{
					"cluster": "private kafka inventory", "cluster_id": "private identifier", "last_error": "untrusted error string",
					"poll_ok": true, "size_incomplete": false, "metadata_unavailable": false, "polled_at": observed, "total_bytes": int64(9007199254740993), "topics": 6,
				}}}
			} else {
				calls.Add(1)
				if mode.Load() == revokeKeyWhileCallingECS {
					if err := authSvc.RevokeAPIKey(req.Context(), member.ID, bothKey.ID); err != nil {
						t.Error(err)
					}
				}
				data = map[string]any{
					"namespace": "private namespace", "last_error": "untrusted error string", "poll_ok": true, "inventory_ok": true,
					"polled_at": observed, "namespace_uptodate_till": observed, "stale_after_seconds": 60,
					"namespace_used_bytes": int64(9007199254740993), "namespace_quota_bytes": int64(9999999999999999), "bucket_count": 4, "at_quota_buckets": 1, "stale_buckets": 0,
				}
			}
			result = &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: "untrusted content block"}}, StructuredContent: data}
		default:
			t.Error("unexpected downstream method", message.Method)
			return nil, errors.New("method rejected")
		}
		data, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": message.ID, "result": result})
		if err != nil {
			return nil, err
		}
		return response(http.StatusOK, string(data))
	})
	proxy, err := extensiongateway.New("storage", "/storage", extensiongateway.Config{Service: "storage", Namespace: "fixture", Port: 8080, MCPPath: "/mcp"}, fixtureKey, transport)
	if err != nil {
		t.Fatal(err)
	}
	kafkaProxy, err := extensiongateway.New("queue", "/queue", extensiongateway.Config{Service: "queue", Namespace: "fixture", Port: 8080, MCPPath: "/mcp"}, fixtureKey, transport)
	if err != nil {
		t.Fatal(err)
	}
	ecs := FederationTarget{ID: "storage", Gateway: proxy}
	kafka := FederationTarget{ID: "queue", Gateway: kafkaProxy}
	if NewFederation(ecs, ecs) != nil {
		t.Fatal("ambiguous target enabled federation")
	}
	federated := NewFederation(ecs, kafka)
	route := func(f *Federation) *httptest.Server {
		e := echo.New()
		e.POST("/api/mcp", NewHandler(&Reads{Access: access, Federation: f, Investigation: investigation, CatalogReads: CatalogReads{Auth: authSvc}}), middleware.SessionOrAPIKey(authSvc, keys, "mcp"))
		srv := httptest.NewServer(e)
		t.Cleanup(srv.Close)
		return srv
	}
	connect := func(srv *httptest.Server, header, credential string) *sdk.ClientSession {
		t.Helper()
		s, err := sdk.NewClient(&sdk.Implementation{Name: "fixture", Version: "1"}, nil).Connect(ctx, &sdk.StreamableClientTransport{
			Endpoint: srv.URL + "/api/mcp", DisableStandaloneSSE: true, MaxRetries: -1,
			HTTPClient: &http.Client{Transport: ecsRoundTrip(func(req *http.Request) (*http.Response, error) {
				req = req.Clone(req.Context())
				req.Header.Set(header, credential)
				return http.DefaultTransport.RoundTrip(req)
			})},
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		return s
	}
	wantTools := func(s *sdk.ClientSession, wantECS, wantKafka bool) {
		t.Helper()
		list, err := s.ListTools(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		var ecs, kafka, core bool
		for _, tool := range list.Tools {
			ecs = ecs || tool.Name == federated.ecs.name
			kafka = kafka || tool.Name == federated.kafka.name
			core = core || tool.Name == "phoenix_whoami"
			if strings.HasSuffix(tool.Name, "ecs_unreviewed_tool") || strings.HasSuffix(tool.Name, "kafka_set_threshold") {
				t.Fatal("unreviewed tool disclosed")
			}
		}
		if ecs != wantECS || kafka != wantKafka || !core {
			t.Fatalf("ECS present=%v want=%v; Kafka present=%v want=%v; core present=%v", ecs, wantECS, kafka, wantKafka, core)
		}
	}
	srv := route(federated)
	caller := connect(srv, "X-API-Key", rawKey)
	bothCaller := connect(srv, "X-API-Key", both)
	wantTools(connect(route(nil), "X-API-Key", both), false, false)
	wantTools(connect(route(NewFederation(ecs, FederationTarget{})), "X-API-Key", both), true, false)
	wantTools(connect(srv, "X-API-Key", unscoped), false, false)
	session, err := authSvc.Login(ctx, member.Username, "ExamplePassword")
	if err != nil {
		t.Fatal(err)
	}
	wantTools(connect(srv, "Authorization", "Bearer "+session), false, false)
	wantTools(caller, true, false)
	wantTools(bothCaller, true, true)
	if res, err := caller.CallTool(ctx, &sdk.CallToolParams{Name: federated.kafka.name, Arguments: struct{}{}}); (err == nil && !res.IsError) || kafkaCalls.Load() != 0 {
		t.Fatal("Kafka invoked without a matching key scope")
	}
	if res, err := bothCaller.CallTool(ctx, &sdk.CallToolParams{Name: "ext__queue__kafka_set_threshold", Arguments: struct{}{}}); (err == nil && !res.IsError) || kafkaCalls.Load() != 0 {
		t.Fatal("unreviewed Kafka mutation was dispatched")
	}
	res, err := bothCaller.CallTool(ctx, &sdk.CallToolParams{Name: federated.kafka.name, Arguments: struct{}{}})
	if err != nil || res.IsError {
		t.Fatalf("approved Kafka call failed: %v", err)
	}
	data, err := json.Marshal(res)
	if err != nil || !strings.Contains(string(data), `"total_bytes":9007199254740993`) || !strings.Contains(string(data), `"topics":6`) || strings.Contains(string(data), "untrusted") || strings.Contains(string(data), "private") || kafkaCalls.Load() != 1 {
		t.Fatal("invalid Kafka projection, data escaped or bytes lost precision")
	}
	res, err = caller.CallTool(ctx, &sdk.CallToolParams{Name: federated.ecs.name, Arguments: struct{}{}})
	if err != nil || res.IsError {
		t.Fatalf("approved call failed: %v", err)
	}
	data, err = json.Marshal(res)
	if err != nil || !strings.Contains(string(data), `"used_bytes":9007199254740993`) || !strings.Contains(string(data), `"complete":true`) || strings.Contains(string(data), "untrusted") || strings.Contains(string(data), "private namespace") || calls.Load() != 1 {
		t.Fatal("invalid projection, data escaped or bytes lost precision")
	}
	denyCached := func() {
		t.Helper()
		res, err := caller.CallTool(ctx, &sdk.CallToolParams{Name: federated.ecs.name, Arguments: struct{}{}})
		if (err == nil && !res.IsError) || calls.Load() != 1 {
			t.Fatal("cached invocation was dispatched")
		}
	}
	for _, failure := range []int32{drift, unavailable, oversized} {
		mode.Store(failure)
		wantTools(bothCaller, false, true)
		denyCached()
	}
	mode.Store(safe)
	grant()
	wantTools(bothCaller, false, false)
	denyCached()
	if res, err := bothCaller.CallTool(ctx, &sdk.CallToolParams{Name: federated.kafka.name, Arguments: struct{}{}}); (err == nil && !res.IsError) || kafkaCalls.Load() != 1 {
		t.Fatal("cached Kafka invocation worked after grant revocation")
	}
	grant(domain.ExtensionGrant{ExtensionID: "*", Level: domain.ExtensionRead})
	wantTools(bothCaller, true, true)
	mode.Store(revokeWhileListing)
	denyCached()
	mode.Store(safe)

	checkContext := func(id int64, extensionIDs []string, wantError bool) *sdk.CallToolResult {
		t.Helper()
		res, err := bothCaller.CallTool(ctx, &sdk.CallToolParams{Name: investigationContextTool,
			Arguments: map[string]any{"monitor_id": id, "extension_ids": extensionIDs}})
		if err != nil || res.IsError != wantError {
			t.Fatalf("unexpected combined investigation result: %v", err)
		}
		return res
	}
	initial := requests.Load()
	checkContext(hidden, []string{"storage", "queue"}, true)
	checkContext(visible, []string{"storage", "storage"}, true)
	checkContext(visible, []string{"storage", "unregistered"}, true)
	grant(domain.ExtensionGrant{ExtensionID: "storage", Level: domain.ExtensionRead})
	checkContext(visible, []string{"storage", "queue"}, true)
	if requests.Load() != initial {
		t.Fatal("unavailable or unauthorized selection dispatched a receiver request")
	}
	grant(domain.ExtensionGrant{ExtensionID: "*", Level: domain.ExtensionRead})
	mode.Store(unavailable)
	res = checkContext(visible, []string{"queue", "storage"}, false)
	data, err = json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	var combined investigationContextView
	if err := json.Unmarshal(data, &combined); err != nil {
		t.Fatal(err)
	}
	if combined.Monitor == nil || combined.Monitor.MonitorID != visible || len(combined.Monitor.Observations) != 1 || len(combined.Extensions) != 2 {
		t.Fatal("combined read lost monitor evidence or a source")
	}
	if a, b := combined.Extensions[0], combined.Extensions[1]; a.ExtensionID != "queue" || a.Status != "available" || a.Kafka == nil || b.ExtensionID != "storage" || b.Status != "unavailable" || b.ECS != nil {
		t.Fatal("combined read reordered sources or fabricated unavailable evidence")
	}
	mode.Store(revokeWhileCallingKafka)
	beforeRevocation := kafkaCalls.Load()
	checkContext(visible, []string{"queue"}, true)
	if kafkaCalls.Load() != beforeRevocation+1 {
		t.Fatal("expected revocation after dispatch but before returning evidence")
	}

	// The receiver returns valid data after removing access inside tools/call.
	// A refusal before dispatch or an unrelated transport error is not a pass.
	wantRevoked := func(name string, counter *atomic.Int32) {
		t.Helper()
		before := counter.Load()
		result, err := bothCaller.CallTool(ctx, &sdk.CallToolParams{Name: name, Arguments: struct{}{}})
		if err != nil || counter.Load() != before+1 {
			t.Fatalf("%s: expected one completed downstream call, got %d (err=%v)", name, counter.Load()-before, err)
		}
		if !result.IsError || result.StructuredContent != nil || len(result.Content) != 1 {
			t.Errorf("%s: expected only a denial after in-flight revocation; isError=%v structured=%v contentCount=%d", name, result.IsError, result.StructuredContent != nil, len(result.Content))
			return
		}
		text, ok := result.Content[0].(*sdk.TextContent)
		if !ok || text.Text != errDenied.Error() {
			t.Errorf("%s: expected permission denied without receiver content", name)
		}
	}
	grant(domain.ExtensionGrant{ExtensionID: "*", Level: domain.ExtensionRead})
	mode.Store(revokeWhileCallingKafka)
	wantRevoked(federated.kafka.name, &kafkaCalls)
	wantTools(bothCaller, true, false)
	mode.Store(revokeKeyWhileCallingECS)
	wantRevoked(federated.ecs.name, &calls)
}
