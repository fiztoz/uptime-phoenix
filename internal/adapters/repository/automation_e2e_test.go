package repository_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"embed"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/auth"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/checker"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/eventbus"
	httppkg "github.com/fiztoz/uptime-phoenix/internal/adapters/http"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/http/handlers"
	phoenixmcp "github.com/fiztoz/uptime-phoenix/internal/adapters/mcp"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository/mariadb"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository/sqlite"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/scheduler"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

// TestAutomationEndToEnd is the L01 exit test. It drives MCP write access the
// way a person and an agent would: the owner enrolls a key with a passkey
// through the session routes, the key prepares plans through the real MCP SDK
// and the REST route, and the owner reviews, approves or cancels them. Every
// call goes through the production router, services and database, and the
// passkey answers are real ES256 signatures checked by the WebAuthn adapter.
func TestAutomationEndToEnd(t *testing.T) {
	for _, engine := range []string{"sqlite", "mariadb"} {
		t.Run(engine, func(t *testing.T) { verifyAutomationEndToEnd(t, engine) })
	}
}

// e2ePasskey is a software ES256 authenticator registered for the owner.
type e2ePasskey struct {
	key     *ecdsa.PrivateKey
	id      []byte
	counter uint32
}

func newE2EPasskey(t *testing.T) *e2ePasskey {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	id := make([]byte, 16)
	if _, err := rand.Read(id); err != nil {
		t.Fatal(err)
	}
	return &e2ePasskey{key: key, id: id}
}

// coseKey hand-encodes the COSE EC2 public key {1:2, 3:-7, -1:1, -2:x, -3:y}.
func (p *e2ePasskey) coseKey(t *testing.T) []byte {
	t.Helper()
	point, err := p.key.PublicKey.Bytes()
	if err != nil || len(point) != 65 {
		t.Fatalf("encode public key: %v", err)
	}
	out := []byte{0xa5, 0x01, 0x02, 0x03, 0x26, 0x20, 0x01, 0x21, 0x58, 0x20}
	out = append(out, point[1:33]...)
	out = append(out, 0x22, 0x58, 0x20)
	return append(out, point[33:]...)
}

// answer signs a user-verified assertion for the challenge in options, the
// publicKey object a begin route returned, with a fresh signature counter.
func (p *e2ePasskey) answer(t *testing.T, options json.RawMessage) json.RawMessage {
	t.Helper()
	var opts struct {
		Challenge        string `json:"challenge"`
		UserVerification string `json:"userVerification"`
	}
	if err := json.Unmarshal(options, &opts); err != nil || opts.Challenge == "" {
		t.Fatalf("passkey options without a challenge: %s (%v)", options, err)
	}
	if opts.UserVerification != "required" {
		t.Fatalf("passkey options must require user verification: %s", options)
	}
	p.counter++
	rpHash := sha256.Sum256([]byte("localhost"))
	authData := append(rpHash[:], 0x05) // user present and user verified
	authData = binary.BigEndian.AppendUint32(authData, p.counter)
	clientData, err := json.Marshal(map[string]any{
		"type": "webauthn.get", "challenge": opts.Challenge, "origin": "http://localhost:3000", "crossOrigin": false,
	})
	if err != nil {
		t.Fatal(err)
	}
	clientHash := sha256.Sum256(clientData)
	signed := sha256.Sum256(append(append([]byte{}, authData...), clientHash[:]...))
	sig, err := ecdsa.SignASN1(rand.Reader, p.key, signed[:])
	if err != nil {
		t.Fatal(err)
	}
	b64 := base64.RawURLEncoding.EncodeToString
	body, err := json.Marshal(map[string]any{
		"id": b64(p.id), "rawId": b64(p.id), "type": "public-key",
		"response": map[string]string{
			"clientDataJSON": b64(clientData), "authenticatorData": b64(authData), "signature": b64(sig),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return body
}

// e2eBus records the events published after a commit.
type e2eBus struct {
	mu     sync.Mutex
	events []ports.Event
}

func (b *e2eBus) Publish(_ context.Context, e ports.Event) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.events = append(b.events, e)
	return nil
}
func (b *e2eBus) Subscribe(string) <-chan ports.Event { return nil }
func (b *e2eBus) Close()                              {}

func (b *e2eBus) updates() []int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	ids := make([]int64, 0, len(b.events))
	for _, e := range b.events {
		if e.Type != "monitor.update" {
			continue
		}
		if m, ok := e.Payload.(*domain.Monitor); ok {
			ids = append(ids, m.ID)
		} else {
			ids = append(ids, -1)
		}
	}
	return ids
}

// e2ePlan is the plan as a key sees it, over MCP or REST.
type e2ePlan struct {
	OperationID string         `json:"operation_id"`
	State       string         `json:"state"`
	Replay      bool           `json:"replay"`
	GroupID     int64          `json:"group_id"`
	Changes     map[string]any `json:"changes"`
	ReviewPath  string         `json:"review_path"`
	MonitorID   int64          `json:"monitor_id"`
}

func verifyAutomationEndToEnd(t *testing.T, engine string) {
	ctx := t.Context()
	f := newProbeRegistryFixture(t, engine)
	var repos repositorySet
	var keys ports.APIKeyRepository
	var creds ports.WebAuthnCredentialRepository
	var incidents ports.IncidentRepository
	if engine == "sqlite" {
		r := sqlite.NewRepository(f.db)
		repos, keys, creds, incidents = sqliteRepositorySet(r), r.APIKeyRepo, r.WebAuthnCredentialRepo, r.IncidentRepo
	} else {
		r := mariadb.NewRepository(f.db)
		repos, keys, creds, incidents = mariadbRepositorySet(r), r.APIKeyRepo, r.WebAuthnCredentialRepo, r.IncidentRepo
	}
	must := func(t *testing.T, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	count := func(t *testing.T, query string, args ...any) int64 {
		t.Helper()
		var n int64
		must(t, f.db.NewRaw(query, args...).Scan(ctx, &n))
		return n
	}
	exec := func(t *testing.T, query string, args ...any) {
		t.Helper()
		_, err := f.db.ExecContext(ctx, query, args...)
		must(t, err)
	}

	jwt := auth.NewJWTAuthenticator(strings.Repeat("automation-e2e-", 4), 1, repos.users)
	authSvc := services.NewAuthService(repos.users, keys, jwt, nil)
	access := services.NewAccessService(repos.users, repos.userPermissions, repos.monitorGroups, repos.monitors)
	suffix := engine + "-" + strings.ToLower(rand.Text()[:8])
	owner, err := authSvc.CreateUser(ctx, "automation-owner-"+suffix, "SafePassword1", true, true, "UTC", services.UserCapabilities{CanCreateAPIKeys: true})
	must(t, err)
	session, err := jwt.IssueSession(ctx, owner.ID)
	must(t, err)
	passkey := newE2EPasskey(t)
	must(t, creds.Create(ctx, &domain.WebAuthnCredential{
		UserID: owner.ID, CredentialID: passkey.id, PublicKey: passkey.coseKey(t), Flags: 0x05, FlagsKnown: true, Name: "e2e",
	}))
	folder := &domain.MonitorGroup{UserID: owner.ID, Name: "enrolled-" + suffix}
	must(t, repos.monitorGroups.Create(ctx, folder))
	other := &domain.MonitorGroup{UserID: owner.ID, Name: "not-enrolled-" + suffix}
	must(t, repos.monitorGroups.Create(ctx, other))
	alerting := &domain.Notification{UserID: owner.ID, Name: "default-" + suffix, Type: "webhook", Active: true, IsDefault: true,
		Config: map[string]any{"url": "https://hooks.example.com/phoenix"}}
	must(t, repos.notifications.Create(ctx, alerting))

	provider, err := auth.NewWebAuthnProvider(auth.WebAuthnConfig{
		RPID: "localhost", RPDisplayName: "Phoenix", RPOrigins: []string{"http://localhost:3000"},
	})
	must(t, err)
	store := repository.NewAutomationStore(f.db)
	bus := &e2eBus{}
	ext := handlers.NewExtensionHandlers(mcpAdminExtensionCatalog, access)
	maintenance := services.NewMaintenanceService(repos.maintenance, repos.maintenanceLinks, scheduler.NewCronEvaluator())

	// serve wires the server exactly as bootstrap does, with the feature
	// switched on or off, over the same database.
	serve := func(enabled bool) *httptest.Server {
		proposals := services.NewAutomationProposals(repos.users, store, store, repos.monitorGroups, access, nil).
			WithConfigValidator(checker.ValidateConfig)
		approval := services.NewAutomationApproval(repos.users, creds, provider, store, store, services.SystemClock()).
			WithApplier(store, bus, access).WithConfigValidator(checker.ValidateConfig)
		reads := &phoenixmcp.Reads{
			Access:     access,
			Monitors:   services.NewMonitorService(repos.monitors, eventbus.NewMemoryBus()),
			Heartbeats: services.NewHeartbeatService(repos.heartbeats, nil),
			Alerts:     services.NewAlertService(repos.alerts),
			Regional:   services.NewMonitorRegionalService(services.NewMonitorHealthService(repos.monitors, f.assignments, f.commits, access), f.registry),
			Stats:      services.NewMonitorStatsService(repos.heartbeats, repos.monitors, nil, services.NewAggregateService(repos.heartbeats, repos.monitors, nil)),
			CatalogReads: phoenixmcp.CatalogReads{
				Auth:        authSvc,
				Incidents:   services.NewStatusPageService(repos.statusPages, incidents, nil, repos.statusPageMonitors, repos.monitors, repos.heartbeats, nil),
				Maintenance: maintenance,
				Extensions:  ext,
			},
			Automation: proposals, AutomationEnabled: enabled,
		}
		opts := httppkg.RouterOptions{
			MCP: phoenixmcp.NewHandler(reads),
			Automation: handlers.NewAutomationHandlers(enabled,
				services.NewAutomationEnrollments(repos.users, creds, provider, store, store, repos.monitorGroups, access, nil),
				services.NewAutomationReviews(store, approval)),
			AutomationREST: handlers.NewAutomationRESTHandlers(enabled, proposals),
		}
		router := httppkg.NewRouter(handlers.NewHealthHandlers(func() bool { return true }), handlers.NewAuthHandlers(authSvc), nil, nil, nil,
			nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, ext, authSvc, access, keys, nil, embed.FS{}, opts, nil, "")
		ts := httptest.NewServer(router)
		t.Cleanup(ts.Close)
		return ts
	}
	on := serve(true)

	sessionAuth := "Bearer " + session
	request := func(t *testing.T, ts *httptest.Server, method, path, credential string, body any) (int, []byte) {
		t.Helper()
		var reader io.Reader
		if body != nil {
			raw, err := json.Marshal(body)
			must(t, err)
			reader = bytes.NewReader(raw)
		}
		req, err := http.NewRequestWithContext(ctx, method, ts.URL+path, reader)
		must(t, err)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if credential != "" {
			req.Header.Set("Authorization", credential)
		}
		res, err := ts.Client().Do(req)
		must(t, err)
		defer func() { _ = res.Body.Close() }()
		out, err := io.ReadAll(res.Body)
		must(t, err)
		return res.StatusCode, out
	}
	decode := func(t *testing.T, raw []byte, into any) {
		t.Helper()
		if err := json.Unmarshal(raw, into); err != nil {
			t.Fatalf("decode %s: %v", raw, err)
		}
	}
	connect := func(t *testing.T, ts *httptest.Server, credential string) *sdk.ClientSession {
		t.Helper()
		c := sdk.NewClient(&sdk.Implementation{Name: "automation-e2e", Version: "1"}, nil)
		s, err := c.Connect(ctx, &sdk.StreamableClientTransport{Endpoint: ts.URL + "/api/mcp", MaxRetries: -1,
			HTTPClient: &http.Client{Transport: mcpKeyTransport(credential)}}, nil)
		must(t, err)
		t.Cleanup(func() { _ = s.Close() })
		return s
	}
	tools := func(t *testing.T, s *sdk.ClientSession) []string {
		t.Helper()
		list, err := s.ListTools(ctx, nil)
		must(t, err)
		names := make([]string, 0, len(list.Tools))
		for _, tool := range list.Tools {
			names = append(names, tool.Name)
		}
		return names
	}
	// callTool returns the plan, or the refusal text when the tool fails.
	callTool := func(t *testing.T, s *sdk.ClientSession, name string, args map[string]any) (e2ePlan, string) {
		t.Helper()
		res, err := s.CallTool(ctx, &sdk.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			return e2ePlan{}, err.Error()
		}
		if res.IsError {
			var text strings.Builder
			for _, c := range res.Content {
				if tc, ok := c.(*sdk.TextContent); ok {
					text.WriteString(tc.Text)
				}
			}
			return e2ePlan{}, "tool error: " + text.String()
		}
		raw, err := json.Marshal(res.StructuredContent)
		must(t, err)
		var plan e2ePlan
		decode(t, raw, &plan)
		return plan, ""
	}
	monitorArgs := func(request, name, url string, group int64) map[string]any {
		return map[string]any{"request_id": request, "group_id": group, "name": name, "url": url, "interval": 120}
	}
	monitorsNamed := func(t *testing.T, name string) int64 {
		t.Helper()
		return count(t, "SELECT COUNT(*) FROM monitors WHERE name=?", name)
	}
	planState := func(t *testing.T, id string) string {
		t.Helper()
		var state string
		must(t, f.db.NewRaw("SELECT state FROM automation_operations WHERE operation_id=?", id).Scan(ctx, &state))
		return state
	}
	type passkeyBegin struct {
		PublicKey json.RawMessage `json:"publicKey"`
	}
	// approve runs one passkey approval ceremony and returns the finish answer.
	approve := func(t *testing.T, ts *httptest.Server, id string) (int, []byte) {
		t.Helper()
		code, raw := request(t, ts, http.MethodPost, "/api/automation/operations/"+id+"/approve/begin", sessionAuth, nil)
		if code != http.StatusOK {
			return code, raw
		}
		var begin passkeyBegin
		decode(t, raw, &begin)
		return request(t, ts, http.MethodPost, "/api/automation/operations/"+id+"/approve/finish", sessionAuth,
			map[string]any{"credential": passkey.answer(t, begin.PublicKey)})
	}

	var (
		keyAuth      string
		enrollmentID int64
		mcpPlan      e2ePlan
		monitorID    int64
	)
	mcpName := "e2e-mcp-" + suffix
	restName := "e2e-rest-" + suffix

	t.Run("Enroll", func(t *testing.T) {
		code, raw := request(t, on, http.MethodGet, "/api/automation/enrollments", sessionAuth, nil)
		var list handlers.AutomationEnrollmentListResponse
		decode(t, raw, &list)
		if code != http.StatusOK || !list.Enabled || len(list.Enrollments) != 0 {
			t.Fatalf("enrollment list before enrolling: %d %s", code, raw)
		}
		choice := map[string]any{"name": "agent-" + suffix, "group_ids": []int64{folder.ID}, "days": 7}
		code, raw = request(t, on, http.MethodPost, "/api/automation/enrollments/begin", sessionAuth, choice)
		if code != http.StatusOK {
			t.Fatalf("begin enrollment: %d %s", code, raw)
		}
		var begin passkeyBegin
		decode(t, raw, &begin)
		// The passkey answer is bound to the folders chosen at begin.
		widened := map[string]any{"name": choice["name"], "group_ids": []int64{folder.ID, other.ID}, "days": 7,
			"credential": passkey.answer(t, begin.PublicKey)}
		if code, raw := request(t, on, http.MethodPost, "/api/automation/enrollments/finish", sessionAuth, widened); code == http.StatusCreated {
			t.Fatalf("an answer for one folder enrolled two: %s", raw)
		}
		code, raw = request(t, on, http.MethodPost, "/api/automation/enrollments/begin", sessionAuth, choice)
		if code != http.StatusOK {
			t.Fatalf("begin enrollment again: %d %s", code, raw)
		}
		decode(t, raw, &begin)
		finish := map[string]any{"name": choice["name"], "group_ids": choice["group_ids"], "days": 7,
			"credential": passkey.answer(t, begin.PublicKey)}
		code, raw = request(t, on, http.MethodPost, "/api/automation/enrollments/finish", sessionAuth, finish)
		if code != http.StatusCreated {
			t.Fatalf("finish enrollment: %d %s", code, raw)
		}
		var enrolled handlers.AutomationEnrollResponse
		decode(t, raw, &enrolled)
		if enrolled.Key == "" || !slices.Equal(enrolled.Enrollment.GroupIDs, []int64{folder.ID}) {
			t.Fatalf("unexpected enrollment: %s", raw)
		}
		keyAuth, enrollmentID = "ApiKey "+enrolled.Key, enrolled.Enrollment.ID
		if count(t, "SELECT COUNT(*) FROM automation_enrollments WHERE owner_id=?", owner.ID) != 1 {
			t.Fatal("the refused answer left an enrollment behind")
		}
		// The key itself can never reach the session-only routes.
		if code, _ := request(t, on, http.MethodGet, "/api/automation/enrollments", keyAuth, nil); code != http.StatusUnauthorized {
			t.Fatalf("an API key listed enrollments: %d", code)
		}
	})

	t.Run("PrepareOverMCP", func(t *testing.T) {
		s := connect(t, on, keyAuth)
		names := tools(t, s)
		if !slices.Contains(names, "phoenix_prepare_create_monitor") || !slices.Contains(names, "phoenix_get_plan") {
			t.Fatalf("enrolled key misses the plan tools: %v", names)
		}
		if slices.ContainsFunc(mcpAdminToolNames, func(n string) bool { return slices.Contains(names, n) }) {
			t.Fatalf("enrolled key lists the older admin tools: %v", names)
		}
		args := monitorArgs("e2e-mcp-1", mcpName, "https://status.example.com/health", folder.ID)
		plan, refused := callTool(t, s, "phoenix_prepare_create_monitor", args)
		if refused != "" || plan.State != string(domain.OperationPending) || plan.Replay || plan.GroupID != folder.ID ||
			plan.ReviewPath != "/automation/operations/"+plan.OperationID || plan.Changes["url"] != "https://status.example.com/health" {
			t.Fatalf("prepare over MCP: %+v %s", plan, refused)
		}
		mcpPlan = plan
		// A retry after a lost response returns the same plan.
		again, refused := callTool(t, s, "phoenix_prepare_create_monitor", args)
		if refused != "" || again.OperationID != plan.OperationID || !again.Replay {
			t.Fatalf("replay over MCP: %+v %s", again, refused)
		}
		for name, bad := range map[string]map[string]any{
			"query string":   monitorArgs("e2e-mcp-query", mcpName+"-q", "https://status.example.com/health?token=abc", folder.ID),
			"other folder":   monitorArgs("e2e-mcp-other", mcpName+"-o", "https://status.example.com/health", other.ID),
			"user info":      monitorArgs("e2e-mcp-user", mcpName+"-u", "https://user:pass@status.example.com/health", folder.ID),
			"reused request": monitorArgs("e2e-mcp-1", mcpName+"-r", "https://status.example.com/other", folder.ID),
		} {
			if got, refused := callTool(t, s, "phoenix_prepare_create_monitor", bad); refused == "" {
				t.Fatalf("%s was accepted: %+v", name, got)
			}
		}
		if monitorsNamed(t, mcpName) != 0 || len(bus.updates()) != 0 {
			t.Fatal("preparing a plan changed something")
		}
	})

	t.Run("ReviewAndApprove", func(t *testing.T) {
		path := "/api/automation/operations/" + mcpPlan.OperationID
		code, raw := request(t, on, http.MethodGet, path, sessionAuth, nil)
		var review handlers.AutomationPlanResponse
		decode(t, raw, &review)
		if code != http.StatusOK || review.State != string(domain.OperationPending) || !review.CanApprove ||
			review.GroupID == nil || *review.GroupID != folder.ID || !strings.Contains(string(review.Changes), mcpName) {
			t.Fatalf("owner review: %d %s", code, raw)
		}
		// The link alone grants nothing: the key cannot review or approve.
		if code, _ := request(t, on, http.MethodGet, path, keyAuth, nil); code != http.StatusUnauthorized {
			t.Fatalf("an API key read the review: %d", code)
		}
		if code, _ := request(t, on, http.MethodPost, path+"/approve/begin", keyAuth, nil); code != http.StatusUnauthorized {
			t.Fatalf("an API key began an approval: %d", code)
		}
		code, raw = approve(t, on, mcpPlan.OperationID)
		if code != http.StatusOK {
			t.Fatalf("approve: %d %s", code, raw)
		}
		var receipt handlers.AutomationApproveResponse
		decode(t, raw, &receipt)
		monitorID = receipt.MonitorID
		if monitorID <= 0 || receipt.OperationID != mcpPlan.OperationID {
			t.Fatalf("receipt: %s", raw)
		}

		// The stored monitor, not the preview: paused, in the enrolled
		// folder, owned by the approver, with the URL the key proposed.
		m, err := repos.monitors.GetByID(ctx, monitorID)
		must(t, err)
		if m.Active || m.Name != mcpName || m.Type != "http" || m.UserID != owner.ID || m.GroupID == nil || *m.GroupID != folder.ID ||
			m.Config["url"] != "https://status.example.com/health" || m.Interval != 120 {
			t.Fatalf("created monitor: %+v", m)
		}
		active, err := repos.monitors.ListActive(ctx)
		must(t, err)
		if slices.ContainsFunc(active, func(a *domain.Monitor) bool { return a.ID == monitorID }) {
			t.Fatal("a paused monitor is in the scheduler's active list")
		}
		if count(t, "SELECT COUNT(*) FROM heartbeats WHERE monitor_id=?", monitorID) != 0 {
			t.Fatal("a paused monitor has checks")
		}
		// Its links: the owner's grant, the default notification, the local
		// probe assignment and one audit record.
		if count(t, "SELECT COUNT(*) FROM user_permissions WHERE user_id=? AND monitor_id=?", owner.ID, monitorID) != 1 ||
			count(t, "SELECT COUNT(*) FROM monitor_notification WHERE monitor_id=? AND notification_id=?", monitorID, alerting.ID) != 1 ||
			count(t, "SELECT COUNT(*) FROM monitor_probe_assignment_sets WHERE monitor_id=?", monitorID) != 1 ||
			count(t, "SELECT COUNT(*) FROM automation_audit WHERE operation_id=? AND origin='mcp' AND result_monitor_id=?", mcpPlan.OperationID, monitorID) != 1 {
			t.Fatal("the created monitor is missing a link or its audit record")
		}
		if got := bus.updates(); !slices.Equal(got, []int64{monitorID}) {
			t.Fatalf("post-commit events: %v", got)
		}
		// The key reads the outcome over MCP and REST.
		s := connect(t, on, keyAuth)
		plan, refused := callTool(t, s, "phoenix_get_plan", map[string]any{"operation_id": mcpPlan.OperationID})
		if refused != "" || plan.State != string(domain.OperationApplied) || plan.MonitorID != monitorID {
			t.Fatalf("plan over MCP after approval: %+v %s", plan, refused)
		}
		code, raw = request(t, on, http.MethodGet, "/api/automation/v1/plans/"+mcpPlan.OperationID, keyAuth, nil)
		var rest handlers.AutomationRESTPlanResponse
		decode(t, raw, &rest)
		if code != http.StatusOK || rest.State != string(domain.OperationApplied) || rest.MonitorID != monitorID {
			t.Fatalf("plan over REST after approval: %d %s", code, raw)
		}
	})

	t.Run("LostResponse", func(t *testing.T) {
		// The owner's approval answer is lost and the browser tries again.
		code, raw := approve(t, on, mcpPlan.OperationID)
		if code != http.StatusConflict {
			t.Fatalf("second approval: %d %s", code, raw)
		}
		// The agent's prepare answer is lost and it retries the same request.
		s := connect(t, on, keyAuth)
		plan, refused := callTool(t, s, "phoenix_prepare_create_monitor",
			monitorArgs("e2e-mcp-1", mcpName, "https://status.example.com/health", folder.ID))
		if refused != "" || plan.OperationID != mcpPlan.OperationID || !plan.Replay || plan.MonitorID != monitorID {
			t.Fatalf("replay after approval: %+v %s", plan, refused)
		}
		if monitorsNamed(t, mcpName) != 1 || len(bus.updates()) != 1 {
			t.Fatal("a retry created a second monitor or event")
		}
	})

	t.Run("PrepareOverRESTAndAuditFailure", func(t *testing.T) {
		body := map[string]any{"request_id": "e2e-rest-1", "group_id": folder.ID, "name": restName, "url": "https://api.example.com/ping", "method": "HEAD"}
		code, raw := request(t, on, http.MethodPost, "/api/automation/v1/plans/monitors", keyAuth, body)
		var plan handlers.AutomationRESTPlanResponse
		decode(t, raw, &plan)
		if code != http.StatusCreated || plan.State != string(domain.OperationPending) || plan.ReviewPath != "/automation/operations/"+plan.OperationID {
			t.Fatalf("prepare over REST: %d %s", code, raw)
		}
		code, raw = request(t, on, http.MethodPost, "/api/automation/v1/plans/monitors", keyAuth, body)
		var again handlers.AutomationRESTPlanResponse
		decode(t, raw, &again)
		if code != http.StatusOK || !again.Replay || again.OperationID != plan.OperationID {
			t.Fatalf("replay over REST: %d %s", code, raw)
		}
		query := map[string]any{"request_id": "e2e-rest-q", "group_id": folder.ID, "name": restName + "-q", "url": "https://api.example.com/ping?key=abc"}
		if code, raw := request(t, on, http.MethodPost, "/api/automation/v1/plans/monitors", keyAuth, query); code != http.StatusBadRequest {
			t.Fatalf("query string over REST: %d %s", code, raw)
		}
		// A session cannot prepare: REST proposals need the automation key.
		if code, raw := request(t, on, http.MethodPost, "/api/automation/v1/plans/monitors", sessionAuth, body); code != http.StatusForbidden {
			t.Fatalf("session prepared a plan: %d %s", code, raw)
		}

		// Occupy the audit row so the last write of the commit fails.
		var digest string
		must(t, f.db.NewRaw("SELECT digest FROM automation_operations WHERE operation_id=?", plan.OperationID).Scan(ctx, &digest))
		exec(t, `INSERT INTO automation_audit (operation_id, owner_id, approver_id, initiator_kind, key_id,
			enrollment_id, enrollment_revision, owner_privilege_revision, origin, action, digest, applied_at)
			VALUES (?, 0, 0, 'api_key', 0, 0, 0, 0, 'rest', 'monitor.create', ?, 0)`, plan.OperationID, digest)
		if code, raw := approve(t, on, plan.OperationID); code == http.StatusOK {
			t.Fatalf("approval succeeded without its audit record: %s", raw)
		}
		if monitorsNamed(t, restName) != 0 || planState(t, plan.OperationID) != string(domain.OperationPending) || len(bus.updates()) != 1 {
			t.Fatal("a failed commit left a monitor, a settled plan or an event")
		}
		exec(t, "DELETE FROM automation_audit WHERE operation_id=?", plan.OperationID)
		code, raw = approve(t, on, plan.OperationID)
		if code != http.StatusOK {
			t.Fatalf("approval after the failure: %d %s", code, raw)
		}
		var receipt handlers.AutomationApproveResponse
		decode(t, raw, &receipt)
		m, err := repos.monitors.GetByID(ctx, receipt.MonitorID)
		must(t, err)
		if m.Active || m.Name != restName || m.Config["method"] != "HEAD" || monitorsNamed(t, restName) != 1 ||
			count(t, "SELECT COUNT(*) FROM automation_audit WHERE operation_id=? AND origin='rest'", plan.OperationID) != 1 {
			t.Fatalf("REST plan did not apply exactly once: %+v", m)
		}
		if got := bus.updates(); !slices.Equal(got, []int64{monitorID, receipt.MonitorID}) {
			t.Fatalf("post-commit events: %v", got)
		}
	})

	t.Run("Cancel", func(t *testing.T) {
		s := connect(t, on, keyAuth)
		name := mcpName + "-canceled"
		plan, refused := callTool(t, s, "phoenix_prepare_create_monitor", monitorArgs("e2e-mcp-cancel", name, "https://status.example.com/cancel", folder.ID))
		if refused != "" {
			t.Fatal(refused)
		}
		code, raw := request(t, on, http.MethodPost, "/api/automation/operations/"+plan.OperationID+"/cancel", sessionAuth, nil)
		if code != http.StatusOK {
			t.Fatalf("cancel: %d %s", code, raw)
		}
		if code, raw := approve(t, on, plan.OperationID); code != http.StatusConflict {
			t.Fatalf("approved a canceled plan: %d %s", code, raw)
		}
		after, refused := callTool(t, s, "phoenix_get_plan", map[string]any{"operation_id": plan.OperationID})
		if refused != "" || after.State != string(domain.OperationCancelled) || monitorsNamed(t, name) != 0 {
			t.Fatalf("canceled plan: %+v %s", after, refused)
		}
	})

	t.Run("SwitchedOff", func(t *testing.T) {
		// A plan prepared while the feature was on, then the server restarts
		// with it off.
		s := connect(t, on, keyAuth)
		name := mcpName + "-switched-off"
		pending, refused := callTool(t, s, "phoenix_prepare_create_monitor", monitorArgs("e2e-mcp-off", name, "https://status.example.com/off", folder.ID))
		if refused != "" {
			t.Fatal(refused)
		}
		off := serve(false)
		offSession := connect(t, off, keyAuth)
		names := tools(t, offSession)
		if slices.Contains(names, "phoenix_prepare_create_monitor") || slices.Contains(names, "phoenix_get_plan") ||
			slices.ContainsFunc(mcpAdminToolNames, func(n string) bool { return slices.Contains(names, n) }) {
			t.Fatalf("switched off, the enrolled key still lists write tools: %v", names)
		}
		// Calls by name, without listing first, are refused too.
		direct := map[string]map[string]any{
			"phoenix_prepare_create_monitor": monitorArgs("e2e-mcp-off-2", name+"-2", "https://status.example.com/off", folder.ID),
			"phoenix_get_plan":               {"operation_id": pending.OperationID},
			"phoenix_pause_monitor":          {"monitor_id": monitorID},
			"phoenix_resume_monitor":         {"monitor_id": monitorID},
		}
		for tool, args := range direct {
			if got, refused := callTool(t, offSession, tool, args); refused == "" {
				t.Fatalf("switched off, %s answered: %+v", tool, got)
			}
		}
		for path, method := range map[string]string{
			"/api/automation/v1/plans/monitors":                                    http.MethodPost,
			"/api/automation/v1/plans/" + pending.OperationID:                      http.MethodGet,
			"/api/automation/operations/" + pending.OperationID + "/approve/begin": http.MethodPost,
			"/api/automation/enrollments/begin":                                    http.MethodPost,
		} {
			credential := keyAuth
			if strings.HasPrefix(path, "/api/automation/operations/") || strings.HasPrefix(path, "/api/automation/enrollments") {
				credential = sessionAuth
			}
			body := map[string]any{"request_id": "e2e-rest-off", "group_id": folder.ID, "name": name + "-rest", "url": "https://status.example.com/off"}
			if code, raw := request(t, off, method, path, credential, body); code != http.StatusNotFound {
				t.Fatalf("switched off, %s %s answered %d %s", method, path, code, raw)
			}
		}
		// The owner can still read and cancel the plan and end the enrollment.
		if code, raw := request(t, off, http.MethodGet, "/api/automation/operations/"+pending.OperationID, sessionAuth, nil); code != http.StatusOK {
			t.Fatalf("switched off, owner read: %d %s", code, raw)
		}
		if code, raw := request(t, off, http.MethodPost, "/api/automation/operations/"+pending.OperationID+"/cancel", sessionAuth, nil); code != http.StatusOK {
			t.Fatalf("switched off, owner cancel: %d %s", code, raw)
		}
		if code, raw := request(t, off, http.MethodDelete, "/api/automation/enrollments/"+strconv.FormatInt(enrollmentID, 10), sessionAuth, nil); code != http.StatusNoContent {
			t.Fatalf("switched off, revoke: %d %s", code, raw)
		}
		if monitorsNamed(t, name) != 0 || monitorsNamed(t, name+"-2") != 0 || monitorsNamed(t, name+"-rest") != 0 {
			t.Fatal("a switched-off server created a monitor")
		}
		m, err := repos.monitors.GetByID(ctx, monitorID)
		must(t, err)
		if m.Active {
			t.Fatal("a switched-off server resumed the monitor")
		}
		// Back on, a revoked key prepares nothing and still has no admin tools.
		back := connect(t, on, keyAuth)
		names = tools(t, back)
		if slices.ContainsFunc(mcpAdminToolNames, func(n string) bool { return slices.Contains(names, n) }) {
			t.Fatalf("revoked key lists the older admin tools: %v", names)
		}
		if got, refused := callTool(t, back, "phoenix_prepare_create_monitor",
			monitorArgs("e2e-mcp-revoked", name+"-revoked-mcp", "https://status.example.com/off", folder.ID)); refused == "" {
			t.Fatalf("revoked key prepared a plan over MCP: %+v", got)
		}
		body := map[string]any{"request_id": "e2e-rest-revoked", "group_id": folder.ID, "name": name + "-revoked", "url": "https://status.example.com/off"}
		if code, raw := request(t, on, http.MethodPost, "/api/automation/v1/plans/monitors", keyAuth, body); code == http.StatusCreated || code == http.StatusOK {
			t.Fatalf("revoked key prepared a plan: %d %s", code, raw)
		}
		if got := bus.updates(); len(got) != 2 {
			t.Fatalf("post-commit events after switching off: %v", got)
		}
	})
}
