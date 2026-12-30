package mcp

import (
	"bytes"
	"encoding/json"
	"reflect"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/http/handlers"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository/memory"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

func TestCatalogToolsUseLiveOwnerAndKeyScope(t *testing.T) {
	ctx := t.Context()
	users := memory.NewUserRepo()
	admin := &domain.User{Username: "owner", Active: true, IsAdmin: true}
	member := &domain.User{Username: "member", PasswordHash: "private-hash", Active: true}
	for _, u := range []*domain.User{admin, member} {
		if err := users.Create(ctx, u); err != nil {
			t.Fatal(err)
		}
	}
	access := services.NewAccessService(users, memory.NewUserPermissionRepo(), nil, nil)
	entries := handlers.NewExtensionHandlers(`[
		{"id":"reports","title":"Reports","path":"/reports","credential":"private-value"},
		{"id":"jobs","title":"Jobs","path":"/jobs"},
		{"id":"console","title":"Console","path":"/console"}
	]`, access)
	r := &Reads{Access: access, CatalogReads: CatalogReads{Auth: services.NewAuthService(users, nil, nil, nil), Extensions: entries}}
	grants := []domain.ExtensionGrant{
		{ExtensionID: "reports", Level: domain.ExtensionWrite},
		{ExtensionID: "jobs", Level: domain.ExtensionView},
		{ExtensionID: "console", Level: domain.ExtensionRead},
	}
	if err := access.ReplaceExtensionAccess(ctx, admin.ID, member.ID, grants); err != nil {
		t.Fatal(err)
	}
	key := &domain.APIKeyPrincipal{ID: 7, Scopes: []string{"mcp:read", "ext:reports:read", "ext:jobs:write"}}
	session := catalogTestClient(t, r, principal{UserID: member.ID, Key: key})
	call := func(s *sdk.ClientSession, name string, dst any) {
		t.Helper()
		result, err := s.CallTool(ctx, &sdk.CallToolParams{Name: name, Arguments: map[string]any{}})
		if err != nil {
			t.Fatal(err)
		}
		if result.IsError {
			t.Fatalf("%s returned an error: %v", name, result.Content)
		}
		raw, err := json.Marshal(result.StructuredContent)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(raw, []byte("private-")) {
			t.Fatalf("%s included private material", name)
		}
		if err := json.Unmarshal(raw, dst); err != nil {
			t.Fatal(err)
		}
	}
	var who whoAmI
	call(session, "phoenix_whoami", &who)
	if who.UserID != member.ID || who.Username != member.Username || who.Admin || who.Kind != "api_key" ||
		!reflect.DeepEqual(who.Scopes, key.Scopes) || len(who.OwnerLevels) != 3 ||
		!reflect.DeepEqual(who.EffectiveLevels, map[string]domain.ExtensionLevel{"reports": domain.ExtensionRead}) {
		t.Fatalf("unexpected resolved identity: %+v", who)
	}
	type catalog struct {
		Extensions []handlers.ExtensionView `json:"extensions"`
	}
	var out catalog
	call(session, "phoenix_list_extensions", &out)
	if len(out.Extensions) != 1 || out.Extensions[0].ID != "reports" || out.Extensions[0].Level != domain.ExtensionRead {
		t.Fatalf("key catalog: %+v", out)
	}
	memberSession := catalogTestClient(t, r, principal{UserID: member.ID})
	call(memberSession, "phoenix_list_extensions", &out)
	if len(out.Extensions) != 2 || out.Extensions[0].Level != domain.ExtensionWrite || out.Extensions[1].ID != "console" {
		t.Fatalf("member catalog: %+v", out)
	}
	if err := access.ReplaceExtensionAccess(ctx, admin.ID, member.ID, grants[1:]); err != nil {
		t.Fatal(err)
	}
	call(session, "phoenix_list_extensions", &out)
	if len(out.Extensions) != 0 {
		t.Fatalf("revoked read still visible: %+v", out)
	}
	member.Active = false
	if err := users.Update(ctx, member); err != nil {
		t.Fatal(err)
	}
	result, err := session.CallTool(ctx, &sdk.CallToolParams{Name: "phoenix_whoami", Arguments: map[string]any{}})
	if err != nil || !result.IsError {
		t.Fatalf("disabled owner: result=%v err=%v", result, err)
	}
}

func catalogTestClient(t *testing.T, r *Reads, p principal) *sdk.ClientSession {
	t.Helper()
	ctx := t.Context()
	impl := &sdk.Implementation{Name: "test", Version: "1"}
	s := sdk.NewServer(impl, nil)
	registerCatalog(ctx, s, r, p)
	ct, st := sdk.NewInMemoryTransports()
	ss, err := s.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ss.Close() })
	client, err := sdk.NewClient(impl, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client
}
