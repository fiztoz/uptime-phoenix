package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/labstack/echo/v4"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/http/handlers"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository/memory"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

// oauthRecheck is what the caller's Recheck returns; it can change mid-test.
type oauthRecheck struct{ err atomic.Pointer[error] }

func (o *oauthRecheck) set(err error) { o.err.Store(&err) }

func (o *oauthRecheck) check(context.Context) error {
	if p := o.err.Load(); p != nil {
		return *p
	}
	return nil
}

// TestOAuthPrincipalIsReadOnly pins the consent page's promises for an admin
// owner: read what the account can see, but no admin tools, admin-only reads,
// extensions or key-only surfaces, and nothing released after the token loses
// its grant mid-request.
func TestOAuthPrincipalIsReadOnly(t *testing.T) {
	ctx := t.Context()
	users := memory.NewUserRepo()
	admin := &domain.User{Username: "owner", Active: true, IsAdmin: true}
	if err := users.Create(ctx, admin); err != nil {
		t.Fatal(err)
	}
	access := services.NewAccessService(users, memory.NewUserPermissionRepo(), nil, nil)
	extensions := handlers.NewExtensionHandlers(`[{"id":"reports","title":"Reports","path":"/reports"}]`, access)
	reads := &Reads{Access: access, CatalogReads: CatalogReads{Auth: services.NewAuthService(users, nil, nil, nil), Extensions: extensions}}
	recheck := &oauthRecheck{}
	ran := atomic.Int32{}
	kind := "oauth"

	e := echo.New()
	e.POST("/api/mcp", NewHandler(reads), func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			switch kind {
			case "oauth":
				c.Set(handlers.ContextMCPOAuthKey, handlers.MCPOAuthCaller{
					MCPOAuthPrincipal: services.MCPOAuthPrincipal{UserID: admin.ID, GrantID: 9, ClientID: "desktop", Scope: "mcp:read"},
					Recheck: func(ctx context.Context) error {
						ran.Add(1)
						return recheck.check(ctx)
					},
				})
			case "mixed":
				c.Set(handlers.ContextMCPOAuthKey, handlers.MCPOAuthCaller{MCPOAuthPrincipal: services.MCPOAuthPrincipal{UserID: admin.ID}, Recheck: recheck.check})
				c.Set(handlers.ContextUserIDKey, admin.ID)
			case "admin key":
				c.Set(handlers.ContextUserIDKey, admin.ID)
				c.Set(handlers.ContextAPIKeyKey, domain.APIKeyPrincipal{ID: 4, Scopes: []string{"mcp", "ext:reports:read"}})
			}
			return next(c)
		}
	})
	ts := httptest.NewServer(e)
	t.Cleanup(ts.Close)

	connect := func(t *testing.T) *sdk.ClientSession {
		t.Helper()
		c := sdk.NewClient(&sdk.Implementation{Name: "test", Version: "1"}, nil)
		s, err := c.Connect(ctx, &sdk.StreamableClientTransport{Endpoint: ts.URL + "/api/mcp", MaxRetries: -1}, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		return s
	}
	tools := func(t *testing.T) []string {
		t.Helper()
		list, err := connect(t).ListTools(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		names := make([]string, 0, len(list.Tools))
		for _, tool := range list.Tools {
			names = append(names, tool.Name)
		}
		return names
	}

	// The same admin's full-scope key shows what OAuth must not inherit.
	kind = "admin key"
	keyTools := tools(t)
	kind = "oauth"
	oauthTools := tools(t)
	for _, name := range []string{"phoenix_ack_alert", "phoenix_pause_monitor", "phoenix_create_maintenance",
		"phoenix_set_extension_access", "phoenix_list_extensions", "phoenix_list_incidents"} {
		if !slices.Contains(keyTools, name) {
			t.Fatalf("fixture: admin key lacks %s, so its absence for OAuth proves nothing", name)
		}
		if slices.Contains(oauthTools, name) {
			t.Fatalf("OAuth exposed %s", name)
		}
	}
	for _, name := range []string{"phoenix_whoami", "phoenix_list_monitors", "phoenix_list_maintenance"} {
		if !slices.Contains(oauthTools, name) {
			t.Fatalf("OAuth lacks read tool %s: %v", name, oauthTools)
		}
	}

	var who whoAmI
	result, err := connect(t).CallTool(ctx, &sdk.CallToolParams{Name: "phoenix_whoami", Arguments: map[string]any{}})
	if err != nil || result.IsError {
		t.Fatal(err, result)
	}
	raw, _ := json.Marshal(result.StructuredContent)
	if err := json.Unmarshal(raw, &who); err != nil {
		t.Fatal(err)
	}
	if who.UserID != admin.ID || who.Kind != "oauth" || who.ClientID != "desktop" || !slices.Equal(who.Scopes, []string{"mcp:read"}) ||
		len(who.OwnerLevels) != 0 || len(who.EffectiveLevels) != 0 {
		t.Fatalf("OAuth identity: %+v", who)
	}

	// Raw JSON-RPC, so a refused response can be read whole.
	call := func(t *testing.T) (*http.Response, []byte) {
		t.Helper()
		body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"phoenix_whoami","arguments":{}}}`
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+"/api/mcp", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("MCP-Protocol-Version", "2025-06-18")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = res.Body.Close() }()
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(res.Body)
		return res, buf.Bytes()
	}
	before := ran.Load()
	res, body := call(t)
	if res.StatusCode != http.StatusOK || !bytes.Contains(body, []byte(`"username":"owner"`)) || ran.Load() != before+1 {
		t.Fatalf("current token: status %d, rechecks %d, body %s", res.StatusCode, ran.Load()-before, body)
	}
	// Revoked or refreshed while the tool ran: the tool's answer stays held.
	recheck.set(services.ErrMCPOAuthGrant)
	res, body = call(t)
	if res.StatusCode != http.StatusUnauthorized || bytes.Contains(body, []byte("owner")) || !bytes.Contains(body, []byte("invalid_token")) {
		t.Fatalf("superseded token: status %d, body %s", res.StatusCode, body)
	}
	recheck.set(errors.New("database down"))
	if res, body := call(t); res.StatusCode != http.StatusServiceUnavailable || bytes.Contains(body, []byte("owner")) {
		t.Fatalf("unverifiable token: status %d, body %s", res.StatusCode, body)
	}
	recheck.set(nil)
	// A request claiming two principal kinds is refused outright.
	kind = "mixed"
	if res, body := call(t); res.StatusCode != http.StatusUnauthorized || bytes.Contains(body, []byte("owner")) {
		t.Fatalf("mixed principal: status %d, body %s", res.StatusCode, body)
	}
}
