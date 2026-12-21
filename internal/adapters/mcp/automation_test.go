package mcp

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository/memory"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

type stubEnrollments struct {
	ports.AutomationEnrollmentStore
	mu    sync.Mutex
	byKey map[int64]domain.AutomationEnrollment
}

func (s *stubEnrollments) EnrollmentForKey(_ context.Context, keyID int64) (domain.AutomationEnrollment, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.byKey[keyID]
	if !ok {
		return domain.AutomationEnrollment{}, ports.ErrNotFound
	}
	return e, nil
}

type stubJournal struct {
	ports.AutomationJournal
	mu       sync.Mutex
	prepared []domain.AutomationOperation
}

func (j *stubJournal) count() int {
	j.mu.Lock()
	defer j.mu.Unlock()
	return len(j.prepared)
}

func (j *stubJournal) Prepare(_ context.Context, op domain.AutomationOperation) (domain.AutomationOperation, bool, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	op.OperationID = "op_ABCDEFGHIJKLMNOPQRSTUVWXYZ"
	op.State = domain.OperationPending
	op.ExpiresAt = time.Now().Add(5 * time.Minute)
	j.prepared = append(j.prepared, op)
	return op, false, nil
}

func (j *stubJournal) Operation(_ context.Context, ownerID int64, operationID string) (domain.AutomationOperation, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	for _, op := range j.prepared {
		if op.OwnerID == ownerID && op.OperationID == operationID {
			return op, nil
		}
	}
	return domain.AutomationOperation{}, ports.ErrNotFound
}

type stubGroups struct{ ports.MonitorGroupRepository }

func (stubGroups) GetByID(_ context.Context, id int64) (*domain.MonitorGroup, error) {
	if id != 3 {
		return nil, ports.ErrNotFound
	}
	return &domain.MonitorGroup{ID: id}, nil
}

// TestEnrolledKeyOnlyPrepares checks L01 on the production handler: an
// enrolled key never lists the older direct admin tools, even for a live
// administrator and after its enrollment ends; it lists the proposal tools
// only while automation is switched on; and a plan it prepares changes
// nothing until the owner approves it.
func TestEnrolledKeyOnlyPrepares(t *testing.T) {
	ctx := t.Context()
	users := memory.NewUserRepo()
	owner := &domain.User{Username: "owner", Active: true, IsAdmin: true}
	if err := users.Create(ctx, owner); err != nil {
		t.Fatal(err)
	}
	stored, err := users.GetByID(ctx, owner.ID)
	if err != nil {
		t.Fatal(err)
	}
	access := services.NewAccessService(users, memory.NewUserPermissionRepo(), nil, nil)
	enrollmentFor := func(id, keyID int64) domain.AutomationEnrollment {
		return domain.AutomationEnrollment{
			ID: id, Revision: 1, KeyID: keyID, OwnerID: owner.ID, EnrolledBy: owner.ID, OwnerPrivilegeRevision: stored.PrivilegeRevision,
			Actions: []domain.AutomationAction{domain.ActionMonitorCreate}, GroupIDs: []int64{3}, ExpiresAt: time.Now().Add(time.Hour),
		}
	}
	// Key 24 was made through enrollment. Key 21 is a plain full mcp key with
	// an enrollment row, which only a hand-edited database could produce.
	enrollments := &stubEnrollments{byKey: map[int64]domain.AutomationEnrollment{24: enrollmentFor(1, 24), 21: enrollmentFor(2, 21)}}
	journal := &stubJournal{}
	server := func(enabled bool) *httptest.Server {
		return mcpPolicyServer(t, &Reads{
			Access:            access,
			CatalogReads:      CatalogReads{Auth: services.NewAuthService(users, nil, nil, nil)},
			Automation:        services.NewAutomationProposals(users, enrollments, journal, stubGroups{}, access, nil),
			AutomationEnabled: enabled,
		})
	}
	off, ts := server(false), server(true)
	enrolled, plain, readOnly := new(policyKeys["24"]), new(policyKeys["23"]), new(policyKeys["22"])
	enrolledPlain := new(policyKeys["21"])

	// Switched off: the enrolled key has no state-changing tool at all, while
	// a never-enrolled key keeps exactly the documented legacy tools.
	checkMutatingTools(t, "enrolled key, automation off", mcpPolicyClient(t, off, owner.ID, enrolled, false), nil)
	checkMutatingTools(t, "plain key, automation off", mcpPolicyClient(t, off, owner.ID, plain, false), legacyMutationTools)

	checkMutatingTools(t, "plain key, automation on", mcpPolicyClient(t, ts, owner.ID, plain, false), legacyMutationTools)
	checkMutatingTools(t, "read-only key, automation on", mcpPolicyClient(t, ts, owner.ID, readOnly, false), nil)
	checkMutatingTools(t, "enrolled plain mcp key, automation on", mcpPolicyClient(t, ts, owner.ID, enrolledPlain, false), nil)

	session := mcpPolicyClient(t, ts, owner.ID, enrolled, false)
	if got := toolNames(t, session); !slices.Contains(got, "phoenix_prepare_create_monitor") || !slices.Contains(got, "phoenix_get_plan") ||
		slices.ContainsFunc(legacyMutationTools, func(name string) bool { return slices.Contains(got, name) }) {
		t.Fatalf("enrolled key lists %v", got)
	}
	res, err := session.CallTool(ctx, &sdk.CallToolParams{Name: "phoenix_prepare_create_monitor", Arguments: map[string]any{
		"request_id": "req-1", "group_id": 3, "name": "Checkout", "url": "https://shop.example.com/health", "interval": 120,
	}})
	if err != nil || res.IsError {
		t.Fatalf("prepare failed: %v %+v", err, res)
	}
	var view planView
	raw, _ := json.Marshal(res.StructuredContent)
	if err := json.Unmarshal(raw, &view); err != nil {
		t.Fatal(err)
	}
	if view.State != string(domain.OperationPending) || view.ReviewPath != AutomationReviewPath+view.OperationID ||
		view.GroupID != 3 || view.Changes["url"] != "https://shop.example.com/health" || view.MonitorID != 0 {
		t.Fatalf("unexpected plan %+v", view)
	}
	journal.mu.Lock()
	first := journal.prepared[0]
	journal.mu.Unlock()
	if journal.count() != 1 || first.KeyID != 24 || first.Origin != domain.TransportMCP {
		t.Fatal("the plan was not stored for the enrolled key")
	}
	status, err := session.CallTool(ctx, &sdk.CallToolParams{Name: "phoenix_get_plan", Arguments: map[string]any{"operation_id": view.OperationID}})
	if err != nil || status.IsError {
		t.Fatalf("status failed: %v %+v", err, status)
	}

	refused := func(step string, args map[string]any, want string) {
		t.Helper()
		res, err := session.CallTool(ctx, &sdk.CallToolParams{Name: "phoenix_prepare_create_monitor", Arguments: args})
		if err == nil && !res.IsError {
			t.Fatalf("%s: prepare answered", step)
		}
		if want != "" && !strings.Contains(toolError(err, res), want) {
			t.Fatalf("%s: error %q does not say %q", step, toolError(err, res), want)
		}
	}
	refused("folder outside the enrollment", map[string]any{"request_id": "req-2", "group_id": 9, "name": "x", "url": "https://a.example.com/"}, "permission denied")
	refused("query string", map[string]any{"request_id": "req-3", "group_id": 3, "name": "x", "url": "https://a.example.com/?token=1"}, "")

	// Ending the enrollment keeps the key out of the legacy tools for good.
	enrollments.mu.Lock()
	ended := enrollments.byKey[24]
	at := time.Now()
	ended.RevokedAt = &at
	enrollments.byKey[24] = ended
	enrollments.mu.Unlock()
	refused("revoked enrollment", map[string]any{"request_id": "req-4", "group_id": 3, "name": "x", "url": "https://a.example.com/"}, "revoked")
	if got := toolNames(t, mcpPolicyClient(t, ts, owner.ID, enrolled, false)); slices.ContainsFunc(legacyMutationTools, func(name string) bool { return slices.Contains(got, name) }) {
		t.Fatalf("a revoked enrolled key regained legacy tools: %v", got)
	}
	if journal.count() != 1 {
		t.Fatal("a refused proposal reached the journal")
	}
}

func toolNames(t *testing.T, session *sdk.ClientSession) []string {
	t.Helper()
	list, err := session.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(list.Tools))
	for _, tool := range list.Tools {
		names = append(names, tool.Name)
	}
	return names
}

func toolError(err error, res *sdk.CallToolResult) string {
	if err != nil {
		return err.Error()
	}
	var b strings.Builder
	for _, c := range res.Content {
		if text, ok := c.(*sdk.TextContent); ok {
			b.WriteString(text.Text)
		}
	}
	return b.String()
}
