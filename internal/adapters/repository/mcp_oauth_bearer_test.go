package repository_test

import (
	"bytes"
	"embed"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/uptrace/bun"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/auth"
	httppkg "github.com/fiztoz/uptime-phoenix/internal/adapters/http"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/http/handlers"
	phoenixmcp "github.com/fiztoz/uptime-phoenix/internal/adapters/mcp"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository/mariadb"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository/sqlite"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

// TestMCPOAuthBearerContract drives /api/mcp through the production router on
// two replicas, each with its own database handle, so every effect a replica
// observes was committed by the other replica or by the token service.
func TestMCPOAuthBearerContract(t *testing.T) {
	for _, engine := range []string{"sqlite", "mariadb"} {
		t.Run(engine, func(t *testing.T) { verifyMCPOAuthBearer(t, newTOTPReplayFixture(t, engine)) })
	}
}

func bearerRepos(engine string, db *bun.DB) (repositorySet, ports.APIKeyRepository) {
	if engine == "mariadb" {
		r := mariadb.NewRepository(db)
		return mariadbRepositorySet(r), r.APIKeyRepo
	}
	r := sqlite.NewRepository(db)
	return sqliteRepositorySet(r), r.APIKeyRepo
}

func verifyMCPOAuthBearer(t *testing.T, f totpReplayFixture) {
	ctx := t.Context()
	policy, binding, exchange := oauthContractPolicy(t)
	installation := strings.Repeat("bearer-test-", 4)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}

	// Fixture data, written through its own handle.
	repos, _ := bearerRepos(f.engine, f.open(t))
	setupAuth := services.NewAuthService(repos.users, nil, auth.NewJWTAuthenticator(installation, 1, repos.users), nil)
	owner, err := setupAuth.CreateUser(ctx, "bearer-owner", "SafePassword1", true, false, "UTC", services.UserCapabilities{CanCreateAPIKeys: true})
	must(err)
	admin, err := setupAuth.CreateUser(ctx, "bearer-admin", "SafePassword1", true, true, "UTC", services.UserCapabilities{})
	must(err)
	visible := createMonitor(t, ctx, repos, admin.ID, "bearer-visible")
	hidden := createMonitor(t, ctx, repos, admin.ID, "bearer-hidden")
	must(repos.userPermissions.Grant(ctx, &domain.UserPermission{UserID: owner.ID, MonitorID: &visible.ID}))

	replica := func() (string, *services.MCPOAuthAccess, *services.AuthService) {
		t.Helper()
		db := f.open(t)
		repos, keys := bearerRepos(f.engine, db)
		authSvc := services.NewAuthService(repos.users, keys, auth.NewJWTAuthenticator(installation, 1, repos.users), nil)
		access := services.NewAccessService(repos.users, repos.userPermissions, repos.monitorGroups, repos.monitors)
		oauth := services.NewMCPOAuthAccess(policy, repository.NewMCPOAuthStore(db))
		ext := handlers.NewExtensionHandlers("[]", access)
		reads := &phoenixmcp.Reads{Access: access, Monitors: services.NewMonitorService(repos.monitors, nil),
			Stats:        services.NewMonitorStatsService(repos.heartbeats, repos.monitors, nil, services.NewAggregateService(repos.heartbeats, repos.monitors, nil)),
			CatalogReads: phoenixmcp.CatalogReads{Auth: authSvc, Extensions: ext}}
		router := httppkg.NewRouter(handlers.NewHealthHandlers(func() bool { return true }), handlers.NewAuthHandlers(authSvc), nil, nil, nil,
			nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, ext, authSvc, access, keys, nil, embed.FS{},
			httppkg.RouterOptions{MCP: phoenixmcp.NewHandler(reads), MCPOAuth: oauth}, nil, "")
		ts := httptest.NewServer(router)
		t.Cleanup(ts.Close)
		return ts.URL, oauth, authSvc
	}
	a, aOAuth, aAuth := replica()
	b, _, _ := replica()
	codes := services.NewMCPOAuthCodes(policy, repository.NewMCPOAuthStore(f.open(t)))
	grant := func() services.MCPOAuthTokens {
		t.Helper()
		code, err := codes.IssueAfterConsent(ctx, owner.ID, binding)
		must(err)
		tokens, err := codes.Exchange(ctx, code, exchange)
		must(err)
		return tokens
	}

	// call is raw JSON-RPC, so refusals can be read whole: status, challenge, body.
	call := func(t *testing.T, base, authorization, tool string, args map[string]any) (int, string, []byte) {
		t.Helper()
		params, _ := json.Marshal(map[string]any{"name": tool, "arguments": args})
		body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":` + string(params) + `}`
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, base+"/api/mcp", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("MCP-Protocol-Version", "2025-06-18")
		if authorization != "" {
			req.Header.Set("Authorization", authorization)
		}
		res, err := http.DefaultClient.Do(req)
		must(err)
		defer func() { _ = res.Body.Close() }()
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(res.Body)
		return res.StatusCode, res.Header.Get("WWW-Authenticate"), buf.Bytes()
	}
	monitorIDs := func(t *testing.T, base, authorization string) []int64 {
		t.Helper()
		status, _, body := call(t, base, authorization, "phoenix_list_monitors", map[string]any{})
		var out struct {
			Result struct {
				StructuredContent struct {
					Monitors []struct {
						ID int64 `json:"id"`
					} `json:"monitors"`
				} `json:"structuredContent"`
				IsError bool `json:"isError"`
			} `json:"result"`
		}
		if status != http.StatusOK || json.Unmarshal(body, &out) != nil || out.Result.IsError {
			t.Fatalf("list monitors: status %d, body %s", status, body)
		}
		ids := make([]int64, 0, len(out.Result.StructuredContent.Monitors))
		for _, m := range out.Result.StructuredContent.Monitors {
			ids = append(ids, m.ID)
		}
		return ids
	}
	const invalidToken = `Bearer resource_metadata="https://phoenix.example/.well-known/oauth-protected-resource/api/mcp", scope="mcp:read", error="invalid_token"`
	refused := func(t *testing.T, base, authorization string) {
		t.Helper()
		status, challenge, body := call(t, base, authorization, "phoenix_list_monitors", map[string]any{})
		if status != http.StatusUnauthorized || challenge != invalidToken || bytes.Contains(body, []byte("bearer-")) {
			t.Fatalf("expected invalid_token: status %d, challenge %q, body %s", status, challenge, body)
		}
	}
	tokens := grant()
	bearer := "Bearer " + tokens.Access

	t.Run("ReadOnlyTools", func(t *testing.T) {
		names := mcpBearerToolNames(t, a, bearer)
		for _, want := range []string{"phoenix_whoami", "phoenix_list_monitors", "phoenix_get_monitor"} {
			if !slices.Contains(names, want) {
				t.Fatalf("missing %s: %v", want, names)
			}
		}
		for _, never := range []string{"phoenix_list_extensions", "phoenix_list_incidents", "phoenix_get_monitor_regions", "phoenix_pause_monitor"} {
			if slices.Contains(names, never) {
				t.Fatalf("OAuth exposed %s", never)
			}
		}
		status, _, body := call(t, b, bearer, "phoenix_whoami", map[string]any{})
		if status != http.StatusOK || !bytes.Contains(body, []byte(`"kind":"oauth"`)) || !bytes.Contains(body, []byte(`"client_id":"desktop"`)) {
			t.Fatalf("whoami: status %d, body %s", status, body)
		}
	})

	t.Run("LiveVisibility", func(t *testing.T) {
		if ids := monitorIDs(t, b, bearer); !slices.Equal(ids, []int64{visible.ID}) {
			t.Fatalf("visible monitors %v, want only %d", ids, visible.ID)
		}
		status, _, body := call(t, a, bearer, "phoenix_get_monitor", map[string]any{"monitor_id": hidden.ID})
		if status != http.StatusOK || !bytes.Contains(body, []byte(`"isError":true`)) || bytes.Contains(body, []byte("bearer-hidden")) {
			t.Fatalf("hidden monitor: status %d, body %s", status, body)
		}
		// Rights are the owner's current ones, read on each call by AccessService.
		must(repos.userPermissions.RevokeMonitor(ctx, owner.ID, visible.ID))
		if ids := monitorIDs(t, a, bearer); len(ids) != 0 {
			t.Fatalf("after the grant was withdrawn: %v", ids)
		}
		must(repos.userPermissions.Grant(ctx, &domain.UserPermission{UserID: owner.ID, MonitorID: &visible.ID}))
		if ids := monitorIDs(t, b, bearer); !slices.Equal(ids, []int64{visible.ID}) {
			t.Fatalf("after the grant was restored: %v", ids)
		}
	})

	t.Run("FailedRefreshKeepsToken", func(t *testing.T) {
		_, err := codes.Refresh(ctx, tokens.Refresh, services.MCPOAuthRefreshRequest{ClientID: binding.ClientID, Resource: binding.Resource + "/"})
		if !errors.Is(err, services.ErrMCPOAuthGrant) {
			t.Fatalf("mismatched refresh: %v", err)
		}
		if ids := monitorIDs(t, b, bearer); !slices.Equal(ids, []int64{visible.ID}) {
			t.Fatalf("token after a rolled-back refresh: %v", ids)
		}
	})

	var rotated services.MCPOAuthTokens
	t.Run("RefreshSupersedes", func(t *testing.T) {
		var err error
		rotated, err = codes.Refresh(ctx, tokens.Refresh, services.MCPOAuthRefreshRequest{ClientID: binding.ClientID, Resource: binding.Resource})
		must(err)
		refused(t, a, bearer)
		refused(t, b, bearer)
		if ids := monitorIDs(t, a, "Bearer "+rotated.Access); !slices.Equal(ids, []int64{visible.ID}) {
			t.Fatalf("rotated token: %v", ids)
		}
	})

	t.Run("ReplayRevokesEverywhere", func(t *testing.T) {
		if _, err := codes.Refresh(ctx, tokens.Refresh, services.MCPOAuthRefreshRequest{ClientID: binding.ClientID, Resource: binding.Resource}); !errors.Is(err, services.ErrMCPOAuthGrant) {
			t.Fatalf("spent refresh token: %v", err)
		}
		refused(t, a, "Bearer "+rotated.Access)
		refused(t, b, "Bearer "+rotated.Access)
	})

	t.Run("OwnerRevocation", func(t *testing.T) {
		fresh := grant()
		if ids := monitorIDs(t, b, "Bearer "+fresh.Access); !slices.Equal(ids, []int64{visible.ID}) {
			t.Fatalf("new grant: %v", ids)
		}
		page, err := aOAuth.ListOwned(ctx, owner.ID, 0)
		must(err)
		var id int64
		for _, app := range page.Applications {
			id = max(id, app.GrantID)
		}
		must(aOAuth.RevokeOwned(ctx, owner.ID, id))
		refused(t, b, "Bearer "+fresh.Access)
	})

	t.Run("SessionAndKeyUnchanged", func(t *testing.T) {
		session, err := auth.NewJWTAuthenticator(installation, 1, repos.users).IssueSession(ctx, owner.ID)
		must(err)
		status, _, body := call(t, a, "Bearer "+session, "phoenix_whoami", map[string]any{})
		if status != http.StatusOK || !bytes.Contains(body, []byte(`"kind":"session"`)) {
			t.Fatalf("session: status %d, body %s", status, body)
		}
		exp := time.Now().Add(time.Hour)
		key, _, err := aAuth.CreateAPIKey(ctx, owner.ID, "bearer", []string{"mcp:read"}, &exp)
		must(err)
		status, _, body = call(t, b, "ApiKey "+key, "phoenix_whoami", map[string]any{})
		if status != http.StatusOK || !bytes.Contains(body, []byte(`"kind":"api_key"`)) {
			t.Fatalf("API key: status %d, body %s", status, body)
		}
		if ids := monitorIDs(t, b, "ApiKey "+key); !slices.Equal(ids, []int64{visible.ID}) {
			t.Fatalf("API key visibility: %v", ids)
		}
	})

	t.Run("InactiveOwner", func(t *testing.T) {
		fresh := grant()
		if ids := monitorIDs(t, a, "Bearer "+fresh.Access); !slices.Equal(ids, []int64{visible.ID}) {
			t.Fatalf("new grant: %v", ids)
		}
		user, err := repos.users.GetByID(ctx, owner.ID)
		must(err)
		user.Active = false
		must(repos.users.Update(ctx, user))
		refused(t, a, "Bearer "+fresh.Access)
		refused(t, b, "Bearer "+fresh.Access)
	})
}

func mcpBearerToolNames(t *testing.T, url, authorization string) []string {
	t.Helper()
	c := sdk.NewClient(&sdk.Implementation{Name: "bearer-test", Version: "1"}, nil)
	s, err := c.Connect(t.Context(), &sdk.StreamableClientTransport{Endpoint: url + "/api/mcp", MaxRetries: -1, HTTPClient: &http.Client{Transport: mcpKeyTransport(authorization)}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	list, err := s.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(list.Tools))
	for _, tool := range list.Tools {
		names = append(names, tool.Name)
	}
	return names
}
