package repository_test

import (
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

// Check the schemas actually advertised by tools/list, not just the Go types.
func verifyInvestigationContract(t *testing.T, input, output any) {
	t.Helper()
	type shape struct {
		Properties map[string]json.RawMessage `json:"properties"`
		Required   []string                   `json:"required"`
	}
	var spec struct {
		Components struct {
			Schemas map[string]shape `json:"schemas"`
		} `json:"components"`
	}
	file, err := os.ReadFile("../../../docs/reference/automation-v1.openapi.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(file, &spec); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name             string
		schema           any
		fields, required []string
	}{
		{"arguments", input, []string{"before_id", "before_time", "from", "monitor_id", "to"}, []string{"monitor_id"}},
		{"result", output, slices.Sorted(maps.Keys(spec.Components.Schemas["Investigation"].Properties)), spec.Components.Schemas["Investigation"].Required},
	} {
		data, err := json.Marshal(tc.schema)
		if err != nil {
			t.Fatal(err)
		}
		var got shape
		if err := json.Unmarshal(data, &got); err != nil {
			t.Fatal(err)
		}
		slices.Sort(tc.required)
		slices.Sort(got.Required)
		if len(tc.fields) == 0 || !slices.Equal(tc.fields, slices.Sorted(maps.Keys(got.Properties))) || !slices.Equal(tc.required, got.Required) {
			t.Fatalf("investigation %s contract mismatch: %s", tc.name, data)
		}
	}
}

// Use the same router, accounts and resources as TestMCPReadAPI. A read-only
// action must not make the two credential scopes interchangeable.
func verifyAutomationAccess(t *testing.T, router http.Handler, auth *services.AuthService, adminID, userID int64, path string) {
	t.Helper()
	const initialize = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"automation-access","version":"1"}}}`
	check := func(credential string, rest, mcp int) {
		t.Helper()
		for _, tc := range []struct {
			method, path, body string
			status             int
		}{{http.MethodGet, path, "", rest}, {http.MethodPost, "/api/mcp", initialize, mcp}} {
			r := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
			r.Header.Set("Authorization", credential)
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("Accept", "application/json, text/event-stream")
			w := httptest.NewRecorder()
			router.ServeHTTP(w, r)
			if w.Code != tc.status {
				t.Errorf("%s %s: status %d, want %d", tc.method, tc.path, w.Code, tc.status)
			}
		}
	}
	check("", 401, 401)
	expiry, expired := time.Now().UTC().Add(time.Hour), time.Now().UTC().Add(-time.Hour)
	for _, tc := range []struct {
		name      string
		owner     int64
		scopes    []string
		until     *time.Time
		rest, mcp int
	}{
		{"admin REST", adminID, []string{"read"}, &expiry, 200, 401},
		{"admin write only", adminID, []string{"write"}, &expiry, 401, 401},
		{"metrics only", adminID, []string{"metrics"}, &expiry, 401, 401},
		{"full MCP", adminID, []string{"mcp"}, nil, 401, 200},
		{"read MCP", userID, []string{"mcp:read"}, &expiry, 401, 200},
		{"expired", adminID, []string{"read", "mcp"}, &expired, 401, 401},
		{"delegated unbounded", userID, []string{"read", "mcp"}, nil, 403, 403},
		{"delegated both", userID, []string{"read", "mcp:read"}, &expiry, 200, 200},
	} {
		raw, key, err := auth.CreateAPIKey(t.Context(), tc.owner, tc.name, tc.scopes, tc.until)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		t.Log(tc.name)
		check("ApiKey "+raw, tc.rest, tc.mcp)
		if err := auth.RevokeAPIKey(t.Context(), tc.owner, key.ID); err != nil {
			t.Fatal(err)
		}
		check("ApiKey "+raw, 401, 401)
	}
}
