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
	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository/memory"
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

func TestECSFederationMCP(t *testing.T) {
	ctx := t.Context()
	users, keys := memory.NewUserRepo(), memory.NewAPIKeyRepo()
	access := services.NewAccessService(users, memory.NewUserPermissionRepo(), nil, nil)
	access.SetExtensionCatalog([]string{"storage"})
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
	grant := func(grants ...domain.ExtensionGrant) {
		t.Helper()
		if err := access.ReplaceExtensionAccess(ctx, admin.ID, member.ID, grants); err != nil {
			t.Fatal(err)
		}
	}
	grant(domain.ExtensionGrant{ExtensionID: "storage", Level: domain.ExtensionWrite})
	mint := func(scopes ...string) (string, *domain.APIKey) {
		t.Helper()
		raw, key, err := authSvc.CreateAPIKey(ctx, member.ID, "fixture", scopes, new(time.Now().Add(time.Hour)))
		if err != nil {
			t.Fatal(err)
		}
		return raw, key
	}
	rawKey, key := mint("mcp:read", "ext:storage")
	unscoped, _ := mint("mcp:read")
	var mode atomic.Int32
	var calls atomic.Int32
	const (
		safe int32 = iota
		drift
		unavailable
		oversized
		revokeWhileListing
	)
	observed := time.Now().UTC().Add(-time.Second).Format(time.RFC3339)
	transport := ecsRoundTrip(func(req *http.Request) (*http.Response, error) {
		if req.URL.String() != "http://storage.fixture.svc:8080/storage/mcp" || req.Header.Get("Authorization") != "" || req.Header.Get("X-API-Key") != "" || req.Header.Get("Cookie") != "" || req.Header.Get("X-Request-ID") == "" {
			t.Error("request escaped the registered transport boundary")
		}
		var signed jwt.MapClaims
		_, err := jwt.ParseWithClaims(req.Header.Get("X-Phoenix-Identity"), &signed, func(*jwt.Token) (any, error) {
			return []byte(fixtureKey), nil
		}, jwt.WithValidMethods([]string{"HS256"}), jwt.WithIssuer("uptime-phoenix"), jwt.WithAudience("storage"), jwt.WithExpirationRequired())
		if err != nil || signed["scope"] != "read" || signed["kind"] != "api_key" || signed["sub"] != strconv.FormatInt(member.ID, 10) {
			t.Error("missing signed read-only owner identity")
			return nil, errors.New("identity rejected")
		}
		defer func() { _ = req.Body.Close() }()
		if mode.Load() == unavailable {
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
		if mode.Load() == oversized {
			return response(http.StatusOK, strings.Repeat(" ", (128<<10)+1))
		}
		var result any
		switch message.Method {
		case "initialize":
			result = map[string]any{"protocolVersion": "2025-11-25", "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]any{"name": "ecs-fixture", "version": "1"}}
		case "notifications/initialized":
			return response(http.StatusAccepted, "")
		case "tools/list":
			shape := json.RawMessage(ecsOutputFixture)
			if mode.Load() == drift {
				shape = json.RawMessage(ecsInputFixture)
			}
			if mode.Load() == revokeWhileListing {
				if err := keys.Delete(ctx, key.ID); err != nil {
					t.Error(err)
				}
			}
			result = &sdk.ListToolsResult{Tools: []*sdk.Tool{
				{Name: ecsSummaryTool, InputSchema: json.RawMessage(ecsInputFixture), OutputSchema: shape, Annotations: &sdk.ToolAnnotations{ReadOnlyHint: true}},
				{Name: "ecs_unreviewed_tool", InputSchema: json.RawMessage(ecsInputFixture), Annotations: &sdk.ToolAnnotations{ReadOnlyHint: true}},
			}}
		case "tools/call":
			calls.Add(1)
			if message.Params.Name != ecsSummaryTool {
				t.Error("called a non-allowlisted tool")
			}
			result = &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: "untrusted content block"}}, StructuredContent: map[string]any{
				"namespace": "private namespace", "last_error": "untrusted error string", "poll_ok": true, "inventory_ok": true,
				"polled_at": observed, "namespace_uptodate_till": observed, "stale_after_seconds": 60,
				"namespace_used_bytes": int64(9007199254740993), "namespace_quota_bytes": int64(9999999999999999), "bucket_count": 4, "at_quota_buckets": 1, "stale_buckets": 0,
			}}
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
	federated := NewECSFederation("storage", proxy)
	route := func(f *ECSFederation) *httptest.Server {
		e := echo.New()
		e.POST("/api/mcp", NewHandler(&Reads{Access: access, ECSFederation: f, CatalogReads: CatalogReads{Auth: authSvc}}), middleware.SessionOrAPIKey(authSvc, keys, "mcp"))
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
	wantTools := func(s *sdk.ClientSession, want bool) {
		t.Helper()
		list, err := s.ListTools(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		var found, core bool
		for _, tool := range list.Tools {
			found = found || tool.Name == federated.name
			core = core || tool.Name == "phoenix_whoami"
			if tool.Name == "ecs_unreviewed_tool" || strings.HasSuffix(tool.Name, "__ecs_unreviewed_tool") {
				t.Fatal("unreviewed tool disclosed")
			}
		}
		if found != want || !core {
			t.Fatalf("federated tool present=%v want=%v; core present=%v", found, want, core)
		}
	}
	srv := route(federated)
	caller := connect(srv, "X-API-Key", rawKey)
	wantTools(connect(route(nil), "X-API-Key", rawKey), false)
	wantTools(connect(srv, "X-API-Key", unscoped), false)
	session, err := authSvc.Login(ctx, member.Username, "ExamplePassword")
	if err != nil {
		t.Fatal(err)
	}
	wantTools(connect(srv, "Authorization", "Bearer "+session), false)
	wantTools(caller, true)
	res, err := caller.CallTool(ctx, &sdk.CallToolParams{Name: federated.name, Arguments: struct{}{}})
	if err != nil || res.IsError {
		t.Fatalf("approved call failed: %v", err)
	}
	data, err := json.Marshal(res)
	if err != nil || !strings.Contains(string(data), `"used_bytes":9007199254740993`) || !strings.Contains(string(data), `"complete":true`) || strings.Contains(string(data), "untrusted") || strings.Contains(string(data), "private namespace") || calls.Load() != 1 {
		t.Fatal("invalid projection, data escaped or bytes lost precision")
	}
	denyCached := func() {
		t.Helper()
		res, err := caller.CallTool(ctx, &sdk.CallToolParams{Name: federated.name, Arguments: struct{}{}})
		if (err == nil && !res.IsError) || calls.Load() != 1 {
			t.Fatal("cached invocation was dispatched")
		}
	}
	for _, failure := range []int32{drift, unavailable, oversized} {
		mode.Store(failure)
		wantTools(caller, false)
		denyCached()
	}
	mode.Store(safe)
	grant()
	wantTools(caller, false)
	denyCached()
	grant(domain.ExtensionGrant{ExtensionID: "*", Level: domain.ExtensionRead})
	wantTools(caller, true)
	mode.Store(revokeWhileListing)
	denyCached()
}
