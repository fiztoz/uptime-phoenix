package domain

import (
	"errors"
	"testing"
	"time"
)

var policyNow = time.Date(2026, 12, 20, 6, 0, 0, 0, time.UTC)

func enrolledRequest() ProposalRequest {
	group := int64(40)
	return ProposalRequest{
		Caller:    CallerAPIKey,
		Transport: TransportMCP,
		KeyID:     7,
		KeyScopes: []string{MCPAutomationScope},
		Owner:     AutomationOwner{UserID: 3, Active: true, IsAdmin: true, PrivilegeRevision: 5},
		Enrollment: &AutomationEnrollment{
			ID: 1, Revision: 1, KeyID: 7, OwnerID: 3, EnrolledBy: 3, OwnerPrivilegeRevision: 5,
			Actions:    []AutomationAction{ActionMonitorCreate, ActionMonitorPause},
			MonitorIDs: []int64{11},
			GroupIDs:   []int64{40},
			ExpiresAt:  policyNow.Add(24 * time.Hour),
		},
		Action:              ActionMonitorPause,
		Target:              AutomationTarget{MonitorID: 11, GroupID: &group},
		OwnerMayActOnTarget: true,
	}
}

func wantDenied(t *testing.T, err error, reason string) {
	t.Helper()
	var denied *ProposalDenied
	if !errors.As(err, &denied) || denied.Reason != reason || !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("want denial %q, got %v", reason, err)
	}
}

func TestAuthorizeProposalAllowsOnlyTheEnrolledIntersection(t *testing.T) {
	if err := AuthorizeProposal(PilotAutomationPolicy(), enrolledRequest(), policyNow); err != nil {
		t.Fatalf("enrolled admin key on an enrolled monitor: %v", err)
	}
	group := int64(40)
	other := int64(41)
	cases := []struct {
		name   string
		edit   func(*ProposalRequest)
		reason string
	}{
		// Principal rows of the ratified matrix.
		{"signed-in session", func(r *ProposalRequest) { r.Caller = CallerSession }, DenyCallerKind},
		{"oauth application, even with an enrollment", func(r *ProposalRequest) { r.Caller = CallerOAuth }, DenyCallerKind},
		{"unknown caller kind", func(r *ProposalRequest) { r.Caller = "" }, DenyCallerKind},
		{"mcp:read key", func(r *ProposalRequest) { r.KeyScopes = []string{"mcp:read"} }, DenyTransportScope},
		{"full mcp key", func(r *ProposalRequest) { r.KeyScopes = []string{"mcp"} }, DenyTransportScope},
		{"REST read key", func(r *ProposalRequest) { r.Transport, r.KeyScopes = TransportREST, []string{"read"} }, DenyTransportScope},
		{"REST write key", func(r *ProposalRequest) { r.Transport, r.KeyScopes = TransportREST, []string{"write"} }, DenyTransportScope},
		{"unknown transport", func(r *ProposalRequest) { r.Transport = "" }, DenyTransportScope},
		// An existing full key keeps its contract: without an enrollment it
		// proposes nothing, including for a live administrator.
		{"existing admin mcp key without enrollment", func(r *ProposalRequest) { r.Enrollment = nil }, DenyNotEnrolled},
		{"existing REST write key without enrollment", func(r *ProposalRequest) {
			r.Transport, r.KeyScopes, r.Enrollment = TransportREST, []string{"write"}, nil
		}, DenyTransportScope},
		{"automation key on REST without enrollment", func(r *ProposalRequest) {
			r.Transport, r.Enrollment = TransportREST, nil
		}, DenyNotEnrolled},
		// Owner transfer attempts and borrowed enrollments.
		{"enrollment of another key", func(r *ProposalRequest) { r.KeyID = 8 }, DenyWrongKey},
		{"key moved to another owner", func(r *ProposalRequest) { r.Owner.UserID = 4 }, DenyWrongKey},
		{"enrolled by someone other than the owner", func(r *ProposalRequest) { r.Enrollment.EnrolledBy = 9 }, DenyWrongKey},
		// Revocation, expiry and account state.
		{"revoked enrollment", func(r *ProposalRequest) { at := policyNow; r.Enrollment.RevokedAt = &at }, DenyEnrollmentEnded},
		{"expired enrollment", func(r *ProposalRequest) { r.Enrollment.ExpiresAt = policyNow }, DenyEnrollmentEnded},
		{"disabled owner", func(r *ProposalRequest) { r.Owner.Active = false }, DenyOwnerInactive},
		// Bounds of the enrollment and the owner's live rights.
		{"narrowed to other actions", func(r *ProposalRequest) { r.Enrollment.Actions = []AutomationAction{ActionMonitorCreate} }, DenyAction},
		{"action never enrolled", func(r *ProposalRequest) { r.Action = ActionMonitorDelete }, DenyAction},
		{"action outside the closed list", func(r *ProposalRequest) { r.Action = "monitor.*" }, DenyAction},
		{"monitor outside the enrollment", func(r *ProposalRequest) { r.Target = AutomationTarget{MonitorID: 12, GroupID: &other} }, DenyTarget},
		{"top-level create", func(r *ProposalRequest) { r.Action, r.Target = ActionMonitorCreate, AutomationTarget{} }, DenyTarget},
		{"enrolled monitor the owner can no longer edit", func(r *ProposalRequest) { r.OwnerMayActOnTarget = false }, DenyOwnerRights},
		{"enrolled group the owner can no longer create in", func(r *ProposalRequest) {
			r.Action, r.Target, r.OwnerMayActOnTarget = ActionMonitorCreate, AutomationTarget{GroupID: &group}, false
		}, DenyOwnerRights},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := enrolledRequest()
			tc.edit(&req)
			wantDenied(t, AuthorizeProposal(PilotAutomationPolicy(), req, policyNow), tc.reason)
		})
	}
}

// Promotion, demotion and re-promotion each change the owner's privilege
// revision, so an enrollment never survives a role change, whichever way it goes.
func TestAuthorizeProposalAcrossOwnerRoleChanges(t *testing.T) {
	pilot := PilotAutomationPolicy()
	delegated := AutomationPolicy{MaxEnrollmentAge: pilot.MaxEnrollmentAge}

	promoted := enrolledRequest()
	promoted.Owner.IsAdmin = false
	promoted.Owner.PrivilegeRevision = 4
	promoted.Enrollment.OwnerPrivilegeRevision = 4
	wantDenied(t, AuthorizeProposal(pilot, promoted, policyNow), DenyAdminOnly)
	if err := AuthorizeProposal(delegated, promoted, policyNow); err != nil {
		t.Fatalf("after the pilot a delegated owner proposes within the enrollment: %v", err)
	}
	// Promotion: the old key's enrollment does not grow into admin authority.
	promoted.Owner.IsAdmin, promoted.Owner.PrivilegeRevision = true, 5
	wantDenied(t, AuthorizeProposal(pilot, promoted, policyNow), DenyPrivilegeChange)
	wantDenied(t, AuthorizeProposal(delegated, promoted, policyNow), DenyPrivilegeChange)

	demoted := enrolledRequest()
	demoted.Owner.IsAdmin, demoted.Owner.PrivilegeRevision = false, 6
	wantDenied(t, AuthorizeProposal(pilot, demoted, policyNow), DenyPrivilegeChange)
	wantDenied(t, AuthorizeProposal(delegated, demoted, policyNow), DenyPrivilegeChange)

	// Re-promotion restores the admin flag but not the old enrollment.
	repromoted := enrolledRequest()
	repromoted.Owner.PrivilegeRevision = 7
	wantDenied(t, AuthorizeProposal(pilot, repromoted, policyNow), DenyPrivilegeChange)
}

func TestValidateAutomationEnrollment(t *testing.T) {
	pilot := PilotAutomationPolicy()
	owner := AutomationOwner{UserID: 3, Active: true, IsAdmin: true, PrivilegeRevision: 5}
	valid := func() AutomationEnrollment {
		return AutomationEnrollment{
			KeyID: 7, OwnerID: 3, EnrolledBy: 3, OwnerPrivilegeRevision: 5,
			Actions:   []AutomationAction{ActionMonitorPause},
			GroupIDs:  []int64{40},
			ExpiresAt: policyNow.Add(30 * 24 * time.Hour),
		}
	}
	if err := ValidateAutomationEnrollment(pilot, valid(), owner, []string{MCPAutomationScope}, true, policyNow); err != nil {
		t.Fatalf("valid self-enrollment: %v", err)
	}
	denials := []struct {
		name   string
		edit   func(*AutomationEnrollment, *AutomationOwner, *[]string, *bool)
		reason string
	}{
		{"an administrator enrolling another user's key", func(e *AutomationEnrollment, _ *AutomationOwner, _ *[]string, _ *bool) { e.EnrolledBy = 9 }, DenyWrongKey},
		{"disabled owner", func(_ *AutomationEnrollment, o *AutomationOwner, _ *[]string, _ *bool) { o.Active = false }, DenyOwnerInactive},
		{"non-admin during the pilot", func(_ *AutomationEnrollment, o *AutomationOwner, _ *[]string, _ *bool) { o.IsAdmin = false }, DenyAdminOnly},
		{"stale privilege revision", func(e *AutomationEnrollment, _ *AutomationOwner, _ *[]string, _ *bool) { e.OwnerPrivilegeRevision = 4 }, DenyPrivilegeChange},
		{"read-only key", func(_ *AutomationEnrollment, _ *AutomationOwner, s *[]string, _ *bool) {
			*s = []string{"mcp:read", "read"}
		}, DenyTransportScope},
		{"plain full mcp key", func(_ *AutomationEnrollment, _ *AutomationOwner, s *[]string, _ *bool) {
			*s = []string{"mcp"}
		}, DenyTransportScope},
		{"REST write key", func(_ *AutomationEnrollment, _ *AutomationOwner, s *[]string, _ *bool) {
			*s = []string{"read", "write"}
		}, DenyTransportScope},
		{"targets the owner cannot edit", func(_ *AutomationEnrollment, _ *AutomationOwner, _ *[]string, ok *bool) { *ok = false }, DenyOwnerRights},
	}
	for _, tc := range denials {
		t.Run(tc.name, func(t *testing.T) {
			e, o, scopes, ok := valid(), owner, []string{MCPAutomationScope}, true
			tc.edit(&e, &o, &scopes, &ok)
			wantDenied(t, ValidateAutomationEnrollment(pilot, e, o, scopes, ok, policyNow), tc.reason)
		})
	}
	invalid := map[string]func(*AutomationEnrollment){
		"no actions":          func(e *AutomationEnrollment) { e.Actions = nil },
		"unknown action":      func(e *AutomationEnrollment) { e.Actions = []AutomationAction{"monitor.*"} },
		"repeated action":     func(e *AutomationEnrollment) { e.Actions = []AutomationAction{ActionMonitorPause, ActionMonitorPause} },
		"no targets":          func(e *AutomationEnrollment) { e.GroupIDs = nil },
		"already expired":     func(e *AutomationEnrollment) { e.ExpiresAt = policyNow },
		"longer than 30 days": func(e *AutomationEnrollment) { e.ExpiresAt = policyNow.Add(30*24*time.Hour + time.Second) },
	}
	for name, edit := range invalid {
		t.Run(name, func(t *testing.T) {
			e := valid()
			edit(&e)
			if err := ValidateAutomationEnrollment(pilot, e, owner, []string{MCPAutomationScope}, true, policyNow); !errors.Is(err, ErrValidation) {
				t.Fatalf("want validation error, got %v", err)
			}
		})
	}
	if err := ValidateAutomationEnrollment(AutomationPolicy{AdminOnly: true}, valid(), owner, []string{MCPAutomationScope}, true, policyNow); !errors.Is(err, ErrValidation) {
		t.Fatalf("a policy without a lifetime bound must refuse every enrollment, got %v", err)
	}
}

func TestAutomationKeyMayProposeOverREST(t *testing.T) {
	req := enrolledRequest()
	req.Transport = TransportREST
	if err := AuthorizeProposal(PilotAutomationPolicy(), req, policyNow); err != nil {
		t.Fatalf("an enrolled automation key must propose over REST too: %v", err)
	}
}
