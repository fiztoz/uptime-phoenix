package handlers_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/http/handlers"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository/memory"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

// restAutomationStub stands in for the automation store behind the REST
// prepare routes: one enrollment for key 24 and an in-memory plan journal.
type restAutomationStub struct {
	ports.AutomationEnrollmentStore
	ports.AutomationJournal
	mu    sync.Mutex
	owner int64
	plans map[string]domain.AutomationOperation
}

func (s *restAutomationStub) EnrollmentForKey(_ context.Context, keyID int64) (domain.AutomationEnrollment, error) {
	if keyID != 24 {
		return domain.AutomationEnrollment{}, ports.ErrNotFound
	}
	return domain.AutomationEnrollment{
		ID: 1, Revision: 1, KeyID: 24, OwnerID: s.owner, EnrolledBy: s.owner,
		Actions: []domain.AutomationAction{domain.ActionMonitorCreate}, GroupIDs: []int64{3},
		ExpiresAt: time.Now().Add(time.Hour),
	}, nil
}

func (s *restAutomationStub) Prepare(_ context.Context, op domain.AutomationOperation) (domain.AutomationOperation, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if op.RequestID == "over-the-limit" {
		return domain.AutomationOperation{}, false, domain.ErrAutomationPlanLimit
	}
	for _, stored := range s.plans {
		if stored.RequestID == op.RequestID && stored.KeyID == op.KeyID {
			return stored, true, nil
		}
	}
	op.OperationID = "op_" + strings.Repeat("A", 25) + strconv.Itoa(len(s.plans)%8+2)
	op.State, op.ExpiresAt = domain.OperationPending, time.Now().Add(5*time.Minute)
	s.plans[op.OperationID] = op
	return op, false, nil
}

func (s *restAutomationStub) Operation(_ context.Context, ownerID int64, operationID string) (domain.AutomationOperation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	op, ok := s.plans[operationID]
	if !ok || op.OwnerID != ownerID {
		return domain.AutomationOperation{}, ports.ErrNotFound
	}
	return op, nil
}

type oneGroup struct{ ports.MonitorGroupRepository }

func (oneGroup) GetByID(_ context.Context, id int64) (*domain.MonitorGroup, error) {
	if id != 3 && id != 9 {
		return nil, ports.ErrNotFound
	}
	return &domain.MonitorGroup{ID: id}, nil
}

// TestAutomationRESTPrepare checks the REST twin of the MCP prepare tool:
// switched off it answers a typed 404; only a key with the automation scope
// may call it; a plan is stored for that key with the REST origin and a
// review path; and refusals map to clear statuses.
func TestAutomationRESTPrepare(t *testing.T) {
	ctx := t.Context()
	users := memory.NewUserRepo()
	owner := &domain.User{Username: "rest-owner", Active: true, IsAdmin: true}
	if err := users.Create(ctx, owner); err != nil {
		t.Fatal(err)
	}
	stub := &restAutomationStub{owner: owner.ID, plans: map[string]domain.AutomationOperation{}}
	access := services.NewAccessService(users, memory.NewUserPermissionRepo(), nil, nil)
	proposals := services.NewAutomationProposals(users, stub, stub, oneGroup{}, access, nil)

	e := echo.New()
	// Stand-in for SessionOrAPIKey: the test names the caller in headers.
	caller := func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			c.Set(handlers.ContextUserIDKey, owner.ID)
			if id := c.Request().Header.Get("X-Test-Key"); id != "" {
				keyID, _ := strconv.ParseInt(id, 10, 64)
				scopes := strings.Split(c.Request().Header.Get("X-Test-Scopes"), ",")
				c.Set(handlers.ContextAPIKeyKey, domain.APIKeyPrincipal{ID: keyID, Scopes: scopes})
			}
			return next(c)
		}
	}
	for prefix, enabled := range map[string]bool{"/off": false, "/on": true} {
		h := handlers.NewAutomationRESTHandlers(enabled, proposals)
		e.POST(prefix+"/plans/monitors", h.PrepareMonitor, caller)
		e.GET(prefix+"/plans/:id", h.GetPlan, caller)
	}
	call := func(method, path, keyID, scopes string, body any) *httptest.ResponseRecorder {
		t.Helper()
		var buf bytes.Buffer
		if body != nil {
			if err := json.NewEncoder(&buf).Encode(body); err != nil {
				t.Fatal(err)
			}
		}
		req := httptest.NewRequest(method, path, &buf)
		req.Header.Set("Content-Type", "application/json")
		if keyID != "" {
			req.Header.Set("X-Test-Key", keyID)
			req.Header.Set("X-Test-Scopes", scopes)
		}
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		return rec
	}
	expect := func(rec *httptest.ResponseRecorder, want int, contains string) {
		t.Helper()
		if rec.Code != want || !strings.Contains(rec.Body.String(), contains) {
			t.Fatalf("got %d %s; want %d containing %q", rec.Code, rec.Body.String(), want, contains)
		}
	}
	automation := domain.MCPAutomationScope
	plan := map[string]any{"request_id": "req-1", "group_id": 3, "name": "Checkout", "url": "https://shop.example.com/health"}

	expect(call(http.MethodPost, "/off/plans/monitors", "24", automation, plan), http.StatusNotFound, "not enabled")
	expect(call(http.MethodPost, "/on/plans/monitors", "", "", plan), http.StatusForbidden, "automation enrollment")
	expect(call(http.MethodPost, "/on/plans/monitors", "21", "mcp", plan), http.StatusForbidden, "automation enrollment")
	expect(call(http.MethodPost, "/on/plans/monitors", "22", "read,write", plan), http.StatusForbidden, "automation enrollment")

	rec := call(http.MethodPost, "/on/plans/monitors", "24", automation, plan)
	expect(rec, http.StatusCreated, `"state":"pending_confirmation"`)
	var created handlers.AutomationRESTPlanResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created.GroupID != 3 || created.ReviewPath != "/automation/operations/"+created.OperationID || created.Replay {
		t.Fatalf("unexpected plan %+v", created)
	}
	stub.mu.Lock()
	stored := stub.plans[created.OperationID]
	stub.mu.Unlock()
	if stored.Origin != domain.TransportREST || stored.KeyID != 24 || stored.OwnerID != owner.ID {
		t.Fatalf("plan stored as %+v", stored)
	}
	expect(call(http.MethodPost, "/on/plans/monitors", "24", automation, plan), http.StatusOK, `"replay":true`)

	bad := func(edit func(map[string]any)) map[string]any {
		body := map[string]any{"request_id": "req-x", "group_id": 3, "name": "x", "url": "https://a.example.com/"}
		edit(body)
		return body
	}
	expect(call(http.MethodPost, "/on/plans/monitors", "24", automation, bad(func(b map[string]any) { b["url"] = "https://a.example.com/?token=1" })), http.StatusBadRequest, "")
	expect(call(http.MethodPost, "/on/plans/monitors", "24", automation, bad(func(b map[string]any) { b["headers"] = "x" })), http.StatusBadRequest, "not allowed")
	expect(call(http.MethodPost, "/on/plans/monitors", "24", automation, bad(func(b map[string]any) { delete(b, "group_id") })), http.StatusBadRequest, "group_id")
	expect(call(http.MethodPost, "/on/plans/monitors", "24", automation, bad(func(b map[string]any) { b["group_id"] = 9 })), http.StatusForbidden, "permission denied")
	expect(call(http.MethodPost, "/on/plans/monitors", "24", automation, bad(func(b map[string]any) { b["request_id"] = "over-the-limit" })), http.StatusTooManyRequests, "too many plans")
	expect(call(http.MethodPost, "/on/plans/monitors", "25", automation, plan), http.StatusForbidden, "not enrolled")

	expect(call(http.MethodGet, "/on/plans/"+created.OperationID, "24", automation, nil), http.StatusOK, created.OperationID)
	expect(call(http.MethodGet, "/on/plans/"+created.OperationID, "25", automation, nil), http.StatusNotFound, "not found")
	expect(call(http.MethodGet, "/off/plans/"+created.OperationID, "24", automation, nil), http.StatusNotFound, "not enabled")
}
