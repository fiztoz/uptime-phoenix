package repository_test

import (
	"embed"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/auth"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/eventbus"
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

// The C2 mutation tools are exercised through the real SDK transport and the
// real router, so registration, authorization and persistence are all
// production code paths.
const mcpAdminExtensionCatalog = `[{"id":"grafana","title":"Grafana","path":"/ext/grafana"},{"id":"kafka","title":"Kafka","path":"/ext/kafka"}]`

var mcpAdminToolNames = []string{
	"phoenix_ack_alert",
	"phoenix_pause_monitor",
	"phoenix_resume_monitor",
	"phoenix_create_maintenance",
	"phoenix_set_extension_access",
}

func TestMCPAdminAPI(t *testing.T) {
	for _, engine := range []string{"sqlite", "mariadb"} {
		t.Run(engine, func(t *testing.T) { verifyMCPAdminAPI(t, engine) })
	}
}

func verifyMCPAdminAPI(t *testing.T, engine string) {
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
	authSvc := services.NewAuthService(repos.users, keys, auth.NewJWTAuthenticator(strings.Repeat("mcp-admin-", 5), 1, repos.users), nil)
	access := services.NewAccessService(repos.users, repos.userPermissions, repos.monitorGroups, repos.monitors)
	admin, err := authSvc.CreateUser(ctx, "mcp-mutator", "SafePassword1", true, true, "UTC", services.UserCapabilities{CanCreateAPIKeys: true})
	if err != nil {
		t.Fatal(err)
	}
	member, err := authSvc.CreateUser(ctx, "mcp-grantee", "SafePassword1", true, false, "UTC", services.UserCapabilities{CanCreateAPIKeys: true})
	if err != nil {
		t.Fatal(err)
	}
	first := createMonitor(t, ctx, repos, admin.ID, "mutator-check")
	second := createMonitor(t, ctx, repos, admin.ID, "mutator-other")
	if err := repos.userPermissions.Grant(ctx, &domain.UserPermission{UserID: member.ID, MonitorID: &first.ID}); err != nil {
		t.Fatal(err)
	}
	ext := handlers.NewExtensionHandlers(mcpAdminExtensionCatalog, access)
	maintenance := services.NewMaintenanceService(repos.maintenance, repos.maintenanceLinks, scheduler.NewCronEvaluator())
	alerts := services.NewAlertService(repos.alerts)
	reads := &phoenixmcp.Reads{
		Access:     access,
		Monitors:   services.NewMonitorService(repos.monitors, eventbus.NewMemoryBus()),
		Heartbeats: services.NewHeartbeatService(repos.heartbeats, nil),
		Alerts:     alerts,
		Regional:   services.NewMonitorRegionalService(services.NewMonitorHealthService(repos.monitors, f.assignments, f.commits, access), f.registry),
		Stats:      services.NewMonitorStatsService(repos.heartbeats, repos.monitors, nil, services.NewAggregateService(repos.heartbeats, repos.monitors, nil)),
		CatalogReads: phoenixmcp.CatalogReads{
			Auth:        authSvc,
			Incidents:   services.NewStatusPageService(repos.statusPages, incidents, nil, repos.statusPageMonitors, repos.monitors, repos.heartbeats, nil),
			Maintenance: maintenance,
			Extensions:  ext,
		},
	}
	router := httppkg.NewRouter(handlers.NewHealthHandlers(func() bool { return true }), handlers.NewAuthHandlers(authSvc), nil, nil, nil,
		nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, ext, authSvc, access, keys, nil, embed.FS{}, httppkg.RouterOptions{MCP: phoenixmcp.NewHandler(reads)}, nil, "")
	ts := httptest.NewServer(router)
	defer ts.Close()

	mint := func(id int64, scope string) (string, *domain.APIKey) {
		t.Helper()
		exp := time.Now().Add(24 * time.Hour)
		key, record, err := authSvc.CreateAPIKey(ctx, id, "mcp-admin", []string{scope}, &exp)
		if err != nil {
			t.Fatal(err)
		}
		return "ApiKey " + key, record
	}
	connect := func(credential string) (*sdk.ClientSession, error) {
		t.Helper()
		c := sdk.NewClient(&sdk.Implementation{Name: "mcp-admin-integration", Version: "1"}, nil)
		return c.Connect(ctx, &sdk.StreamableClientTransport{Endpoint: ts.URL + "/api/mcp", MaxRetries: -1, HTTPClient: &http.Client{Transport: mcpKeyTransport(credential)}}, nil)
	}
	toolsOf := func(s *sdk.ClientSession) []string {
		t.Helper()
		list, err := s.ListTools(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		names := make([]string, 0, len(list.Tools))
		for _, tool := range list.Tools {
			names = append(names, tool.Name)
			if slices.Contains(mcpAdminToolNames, tool.Name) && (tool.Annotations == nil || tool.Annotations.ReadOnlyHint) {
				t.Fatalf("tool %q listed without a mutation annotation", tool.Name)
			}
		}
		slices.Sort(names)
		return names
	}
	hasAdminTools := func(s *sdk.ClientSession) bool {
		t.Helper()
		names := toolsOf(s)
		return slices.ContainsFunc(mcpAdminToolNames, func(want string) bool { return slices.Contains(names, want) })
	}
	call := func(c *sdk.ClientSession, name string, args map[string]any) (string, bool) {
		t.Helper()
		res, err := c.CallTool(ctx, &sdk.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			// An unregistered tool is refused at the protocol layer, which is
			// exactly what a forged call from a non-admin credential gets.
			return err.Error(), true
		}
		data, err := json.Marshal(res.StructuredContent)
		if err != nil {
			t.Fatal(err)
		}
		return string(data), res.IsError
	}
	mustFail := func(c *sdk.ClientSession, name string, args map[string]any) {
		t.Helper()
		if out, failed := call(c, name, args); !failed {
			t.Fatalf("%s unexpectedly succeeded: %s", name, out)
		}
	}

	adminKey, _ := mint(admin.ID, "mcp")
	operator, err := connect(adminKey)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = operator.Close() }()
	if !hasAdminTools(operator) {
		t.Fatal("admin tools absent for an admin owned mcp key")
	}

	// A non-admin key and an admin read-only key never see the mutation tools,
	// and a forged call to an unregistered tool name is refused.
	memberKey, _ := mint(member.ID, "mcp")
	grantee, err := connect(memberKey)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = grantee.Close() }()
	if hasAdminTools(grantee) {
		t.Fatal("admin tools exposed to a non-admin key")
	}
	for _, name := range append(slices.Clone(mcpAdminToolNames), "phoenix_delete_monitor") {
		mustFail(grantee, name, map[string]any{"monitor_id": first.ID, "alert_id": 1, "title": "x", "end": time.Now().UTC().Add(time.Hour).Format(time.RFC3339)})
	}
	readOnlyAdminKey, _ := mint(admin.ID, "mcp:read")
	readOnlyOperator, err := connect(readOnlyAdminKey)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = readOnlyOperator.Close() }()
	if hasAdminTools(readOnlyOperator) {
		t.Fatal("admin tools exposed to a mcp:read key")
	}
	mustFail(readOnlyOperator, "phoenix_pause_monitor", map[string]any{"monitor_id": first.ID})

	// --- phoenix_ack_alert -------------------------------------------------
	at := time.Now().UTC().Truncate(time.Second)
	fired, err := alerts.OpenOnDown(ctx, first, at)
	if err != nil {
		t.Fatal(err)
	}
	other, err := alerts.OpenOnDown(ctx, second, at)
	if err != nil {
		t.Fatal(err)
	}
	out, failed := call(operator, "phoenix_ack_alert", map[string]any{"alert_id": fired.ID})
	if failed {
		t.Fatalf("ack failed: %s", out)
	}
	var acked struct {
		ID      int64      `json:"id"`
		Monitor int64      `json:"monitor_id"`
		Status  string     `json:"status"`
		AckedAt *time.Time `json:"acked_at"`
		AckedBy *int64     `json:"acked_by"`
	}
	if err := json.Unmarshal([]byte(out), &acked); err != nil {
		t.Fatal(err)
	}
	if acked.ID != fired.ID || acked.Monitor != first.ID || acked.Status != string(domain.AlertStatusAcked) || acked.AckedAt == nil || acked.AckedBy == nil || *acked.AckedBy != admin.ID {
		t.Fatalf("ack response: %s", out)
	}
	stored, err := repos.alerts.GetByID(ctx, fired.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Status != domain.AlertStatusAcked || stored.AckedByUserID == nil || *stored.AckedByUserID != admin.ID || stored.AckedAt == nil {
		t.Fatalf("ack not persisted: %+v", stored)
	}
	// Repeating the acknowledgement is a no-op that keeps the original actor and
	// instant rather than re-stamping the alert.
	firstAckAt := stored.AckedAt.UTC()
	time.Sleep(2 * time.Millisecond)
	if again, failed := call(operator, "phoenix_ack_alert", map[string]any{"alert_id": fired.ID}); failed {
		t.Fatalf("repeat ack refused: %s", again)
	}
	repeat, err := repos.alerts.GetByID(ctx, fired.ID)
	if err != nil {
		t.Fatal(err)
	}
	if repeat.Status != domain.AlertStatusAcked || repeat.AckedAt == nil || !repeat.AckedAt.UTC().Equal(firstAckAt) {
		t.Fatalf("repeat ack re-stamped the alert: %+v", repeat)
	}
	// A resolved alert conflicts with the acknowledgement, and an unknown id is
	// reported as not found rather than confirming it once existed.
	if err := alerts.ResolveOpen(ctx, second.ID, at.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	mustFail(operator, "phoenix_ack_alert", map[string]any{"alert_id": other.ID})
	mustFail(operator, "phoenix_ack_alert", map[string]any{"alert_id": 900001})
	mustFail(operator, "phoenix_ack_alert", map[string]any{"alert_id": 0})

	// --- phoenix_pause_monitor / phoenix_resume_monitor --------------------
	out, failed = call(operator, "phoenix_pause_monitor", map[string]any{"monitor_id": first.ID})
	if failed || !strings.Contains(out, `"active":false`) || !strings.Contains(out, "mutator-check") {
		t.Fatalf("pause: %s %v", out, failed)
	}
	paused, err := repos.monitors.GetByID(ctx, first.ID)
	if err != nil {
		t.Fatal(err)
	}
	if paused.Active {
		t.Fatal("pause not persisted")
	}
	// Only the active flag may change: pausing must not rewrite scheduling or
	// configuration fields the caller never supplied.
	if paused.Name != first.Name || paused.Interval != first.Interval || paused.Timeout != first.Timeout || paused.Type != first.Type {
		t.Fatalf("pause rewrote monitor fields: %+v", paused)
	}
	if out, failed = call(operator, "phoenix_pause_monitor", map[string]any{"monitor_id": first.ID}); failed || !strings.Contains(out, `"active":false`) {
		t.Fatalf("repeat pause: %s %v", out, failed)
	}
	out, failed = call(operator, "phoenix_resume_monitor", map[string]any{"monitor_id": first.ID})
	if failed || !strings.Contains(out, `"active":true`) {
		t.Fatalf("resume: %s %v", out, failed)
	}
	resumed, err := repos.monitors.GetByID(ctx, first.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !resumed.Active {
		t.Fatal("resume not persisted")
	}
	mustFail(operator, "phoenix_pause_monitor", map[string]any{"monitor_id": 900002})
	mustFail(operator, "phoenix_pause_monitor", map[string]any{"monitor_id": 0})
	mustFail(operator, "phoenix_resume_monitor", map[string]any{"monitor_id": 900002})

	// --- phoenix_create_maintenance ---------------------------------------
	now := time.Now().UTC()
	window := func(start time.Time, end time.Time, ids ...int64) map[string]any {
		args := map[string]any{"title": "Planned upgrade", "end": end.Format(time.RFC3339)}
		if !start.IsZero() {
			args["start"] = start.Format(time.RFC3339)
		}
		if len(ids) > 0 {
			args["monitor_ids"] = ids
		}
		return args
	}
	// Every bound is enforced before anything is written, so a rejected call
	// leaves no window behind that could suppress alerts.
	before, err := repos.maintenance.ListAll(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for name, args := range map[string]map[string]any{
		"no end":          {"title": "Planned upgrade"},
		"empty title":     {"title": "  ", "end": now.Add(time.Hour).Format(time.RFC3339)},
		"inverted window": window(now.Add(2*time.Hour), now.Add(time.Hour)),
		"over 24h":        window(now, now.Add(25*time.Hour)),
		"past start":      window(now.Add(-2*time.Hour), now.Add(time.Hour)),
		"over 30d ahead":  window(now.Add(31*24*time.Hour), now.Add(31*24*time.Hour+time.Hour)),
		"unknown monitor": window(now, now.Add(time.Hour), 900003),
		"zero monitor":    window(now, now.Add(time.Hour), 0),
	} {
		if out, failed := call(operator, "phoenix_create_maintenance", args); !failed {
			t.Fatalf("%s window accepted: %s", name, out)
		}
	}
	after, err := repos.maintenance.ListAll(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != len(before) {
		t.Fatalf("rejected windows persisted: %d -> %d", len(before), len(after))
	}
	out, failed = call(operator, "phoenix_create_maintenance", window(time.Time{}, now.Add(time.Hour), first.ID, second.ID, second.ID))
	if failed {
		t.Fatalf("maintenance create: %s", out)
	}
	var created struct {
		ID         int64   `json:"id"`
		Title      string  `json:"title"`
		Start      string  `json:"start"`
		End        string  `json:"end"`
		MonitorIDs []int64 `json:"monitor_ids"`
	}
	if err := json.Unmarshal([]byte(out), &created); err != nil {
		t.Fatal(err)
	}
	if created.ID == 0 || created.Title != "Planned upgrade" || !slices.Equal(created.MonitorIDs, []int64{first.ID, second.ID}) {
		t.Fatalf("maintenance response: %s", out)
	}
	storedWindow, err := repos.maintenance.GetByID(ctx, created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if storedWindow.UserID != admin.ID || storedWindow.Strategy != "single" || storedWindow.Timezone != "UTC" || !storedWindow.Active || !storedWindow.EndDate.After(storedWindow.StartDate) {
		t.Fatalf("maintenance not persisted: %+v", storedWindow)
	}
	links, err := repos.maintenanceLinks.ListByMaintenance(ctx, created.ID)
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(links)
	wantLinks := []int64{first.ID, second.ID}
	slices.Sort(wantLinks)
	if !slices.Equal(links, wantLinks) {
		t.Fatalf("maintenance links %v", links)
	}
	// The load-bearing effect: the scheduler and dispatcher consult IsActive.
	active, err := maintenance.IsActive(ctx, first.ID)
	if err != nil || !active {
		t.Fatalf("window does not suppress alerts: %v %v", active, err)
	}
	// A window with no monitors suppresses nothing, and success must not imply
	// otherwise.
	out, failed = call(operator, "phoenix_create_maintenance", window(time.Time{}, now.Add(time.Hour)))
	if failed {
		t.Fatalf("empty maintenance create: %s", out)
	}
	var empty struct {
		ID         int64   `json:"id"`
		MonitorIDs []int64 `json:"monitor_ids"`
	}
	if err := json.Unmarshal([]byte(out), &empty); err != nil {
		t.Fatal(err)
	}
	if len(empty.MonitorIDs) != 0 {
		t.Fatalf("empty window links: %s", out)
	}
	if active, err := maintenance.IsActive(ctx, second.ID); err != nil {
		t.Fatal(err)
	} else if !active {
		t.Fatal("populated window stopped suppressing after the empty one")
	}

	// --- phoenix_set_extension_access --------------------------------------
	if err := access.ReplaceExtensionAccess(ctx, admin.ID, member.ID, []domain.ExtensionGrant{{ExtensionID: "grafana", Level: domain.ExtensionView}}); err != nil {
		t.Fatal(err)
	}
	out, failed = call(operator, "phoenix_set_extension_access", map[string]any{"user_id": member.ID, "extension_id": "kafka", "level": "write"})
	if failed {
		t.Fatalf("grant: %s", out)
	}
	var granted struct {
		UserID        int64  `json:"user_id"`
		ExtensionID   string `json:"extension_id"`
		Level         string `json:"level"`
		WildcardLevel string `json:"wildcard_level"`
		Grants        []struct {
			ExtensionID string `json:"extension_id"`
			Level       string `json:"level"`
		} `json:"grants"`
	}
	if err := json.Unmarshal([]byte(out), &granted); err != nil {
		t.Fatal(err)
	}
	if granted.UserID != member.ID || granted.ExtensionID != "kafka" || granted.Level != "write" || granted.WildcardLevel != "none" || len(granted.Grants) != 2 {
		t.Fatalf("grant response: %s", out)
	}
	grants, err := access.ListExtensionAccess(ctx, admin.ID, member.ID)
	if err != nil {
		t.Fatal(err)
	}
	levels := make(map[string]domain.ExtensionLevel, len(grants))
	for _, g := range grants {
		levels[g.ExtensionID] = g.Level
		if g.ExtensionID == "kafka" && g.GrantedBy != admin.ID {
			t.Fatalf("grant actor not recorded: %+v", g)
		}
	}
	// The other grant survives unchanged; setting one entry is not a reset.
	if levels["kafka"] != domain.ExtensionWrite || levels["grafana"] != domain.ExtensionView || len(grants) != 2 {
		t.Fatalf("grants after set: %+v", grants)
	}
	mustFail(operator, "phoenix_set_extension_access", map[string]any{"user_id": member.ID, "extension_id": "kafka", "level": "superuser"})
	mustFail(operator, "phoenix_set_extension_access", map[string]any{"user_id": member.ID, "extension_id": "not-deployed", "level": "view"})
	mustFail(operator, "phoenix_set_extension_access", map[string]any{"user_id": 900004, "extension_id": "kafka", "level": "view"})
	if levels2, err := access.ListExtensionAccess(ctx, admin.ID, member.ID); err != nil || len(levels2) != 2 {
		t.Fatalf("rejected grants changed state: %+v %v", levels2, err)
	}
	out, failed = call(operator, "phoenix_set_extension_access", map[string]any{"user_id": member.ID, "extension_id": "kafka", "level": "none"})
	if failed || !strings.Contains(out, `"level":"none"`) {
		t.Fatalf("revoke: %s %v", out, failed)
	}
	if grants, err = access.ListExtensionAccess(ctx, admin.ID, member.ID); err != nil || len(grants) != 1 || grants[0].ExtensionID != "grafana" {
		t.Fatalf("revoke left %+v %v", grants, err)
	}

	// --- demotion and key revocation --------------------------------------
	demoted, err := repos.users.GetByID(ctx, admin.ID)
	if err != nil {
		t.Fatal(err)
	}
	demoted.IsAdmin = false
	if err := repos.users.Update(ctx, demoted); err != nil {
		t.Fatal(err)
	}
	// The server is rebuilt per request, so the next list already reflects the
	// demotion without any cached claim.
	if hasAdminTools(operator) {
		t.Fatal("demoted administrator still sees mutation tools")
	}
	mustFail(operator, "phoenix_pause_monitor", map[string]any{"monitor_id": first.ID})
	demoted.IsAdmin = true
	if err := repos.users.Update(ctx, demoted); err != nil {
		t.Fatal(err)
	}
	if !hasAdminTools(operator) {
		t.Fatal("re-promoted administrator lost mutation tools")
	}
	revokedKey, record := mint(admin.ID, "mcp")
	revoking, err := connect(revokedKey)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = revoking.Close() }()
	if !hasAdminTools(revoking) {
		t.Fatal("fresh admin key lacks mutation tools")
	}
	if err := keys.Delete(ctx, record.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := connect(revokedKey); err == nil {
		t.Fatal("revoked key still admitted")
	}
}
