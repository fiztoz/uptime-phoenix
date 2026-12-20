package mcp

import (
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
// proposal tool answers for anyone.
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
		session := mcpPolicyClient(t, ts, owner.ID, key)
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

	check("member with a full mcp key", full, nil)
	check("member session", nil, nil)
	setRole(true, true)
	check("promoted owner's existing full key gains the legacy tools only", full, legacyMutationTools)
	check("live administrator with a read-only key", readOnly, nil)
	check("live administrator's session", nil, nil)
	setRole(false, true)
	check("demoted owner", full, nil)
	setRole(true, true)
	check("re-promoted owner", full, legacyMutationTools)
	setRole(true, false)
	check("disabled administrator", full, nil)
}

func mcpPolicyServer(t *testing.T, reads *Reads) *httptest.Server {
	t.Helper()
	e := echo.New()
	handler := NewHandler(reads)
	e.Any("/mcp", handler, func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			// Stand-in for SessionOrAPIKey: the test transport names the caller.
			id, _ := strconv.ParseInt(c.Request().Header.Get("X-Test-User"), 10, 64)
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
}

type policyTransport struct {
	user string
	key  string
}

func (p policyTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("X-Test-User", p.user)
	if p.key != "" {
		r.Header.Set("X-Test-Key", p.key)
	}
	return http.DefaultTransport.RoundTrip(r)
}

func mcpPolicyClient(t *testing.T, ts *httptest.Server, userID int64, key *domain.APIKeyPrincipal) *sdk.ClientSession {
	t.Helper()
	rt := policyTransport{user: strconv.FormatInt(userID, 10)}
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
