package repository_test

import (
	"embed"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/auth"
	httppkg "github.com/fiztoz/uptime-phoenix/internal/adapters/http"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/http/handlers"
	phoenixmcp "github.com/fiztoz/uptime-phoenix/internal/adapters/mcp"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository/mariadb"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository/sqlite"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/scheduler"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

type mcpKeyTransport string

func (k mcpKeyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.Header.Set("Authorization", string(k))
	return http.DefaultTransport.RoundTrip(req)
}

func TestMCPReadAPI(t *testing.T) {
	for _, engine := range []string{"sqlite", "mariadb"} {
		t.Run(engine, func(t *testing.T) { verifyMCPReadAPI(t, engine) })
	}
}

func verifyMCPReadAPI(t *testing.T, engine string) {
	ctx := t.Context()
	f := newProbeRegistryFixture(t, engine)
	var repos repositorySet
	var keys ports.APIKeyRepository
	var incidents ports.IncidentRepository
	if engine == "sqlite" {
		r := sqlite.NewRepository(f.db)
		repos = sqliteRepositorySet(r)
		keys = r.APIKeyRepo
		incidents = r.IncidentRepo
	} else {
		r := mariadb.NewRepository(f.db)
		repos = mariadbRepositorySet(r)
		keys = r.APIKeyRepo
		incidents = r.IncidentRepo
	}
	authSvc := services.NewAuthService(repos.users, keys, auth.NewJWTAuthenticator(strings.Repeat("mcp-test-", 6), 1, repos.users), nil)
	access := services.NewAccessService(repos.users, repos.userPermissions, repos.monitorGroups, repos.monitors)
	user, err := authSvc.CreateUser(ctx, "mcp-reader", "SafePassword1", true, false, "UTC", services.UserCapabilities{CanCreateAPIKeys: true})
	if err != nil {
		t.Fatal(err)
	}
	admin, err := authSvc.CreateUser(ctx, "mcp-admin", "SafePassword1", true, true, "UTC", services.UserCapabilities{})
	if err != nil {
		t.Fatal(err)
	}
	visible := createMonitor(t, ctx, repos, admin.ID, "visible-check")
	hidden := createMonitor(t, ctx, repos, admin.ID, "other-check")
	visible.Active = true
	visible.Config = map[string]any{"password": "only-in-storage", "push_token": "private-push", "url": "https://alice:private-url@example.com/ok"}
	if err := repos.monitors.Update(ctx, visible); err != nil {
		t.Fatal(err)
	}
	if err := repos.userPermissions.Grant(ctx, &domain.UserPermission{UserID: user.ID, MonitorID: &visible.ID}); err != nil {
		t.Fatal(err)
	}
	at := time.Now().UTC().Truncate(time.Second).Add(-time.Hour)
	for i, status := range []domain.Status{domain.StatusUp, domain.StatusMaintenance, domain.StatusDown} {
		if err := repos.heartbeats.Save(ctx, &domain.Heartbeat{MonitorID: visible.ID, Time: at.Add(time.Duration(i) * time.Second), Status: status, Ping: 10 * (i + 1)}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.db.ExecContext(ctx, "INSERT INTO tags(name,color) VALUES('mcp-tag','#333333')"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(ctx, "INSERT INTO monitor_tags(monitor_id,tag_id,value) SELECT ?,id,'' FROM tags WHERE name='mcp-tag'", visible.ID); err != nil {
		t.Fatal(err)
	}
	ext := handlers.NewExtensionHandlers("[]", access)
	health := services.NewMonitorHealthService(repos.monitors, f.assignments, f.commits, access)
	health.SetProjections(f.projections)
	reads := &phoenixmcp.Reads{Access: access, Monitors: services.NewMonitorService(repos.monitors, nil), Heartbeats: services.NewHeartbeatService(repos.heartbeats, nil), Regional: services.NewMonitorRegionalService(health, f.registry), Stats: services.NewMonitorStatsService(repos.heartbeats, repos.monitors, nil, services.NewAggregateService(repos.heartbeats, repos.monitors, nil)), Alerts: services.NewAlertService(repos.alerts),
		CatalogReads: phoenixmcp.CatalogReads{Auth: authSvc, Incidents: services.NewStatusPageService(repos.statusPages, incidents, nil, repos.statusPageMonitors, repos.monitors, repos.heartbeats, nil), Maintenance: services.NewMaintenanceService(repos.maintenance, repos.maintenanceLinks, scheduler.NewCronEvaluator()), Extensions: ext}}
	reads.Investigation = services.NewInvestigationService(health, reads.Heartbeats, repos.alerts, reads.Maintenance)
	var summaries ports.MonitorSummaryReader
	if engine == "sqlite" {
		summaries = sqlite.NewMonitorRepo(f.db)
	} else {
		summaries = mariadb.NewMonitorRepo(f.db)
	}
	reads.HealthSummary = services.NewHealthSummaryService(access, summaries)
	reads.Regions = services.NewMonitorRegionsService(health, strings.Repeat("alias-test-", 4))
	router := httppkg.NewRouter(handlers.NewHealthHandlers(func() bool { return true }), handlers.NewAuthHandlers(authSvc), nil, nil, nil,
		nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, ext, authSvc, access, keys, nil, embed.FS{}, httppkg.RouterOptions{MCP: phoenixmcp.NewHandler(reads), Investigation: reads.Investigation, HealthSummary: reads.HealthSummary, Regions: reads.Regions}, nil, "")
	ts := httptest.NewServer(router)
	defer ts.Close()
	mint := func(id int64, scope string) string {
		t.Helper()
		exp := time.Now().Add(24 * time.Hour)
		key, _, err := authSvc.CreateAPIKey(ctx, id, "mcp", []string{scope}, &exp)
		if err != nil {
			t.Fatal(err)
		}
		return "ApiKey " + key
	}
	for _, m := range []*domain.Monitor{visible, hidden} {
		if _, err := reads.Alerts.OpenOnDown(ctx, m, at); err != nil {
			t.Fatal(err)
		}
	}
	key := mint(user.ID, "mcp")
	connect := func(credential string) (*sdk.ClientSession, error) {
		t.Helper()
		c := sdk.NewClient(&sdk.Implementation{Name: "mcp-integration", Version: "1"}, nil)
		return c.Connect(ctx, &sdk.StreamableClientTransport{Endpoint: ts.URL + "/api/mcp", MaxRetries: -1, HTTPClient: &http.Client{Transport: mcpKeyTransport(credential)}}, nil)
	}
	want := []string{"phoenix_compare_monitors", "phoenix_find_related_failures", "phoenix_get_availability_report", "phoenix_get_health_changes", "phoenix_get_health_summary", "phoenix_get_incident_timeline", "phoenix_investigate_monitor", "phoenix_whoami", "phoenix_list_monitors", "phoenix_get_monitor", "phoenix_monitor_heartbeats", "phoenix_monitor_stats", "phoenix_list_alerts", "phoenix_list_incidents", "phoenix_list_maintenance", "phoenix_list_extensions"}
	// The C2 admin tools are registered only for an admin-owned key holding the
	// full mcp scope; mcp:read and ordinary accounts stay read-only.
	adminTools := []string{"phoenix_ack_alert", "phoenix_pause_monitor", "phoenix_resume_monitor", "phoenix_create_maintenance", "phoenix_set_extension_access"}
	open := func(k string, wantAdmin bool) *sdk.ClientSession {
		t.Helper()
		s, err := connect(k)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		if !strings.Contains(s.InitializeResult().Instructions, "Paused") {
			t.Fatal("missing uptime instructions")
		}
		list, err := s.ListTools(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		expected := slices.Clone(want)
		if wantAdmin {
			expected = append(expected, adminTools...)
		}
		names := make([]string, 0, len(list.Tools))
		for _, tool := range list.Tools {
			names = append(names, tool.Name)
			if tool.Name == "phoenix_investigate_monitor" {
				verifyInvestigationContract(t, tool.InputSchema, tool.OutputSchema)
			}
			if slices.Contains(adminTools, tool.Name) {
				if !wantAdmin {
					t.Fatal("admin tool on read credential", tool.Name)
				}
				if tool.Annotations == nil || tool.Annotations.ReadOnlyHint {
					t.Fatal("mutation advertised as read", tool.Name)
				}
				continue
			}
			if tool.Annotations == nil || !tool.Annotations.ReadOnlyHint {
				t.Fatal("not a read tool", tool.Name)
			}
		}
		slices.Sort(names)
		slices.Sort(expected)
		if !slices.Equal(names, expected) {
			t.Fatalf("tools=%v", names)
		}
		if !wantAdmin {
			if _, err = s.CallTool(ctx, &sdk.CallToolParams{Name: "phoenix_pause_monitor", Arguments: map[string]any{"monitor_id": visible.ID}}); err == nil {
				t.Fatal("unregistered mutation succeeded")
			}
		}
		return s
	}
	if s, err := connect(mint(user.ID, "read")); err == nil {
		_ = s.Close()
		t.Fatal("read-only REST scope admitted to MCP")
	}
	c := open(key, false)
	open(mint(admin.ID, "mcp"), true)
	a := open(mint(admin.ID, "mcp:read"), false)
	call := func(c *sdk.ClientSession, name string, args map[string]any, wantError bool) string {
		t.Helper()
		res, err := c.CallTool(ctx, &sdk.CallToolParams{Name: "phoenix_" + name, Arguments: args})
		if err != nil {
			t.Fatal(name, err)
		}
		if res.IsError != wantError {
			t.Fatalf("%s unexpected result: %+v", name, res.Content)
		}
		data, err := json.Marshal(res.StructuredContent)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	verifyAutomationAccess(t, router, authSvc, admin.ID, user.ID, "/api/automation/v1/health/summary")
	for i := 0; i < 101; i++ {
		createMonitor(t, ctx, repos, admin.ID, fmt.Sprintf("page-check-%03d", i))
	}
	// An administrator sees every monitor. The fleet reads stop at 100 of them.
	since := at.Add(-time.Hour).Format(time.RFC3339)
	var changes services.HealthChanges
	if err := json.Unmarshal([]byte(call(a, "get_health_changes", map[string]any{"since": since}, false)), &changes); err != nil {
		t.Fatal(err)
	}
	if !changes.Truncated || len(changes.Changes) != 100 {
		t.Fatalf("administrator changes: %d truncated=%v", len(changes.Changes), changes.Truncated)
	}
	call(a, "find_related_failures", map[string]any{"monitor_id": visible.ID, "from": since}, false)
	hidden, err = repos.monitors.GetByID(ctx, hidden.ID)
	if err != nil {
		t.Fatal(err)
	}
	hidden.Active = false
	if err := repos.monitors.Update(ctx, hidden); err != nil {
		t.Fatal(err)
	}
	readKey := mint(user.ID, "read")
	compareSummary := func() {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/automation/v1/health/summary", nil)
		req.Header.Set("Authorization", readKey)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		if w.Code != 200 {
			t.Fatal(w.Code, w.Body.String())
		}
		var rest, mcp services.HealthSummary
		if err := json.Unmarshal(w.Body.Bytes(), &rest); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(call(c, "get_health_summary", map[string]any{}, false)), &mcp); err != nil {
			t.Fatal(err)
		}
		rest.AsOf, mcp.AsOf = time.Time{}, time.Time{}
		if !reflect.DeepEqual(rest, mcp) || rest.Total != 1 || rest.Paused != 0 || rest.Down != 1 || rest.Unknown != 0 || rest.Up != 0 {
			t.Fatalf("summary leaked hidden monitors or disagreed: %+v %+v", rest, mcp)
		}
	}
	compareSummary()
	investigate := func(credential string, id int64, query string, code int) string {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/automation/v1/monitors/%d/investigation%s", id, query), nil)
		req.Header.Set("Authorization", credential)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		if w.Code != code || (code == 200 && w.Header().Get("Cache-Control") != "no-store") {
			t.Fatalf("investigation: status=%d cache=%q", w.Code, w.Header().Get("Cache-Control"))
		}
		return w.Body.String()
	}
	session, err := authSvc.Login(ctx, admin.Username, "SafePassword1")
	if err != nil {
		t.Fatal(err)
	}
	open("Bearer "+session, false)
	investigate("Bearer "+session, visible.ID, "", 200)
	investigate(key, visible.ID, "", 401)
	investigate(readKey, visible.ID, "?from=invalid", 400)
	investigate(readKey, visible.ID, "?to=&to=invalid", 400)
	if investigate(readKey, hidden.ID, "", 404) != investigate(readKey, hidden.ID+9999, "", 404) {
		t.Fatal("hidden monitor disclosed")
	}
	call(c, "investigate_monitor", map[string]any{"monitor_id": hidden.ID}, true)
	call(c, "investigate_monitor", map[string]any{"monitor_id": visible.ID, "from": "invalid"}, true)
	from, to := at.Format(time.RFC3339), at.Add(2*time.Second).Format(time.RFC3339)
	compare := func() services.Investigation {
		t.Helper()
		viaREST := investigate(readKey, visible.ID, "?from="+from+"&to="+to, 200)
		viaMCP := call(c, "investigate_monitor", map[string]any{"monitor_id": visible.ID, "from": from, "to": to}, false)
		var a, b services.Investigation
		for _, pair := range []struct {
			raw string
			out *services.Investigation
		}{{viaREST, &a}, {viaMCP, &b}} {
			decoder := json.NewDecoder(strings.NewReader(pair.raw))
			decoder.DisallowUnknownFields()
			if err := decoder.Decode(pair.out); err != nil || pair.out.AsOf.IsZero() || pair.out.MonitorID != visible.ID {
				t.Fatalf("invalid investigation view: %v", err)
			}
		}
		a.AsOf = b.AsOf // requests have distinct clocks
		if !reflect.DeepEqual(a, b) {
			t.Fatalf("REST and MCP evidence differ: %+v vs %+v", a, b)
		}
		return a
	}
	local := compare()
	if local.Scope != "local" || local.Current.Paused || local.Current.OpenAlert == nil || !*local.Current.OpenAlert || !local.Coverage.Complete || len(local.Observations) != 2 || local.Observations[0].Status != "maintenance" || local.Observations[1].Status != "up" {
		t.Fatalf("expected local checks on [from,to) and an open alert: %+v", local)
	}
	call(c, "whoami", map[string]any{}, false)
	call(c, "list_extensions", map[string]any{}, false)
	call(c, "list_maintenance", map[string]any{}, false)
	call(c, "list_incidents", map[string]any{}, true)
	call(a, "list_incidents", map[string]any{}, false)
	list := call(c, "list_monitors", map[string]any{"status": "down", "tag": "mcp-tag", "type": visible.Type, "query": "check", "limit": 1}, false)
	if !strings.Contains(list, "visible-check") || strings.Contains(list, "other-check") {
		t.Fatal("monitor scope/filter", list)
	}
	for _, filter := range []map[string]any{{"status": "up"}, {"tag": "missing"}, {"group_id": 9999}, {"type": "missing"}, {"query": "absent"}} {
		if rows := call(c, "list_monitors", filter, false); strings.Contains(rows, "visible-check") {
			t.Fatal("unapplied monitor filter", filter)
		}
	}
	if rows := call(c, "list_monitors", nil, false); strings.Contains(rows, "other-check") {
		t.Fatal("cross-user list")
	}
	for _, n := range []string{"get_monitor", "monitor_stats", "monitor_heartbeats", "list_alerts"} {
		call(c, n, map[string]any{"monitor_id": hidden.ID}, true)
	}
	args := map[string]any{"monitor_id": visible.ID}
	out := call(c, "get_monitor", args, false)
	for _, secret := range []string{"only-in-storage", "private-push", "private-url"} {
		if strings.Contains(out, secret) {
			t.Fatal("monitor config credential exposed")
		}
	}
	if !strings.Contains(out, domain.SecretConfigPlaceholder) {
		t.Fatal("missing redaction")
	}
	out = call(c, "monitor_stats", args, false)
	if !strings.Contains(out, `"avg_ping_24h":20`) || !strings.Contains(out, `"uptime_24h":50`) {
		t.Fatal("stats", out)
	}
	out = call(c, "monitor_heartbeats", map[string]any{"monitor_id": visible.ID, "since": at.Format(time.RFC3339), "limit": 1}, false)
	if !strings.Contains(out, `"status":"down"`) || strings.Contains(out, `"status":"up"`) {
		t.Fatal("newest check", out)
	}
	call(c, "monitor_heartbeats", map[string]any{"monitor_id": visible.ID, "limit": 501}, true)
	call(c, "monitor_heartbeats", map[string]any{"monitor_id": visible.ID, "since": at.Add(-31 * 24 * time.Hour).Format(time.RFC3339)}, true)
	out = call(c, "list_alerts", map[string]any{"state": "open"}, false)
	var alertList struct {
		Alerts []struct {
			Monitor int64 `json:"monitor_id"`
		}
	}
	if err := json.Unmarshal([]byte(out), &alertList); err != nil || len(alertList.Alerts) != 1 || alertList.Alerts[0].Monitor != visible.ID {
		t.Fatal("alert visibility", out)
	}
	if out := call(c, "list_alerts", map[string]any{"state": "resolved"}, false); out != `{"alerts":[]}` {
		t.Fatal("alert state filter", out)
	}
	call(c, "list_alerts", map[string]any{"state": "bad"}, true)
	req := func(method, origin, body string) int {
		r := httptest.NewRequest(method, "/api/mcp", strings.NewReader(body))
		r.Header.Set("Authorization", key)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Accept", "application/json, text/event-stream")
		if origin != "" {
			r.Header.Set("Origin", origin)
			r.Header.Set("Sec-Fetch-Site", "cross-site")
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		return w.Code
	}
	ping := `{"jsonrpc":"2.0","id":1,"method":"ping"}`
	if status := req("GET", "", ""); status != 405 {
		t.Fatal("GET", status)
	}
	if status := req("POST", "https://other.test", ping); status != 403 {
		t.Fatal("cross-origin POST", status)
	}
	if status := req("POST", "", strings.Repeat(" ", 1<<20)+ping); status != 413 {
		t.Fatal("body cap", status)
	}
	// Place the page boundary inside a same-second tie. The one row on
	// page two must be the oldest insert, not an empty page or a repeat.
	tie := at.Add(3 * time.Second)
	for i := range 101 {
		if err := repos.heartbeats.Save(ctx, &domain.Heartbeat{MonitorID: visible.ID, Time: tie, Status: domain.StatusUp, Ping: i + 1}); err != nil {
			t.Fatal(err)
		}
	}
	pageFrom, pageTo := tie.Format(time.RFC3339), tie.Add(time.Second).Format(time.RFC3339)
	window := "?from=" + pageFrom + "&to=" + pageTo
	var firstPage services.Investigation
	if err := json.Unmarshal([]byte(investigate(readKey, visible.ID, window, 200)), &firstPage); err != nil {
		t.Fatal(err)
	}
	if !firstPage.Truncated || len(firstPage.Observations) != 100 || firstPage.NextBeforeTime == nil || !firstPage.NextBeforeTime.Equal(tie) || firstPage.NextBeforeID == nil {
		t.Fatalf("missing first-page cursor: truncated=%v count=%d", firstPage.Truncated, len(firstPage.Observations))
	}
	before, beforeID := firstPage.NextBeforeTime.Format(time.RFC3339), *firstPage.NextBeforeID
	query := fmt.Sprintf("%s&before_time=%s&before_id=%d", window, before, beforeID)
	for _, raw := range []string{
		investigate(readKey, visible.ID, query, 200),
		call(c, "investigate_monitor", map[string]any{"monitor_id": visible.ID, "from": pageFrom, "to": pageTo, "before_time": before, "before_id": beforeID}, false),
	} {
		var page services.Investigation
		if err := json.Unmarshal([]byte(raw), &page); err != nil {
			t.Fatal(err)
		}
		if page.Truncated || page.NextBeforeTime != nil || page.NextBeforeID != nil || len(page.Observations) != 1 || page.Observations[0].Ping == nil || *page.Observations[0].Ping != 1 {
			t.Fatalf("second page lost the oldest same-second row: %s", raw)
		}
	}
	investigate(readKey, visible.ID, window+"&before_time="+before, 400)
	investigate(readKey, hidden.ID, query, 404)
	timelineRequest := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/automation/v1/monitors/%d/timeline%s", visible.ID, query), nil)
	timelineRequest.Header.Set("Authorization", readKey)
	timelineResponse := httptest.NewRecorder()
	router.ServeHTTP(timelineResponse, timelineRequest)
	if timelineResponse.Code != http.StatusBadRequest {
		t.Fatalf("timeline accepted investigation cursor: status=%d", timelineResponse.Code)
	}
	// On a multi-probe monitor, local samples must not stand in for
	// missing or contradictory policy health.
	probe := f.remote(t, probeRegistryID1, "mcp-region")
	set, err := f.assignments.GetByMonitorID(ctx, visible.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.assignments.Replace(ctx, visible.ID, set.Revision, []string{domain.LocalProbeID, probe.ID}, domain.HealthPolicyAnyDown); err != nil {
		t.Fatal(err)
	}
	if rows := call(c, "list_monitors", map[string]any{"status": "down"}, false); strings.Contains(rows, "visible-check") {
		t.Fatal("local DOWN substituted for unknown overall health", rows)
	}
	start, end := at.Add(-time.Minute), at.Add(time.Minute)
	if err := f.projections.ReplaceHealthHistory(ctx, visible.ID, start, end, []domain.MonitorHealthInterval{{From: start, To: end, Status: domain.StatusUnknown, Policy: domain.HealthPolicyAnyDown, PolicyRevision: 1, Reason: "No remote evidence"}}); err != nil {
		t.Fatal(err)
	}
	policy := compare()
	if policy.Scope != "overall" || policy.Current.OpenAlert != nil || policy.Coverage.Complete || len(policy.Observations) != 1 || policy.Observations[0].Status != "unknown" || policy.Observations[0].Ping != nil || policy.Observations[0].End == nil || !policy.Observations[0].End.Equal(at.Add(2*time.Second)) {
		t.Fatalf("expected clipped policy evidence without local data: %+v", policy)
	}
	out = call(c, "monitor_heartbeats", args, false)
	if !strings.Contains(out, `"scope":"overall"`) || !strings.Contains(out, `"status":"unknown"`) || strings.Contains(out, "ping_ms") {
		t.Fatal("policy stream confused with local checks", out)
	}
	if _, err := f.db.ExecContext(ctx, "DELETE FROM user_permissions WHERE user_id=?", user.ID); err != nil {
		t.Fatal(err)
	}
	call(c, "get_monitor", args, true)
	call(c, "investigate_monitor", args, true)
	investigate(readKey, visible.ID, "", 404)

	t.Run("regional opt-in", func(t *testing.T) {
		const tool = "phoenix_get_monitor_regions"
		path := fmt.Sprintf("/api/automation/v1/monitors/%d/regions", visible.ID)
		get := func(credential, url string, status int) []byte {
			t.Helper()
			req := httptest.NewRequest(http.MethodGet, url, nil)
			req.Header.Set("Authorization", credential)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			if rec.Code != status {
				t.Fatalf("%s status %d want %d", url, rec.Code, status)
			}
			if status == 200 && rec.Header().Get("Cache-Control") != "no-store" {
				t.Fatal("cacheable regional response")
			}
			return rec.Body.Bytes()
		}
		expires := time.Now().UTC().Add(time.Hour)
		scopes := []string{"read", "mcp:read", "regional:read"}
		if _, _, err := authSvc.CreateSelfServiceAPIKey(ctx, access, user.ID, "regional", scopes, &expires); err == nil {
			t.Fatal("non-admin enrolled regional access")
		}
		if _, _, err := authSvc.CreateAPIKey(ctx, admin.ID, "regional", []string{"regional:read"}, &expires); err == nil {
			t.Fatal("standalone regional scope issued")
		}
		get("Bearer "+session, path, 403)
		get(mint(admin.ID, "read"), path, 403)
		mcpOnly, _, err := authSvc.CreateAPIKey(ctx, admin.ID, "regional MCP", []string{"mcp:read", "regional:read"}, &expires)
		if err != nil {
			t.Fatal(err)
		}
		get("ApiKey "+mcpOnly, path, 401)
		if _, err := a.CallTool(ctx, &sdk.CallToolParams{Name: tool, Arguments: args}); err == nil {
			t.Fatal("ordinary admin key could resolve the regional tool")
		}
		raw, scoped, err := authSvc.CreateAPIKey(ctx, admin.ID, "regional", scopes, &expires)
		if err != nil {
			t.Fatal(err)
		}
		credential := "ApiKey " + raw
		get(credential, path+"?probe_id=x", 400)
		get(credential, "/api/automation/v1/monitors/0/regions", 400)
		get(credential, "/api/automation/v1/monitors/99999999/regions", 404)
		get(credential, fmt.Sprintf("/api/monitors/%d/health", visible.ID), 401)
		session, err := connect(credential)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = session.Close() }()
		listed := func() bool {
			t.Helper()
			list, err := session.ListTools(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			for _, item := range list.Tools {
				if item.Name == tool {
					return item.Annotations != nil && item.Annotations.ReadOnlyHint
				}
			}
			return false
		}
		if !listed() {
			t.Fatal("regional read tool not discoverable")
		}
		params := &sdk.CallToolParams{Name: tool, Arguments: map[string]any{"monitor_id": visible.ID}}
		result, err := session.CallTool(ctx, params)
		if err != nil || result.IsError {
			t.Fatal("regional call failed", err)
		}
		body, err := json.Marshal(result.StructuredContent)
		if err != nil {
			t.Fatal(err)
		}
		var first services.MonitorRegions
		for i, wire := range [][]byte{body, get(credential, path, 200)} {
			var got services.MonitorRegions
			decoder := json.NewDecoder(strings.NewReader(string(wire)))
			decoder.DisallowUnknownFields()
			if err := decoder.Decode(&got); err != nil {
				t.Fatal(err)
			}
			if got.MonitorID != visible.ID || got.Scope != "overall" || got.OverallStatus == nil || *got.OverallStatus != "unknown" || got.AsOf.IsZero() || got.TotalCount != 2 || len(got.Regions) != 2 || got.Truncated || got.FreshCount != 0 {
				t.Fatal("incorrect missing evidence")
			}
			if strings.Contains(string(wire), probe.ID) || strings.Contains(string(wire), "mcp-region") || got.Regions[0].Region == got.Regions[1].Region {
				t.Fatal("leaked or duplicate probe identity")
			}
			for _, r := range got.Regions {
				if !strings.HasPrefix(r.Region, "region-") || r.Status != "unknown" || r.Freshness != "missing" {
					t.Fatal("unexpected regional projection")
				}
			}
			if i == 0 {
				first = got
			} else if !reflect.DeepEqual(first.Regions, got.Regions) {
				t.Fatal("REST/MCP evidence mismatch")
			}
		}
		// Leave read and mcp:read valid. Demotion must remove just the privileged add-on.
		if _, err := f.db.ExecContext(ctx, "UPDATE users SET is_admin=0, can_create_api_keys=1, can_view_all_monitors=1 WHERE id=?", admin.ID); err != nil {
			t.Fatal(err)
		}
		get(credential, path, 403)
		if listed() {
			t.Fatal("demoted owner retained regional tool")
		}
		if _, err := session.CallTool(ctx, params); err == nil {
			t.Fatal("cached regional tool survived demotion")
		}
		if err := authSvc.RevokeAPIKey(ctx, admin.ID, scoped.ID); err != nil {
			t.Fatal(err)
		}
		get(credential, path, 401)
	})
}
