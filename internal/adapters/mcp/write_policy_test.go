package mcp

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"testing"

	"github.com/labstack/echo/v4"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/http/handlers"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository/memory"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

// legacyMutationTools are the five direct admin tools that predate the P01
// policy. They follow the owner's live admin flag, so they appear on promotion
// and disappear on demotion; that is the documented legacy exception. No other
// tool may change state until proposals ship behind an enrollment.
var legacyMutationTools = []string{
	"phoenix_ack_alert",
	"phoenix_create_maintenance",
	"phoenix_pause_monitor",
	"phoenix_resume_monitor",
	"phoenix_set_extension_access",
}

// TestNoCredentialCanProposeBeforeEnrollment characterizes the P01 matrix on
// the production handler: which credentials see state-changing tools today,
// across promotion, demotion, re-promotion and a disabled account, and that no
// proposal tool answers for anyone. A connected app sees the first four of them
// only while its owner is a live administrator who allowed changes.
func TestNoCredentialCanProposeBeforeEnrollment(t *testing.T) {
	ctx := t.Context()
	users := memory.NewUserRepo()
	owner := &domain.User{Username: "owner", Active: true}
	if err := users.Create(ctx, owner); err != nil {
		t.Fatal(err)
	}
	access := services.NewAccessService(users, memory.NewUserPermissionRepo(), nil, nil)
	reads := &Reads{Access: access, CatalogReads: CatalogReads{Auth: services.NewAuthService(users, nil, nil, nil)}}
	ts := mcpPolicyServer(t, reads)

	full, readOnly := new(policyKeys["21"]), new(policyKeys["22"])
	setRole := func(admin, active bool) {
		t.Helper()
		owner.IsAdmin, owner.Active = admin, active
		if err := users.Update(ctx, owner); err != nil {
			t.Fatal(err)
		}
	}
	check := func(step string, key *domain.APIKeyPrincipal, want []string) {
		t.Helper()
		checkMutatingTools(t, step, mcpPolicyClient(t, ts, owner.ID, key, ""), want)
	}
	// An app never changes what other accounts may do, whatever its owner allowed.
	appTools := slices.DeleteFunc(slices.Clone(legacyMutationTools), func(name string) bool { return name == "phoenix_set_extension_access" })
	checkOAuth := func(step string, admin bool) {
		t.Helper()
		checkMutatingTools(t, step, mcpPolicyClient(t, ts, owner.ID, nil, services.MCPOAuthScope), nil)
		checkMutatingTools(t, step+", regional", mcpPolicyClient(t, ts, owner.ID, nil, "mcp:read regional:read"), nil)
		checkMutatingTools(t, step+", unknown scope", mcpPolicyClient(t, ts, owner.ID, nil, "mcp"), nil)
		var want []string
		if admin {
			want = appTools
		}
		checkMutatingTools(t, step+", changes allowed", mcpPolicyClient(t, ts, owner.ID, nil, "mcp:read mcp"), want)
	}

	check("member with a full mcp key", full, nil)
	check("member session", nil, nil)
	checkOAuth("member's OAuth app", false)
	setRole(true, true)
	check("promoted owner's existing full key gains the legacy tools only", full, legacyMutationTools)
	check("live administrator with a read-only key", readOnly, nil)
	check("live administrator's session", nil, nil)
	checkOAuth("live administrator's OAuth app", true)
	setRole(false, true)
	check("demoted owner", full, nil)
	checkOAuth("demoted owner's OAuth app", false)
	setRole(true, true)
	check("re-promoted owner", full, legacyMutationTools)
	checkOAuth("re-promoted administrator's OAuth app", true)
	setRole(true, false)
	check("disabled administrator", full, nil)
}

// checkMutatingTools asserts which state-changing tools a session lists, and
// that no proposal tool answers it.
func checkMutatingTools(t *testing.T, step string, session *sdk.ClientSession, want []string) {
	t.Helper()
	ctx := t.Context()
	list, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("%s: %v", step, err)
	}
	var mutating []string
	for _, tool := range list.Tools {
		if tool.Annotations == nil || !tool.Annotations.ReadOnlyHint {
			mutating = append(mutating, tool.Name)
		}
	}
	slices.Sort(mutating)
	if !slices.Equal(mutating, want) {
		t.Fatalf("%s: state-changing tools %v, want %v", step, mutating, want)
	}
	for _, name := range []string{"phoenix_prepare_create_monitor", "phoenix_prepare_update_monitor", "phoenix_confirm_operation"} {
		res, err := session.CallTool(ctx, &sdk.CallToolParams{Name: name, Arguments: map[string]any{}})
		if err == nil && !res.IsError {
			t.Fatalf("%s: %s answered", step, name)
		}
	}
}

func mcpPolicyServer(t *testing.T, reads *Reads) *httptest.Server {
	t.Helper()
	e := echo.New()
	handler := NewHandler(reads)
	e.Any("/mcp", handler, func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			// Stand-in for MCPCredential: the test transport names the caller.
			id, _ := strconv.ParseInt(c.Request().Header.Get("X-Test-User"), 10, 64)
			if scope := c.Request().Header.Get("X-Test-OAuth"); scope != "" {
				c.Set(handlers.ContextMCPOAuthKey, handlers.MCPOAuthCaller{
					MCPOAuthPrincipal: services.MCPOAuthPrincipal{UserID: id, GrantID: 1, ClientID: "desktop", Scope: scope},
					Recheck:           func(context.Context) error { return nil },
				})
				return next(c)
			}
			c.Set(handlers.ContextUserIDKey, id)
			if key, ok := policyKeys[c.Request().Header.Get("X-Test-Key")]; ok {
				c.Set(handlers.ContextAPIKeyKey, key)
			}
			return next(c)
		}
	})
	ts := httptest.NewServer(e)
	t.Cleanup(ts.Close)
	return ts
}

var policyKeys = map[string]domain.APIKeyPrincipal{
	"21": {ID: 21, Scopes: []string{"mcp"}},
	"22": {ID: 22, Scopes: []string{"mcp:read"}},
	"23": {ID: 23, Scopes: []string{"mcp"}},
	"24": {ID: 24, Scopes: []string{domain.MCPAutomationScope}},
}

type policyTransport struct {
	user  string
	key   string
	oauth string
}

func (p policyTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("X-Test-User", p.user)
	if p.key != "" {
		r.Header.Set("X-Test-Key", p.key)
	}
	if p.oauth != "" {
		r.Header.Set("X-Test-OAuth", p.oauth)
	}
	return http.DefaultTransport.RoundTrip(r)
}

func mcpPolicyClient(t *testing.T, ts *httptest.Server, userID int64, key *domain.APIKeyPrincipal, oauth string) *sdk.ClientSession {
	t.Helper()
	rt := policyTransport{user: strconv.FormatInt(userID, 10), oauth: oauth}
	if key != nil {
		rt.key = strconv.FormatInt(key.ID, 10)
	}
	c := sdk.NewClient(&sdk.Implementation{Name: "p01-policy", Version: "1"}, nil)
	session, err := c.Connect(t.Context(), &sdk.StreamableClientTransport{Endpoint: ts.URL + "/mcp", MaxRetries: -1, HTTPClient: &http.Client{Transport: rt}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}
