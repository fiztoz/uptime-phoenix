package handlers_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/http/handlers"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/http/middleware"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository/memory"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

const testOperationID = "op_ABCDEFGHIJKLMNOPQRSTUVWXYZ"

// automationStub stands in for the automation store: one pending plan owned
// by owner, no enrollments, and every write recorded.
type automationStub struct {
	ports.AutomationEnrollmentStore
	ports.AutomationJournal
	owner    int64
	canceled bool
	issued   int
}

func (s *automationStub) Operation(_ context.Context, ownerID int64, operationID string) (domain.AutomationOperation, error) {
	if ownerID != s.owner || operationID != testOperationID {
		return domain.AutomationOperation{}, ports.ErrNotFound
	}
	group := int64(3)
	state := domain.OperationPending
	if s.canceled {
		state = domain.OperationCancelled
	}
	return domain.AutomationOperation{
		OperationID: testOperationID, OwnerID: s.owner, KeyID: 21, Action: domain.ActionMonitorCreate, State: state,
		Target: domain.AutomationTarget{GroupID: &group}, Command: `{"name":"Checkout"}`,
		Digest: strings.Repeat("ab", 32), ExpiresAt: time.Now().Add(time.Minute),
	}, nil
}

func (s *automationStub) Cancel(_ context.Context, ownerID int64, operationID string) error {
	if ownerID != s.owner || operationID != testOperationID {
		return ports.ErrNotFound
	}
	s.canceled = true
	return nil
}

func (s *automationStub) IssueChallenge(context.Context, domain.AutomationChallenge) (domain.AutomationChallenge, error) {
	s.issued++
	return domain.AutomationChallenge{}, nil
}

func (s *automationStub) ConsumeChallenge(context.Context, domain.AutomationChallenge) error {
	return ports.ErrNotFound
}

func (s *automationStub) IssueEnrollmentChallenge(context.Context, domain.AutomationEnrollmentChallenge) (domain.AutomationEnrollmentChallenge, error) {
	s.issued++
	return domain.AutomationEnrollmentChallenge{}, nil
}

func (s *automationStub) CreateEnrolledKey(context.Context, domain.AutomationEnrollmentChallenge, *domain.APIKey, domain.AutomationEnrollment) (domain.AutomationEnrollment, error) {
	return domain.AutomationEnrollment{}, ports.ErrNotFound
}

func (s *automationStub) ListEnrollments(context.Context, int64) ([]domain.AutomationEnrollmentSummary, error) {
	return nil, nil
}

func (s *automationStub) RevokeEnrollment(_ context.Context, ownerID, id int64) error {
	if ownerID != s.owner || id != 5 {
		return ports.ErrNotFound
	}
	return nil
}

type noGroups struct{ ports.MonitorGroupRepository }

func (noGroups) GetByID(context.Context, int64) (*domain.MonitorGroup, error) {
	return nil, ports.ErrNotFound
}

// TestAutomationRoutesSwitchedOffAndPasskeyOnly checks the signed-in L01
// routes: nothing works without a session; switched off, enrolling and
// approving answer a typed 404 while reading, canceling and revoking still
// work; switched on, an owner without a passkey cannot start either ceremony.
func TestAutomationRoutesSwitchedOffAndPasskeyOnly(t *testing.T) {
	h := newHarness(t)
	reg := h.do(t, http.MethodPost, "/api/auth/register", map[string]string{
		"setup_token": testSetupToken, "username": "automation_owner", "password": "supersecret",
	}, "")
	if reg.Code != http.StatusCreated {
		t.Fatalf("register status = %d; body=%s", reg.Code, reg.Body.String())
	}
	var login handlers.LoginResponse
	if err := json.Unmarshal(reg.Body.Bytes(), &login); err != nil {
		t.Fatal(err)
	}
	owner, err := h.users.GetByUsername(t.Context(), "automation_owner")
	if err != nil {
		t.Fatal(err)
	}
	if !owner.IsAdmin {
		t.Fatal("the first registered user should be an administrator")
	}
	stub := &automationStub{owner: owner.ID}
	passkeys := memory.NewWebAuthnCredentialRepo()
	access := services.NewAccessService(h.users, memory.NewUserPermissionRepo(), nil, nil)
	approver := &noPasskeyApprover{}
	routes := func(prefix string, enabled bool) {
		a := handlers.NewAutomationHandlers(enabled,
			services.NewAutomationEnrollments(h.users, passkeys, approver, stub, stub, noGroups{}, access, nil),
			services.NewAutomationReviews(stub, services.NewAutomationApproval(h.users, passkeys, approver, stub, stub, services.SystemClock())))
		g := h.router.Group(prefix, middleware.AuthMiddleware(h.svc))
		g.GET("/operations/:id", a.GetPlan)
		g.POST("/operations/:id/cancel", a.CancelPlan)
		g.POST("/operations/:id/approve/begin", a.BeginApproval)
		g.POST("/operations/:id/approve/finish", a.FinishApproval)
		g.GET("/enrollments", a.ListEnrollments)
		g.POST("/enrollments/begin", a.BeginEnrollment)
		g.POST("/enrollments/finish", a.FinishEnrollment)
		g.DELETE("/enrollments/:id", a.RevokeEnrollment)
	}
	routes("/off", false)
	routes("/on", true)
	plan := "/operations/" + testOperationID

	expect := func(method, path string, body any, token string, want int, contains string) {
		t.Helper()
		rec := h.do(t, method, path, body, token)
		if rec.Code != want || !strings.Contains(rec.Body.String(), contains) {
			t.Fatalf("%s %s = %d %s; want %d containing %q", method, path, rec.Code, rec.Body.String(), want, contains)
		}
	}
	expect(http.MethodGet, "/off"+plan, nil, "", http.StatusUnauthorized, "")
	expect(http.MethodPost, "/on/enrollments/begin", nil, "", http.StatusUnauthorized, "")

	expect(http.MethodPost, "/off/enrollments/begin", map[string]any{"group_ids": []int64{3}, "days": 7}, login.Token, http.StatusNotFound, "not enabled")
	expect(http.MethodPost, "/off/enrollments/finish", map[string]any{"credential": map[string]any{}}, login.Token, http.StatusNotFound, "not enabled")
	expect(http.MethodPost, "/off"+plan+"/approve/begin", nil, login.Token, http.StatusNotFound, "not enabled")
	expect(http.MethodPost, "/off"+plan+"/approve/finish", map[string]any{"credential": map[string]any{}}, login.Token, http.StatusNotFound, "not enabled")
	expect(http.MethodGet, "/off/enrollments", nil, login.Token, http.StatusOK, `"enabled":false`)
	expect(http.MethodGet, "/off"+plan, nil, login.Token, http.StatusOK, `"can_approve":false`)
	expect(http.MethodGet, "/off/operations/op_ZZZZZZZZZZZZZZZZZZZZZZZZZZ", nil, login.Token, http.StatusNotFound, "not found")
	expect(http.MethodDelete, "/off/enrollments/5", nil, login.Token, http.StatusNoContent, "")

	expect(http.MethodGet, "/on"+plan, nil, login.Token, http.StatusOK, `"can_approve":true`)
	choice := map[string]any{"name": "bot", "group_ids": []int64{3}, "days": 7}
	expect(http.MethodPost, "/on/enrollments/begin", map[string]any{"days": 7}, login.Token, http.StatusBadRequest, "folders")
	expect(http.MethodPost, "/on/enrollments/begin", choice, login.Token, http.StatusNotFound, "no passkeys")
	expect(http.MethodPost, "/on"+plan+"/approve/begin", nil, login.Token, http.StatusNotFound, "no passkeys")
	if stub.issued != 0 {
		t.Fatal("an owner without a passkey got a challenge")
	}
	expect(http.MethodPost, "/on"+plan+"/cancel", nil, login.Token, http.StatusOK, `"state":"`+string(domain.OperationCancelled)+`"`)
	expect(http.MethodGet, "/on"+plan, nil, login.Token, http.StatusOK, `"can_approve":false`)
}

// noPasskeyApprover is never reached: the owner has no passkey.
type noPasskeyApprover struct{}

func (noPasskeyApprover) BeginApproval(ports.WebAuthnUser) ([]byte, string, error) {
	return nil, "", ports.ErrNotFound
}

func (noPasskeyApprover) ApprovalChallenge([]byte) (string, error) { return "", ports.ErrNotFound }

func (noPasskeyApprover) FinishApproval(ports.WebAuthnUser, string, []byte) (*domain.WebAuthnCredential, error) {
	return nil, ports.ErrNotFound
}
