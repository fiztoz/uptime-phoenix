package domain

import (
	"slices"
	"time"
)

// This file records the P01 decision on who may propose a monitor lifecycle
// change (advisor-plans/001-api-mcp-webmcp.md, section 5). It is policy only:
// no storage, tool or route consults it yet, so no credential gains any power
// from it. A proposal never commits anything; a person signed in to Phoenix
// still approves each plan with fresh passkey proof (section 7).

// AutomationAction names one lifecycle change a credential may propose. The
// list is closed: a new action needs a code change and a new enrollment, so an
// enrollment never implies actions added after it was made.
type AutomationAction string

const (
	ActionMonitorCreate AutomationAction = "monitor.create"
	ActionMonitorClone  AutomationAction = "monitor.clone"
	ActionMonitorUpdate AutomationAction = "monitor.update"
	ActionMonitorPause  AutomationAction = "monitor.pause"
	ActionMonitorResume AutomationAction = "monitor.resume"
	ActionMonitorDelete AutomationAction = "monitor.delete"
)

// KnownAutomationAction reports whether a is in the closed action list.
func KnownAutomationAction(a AutomationAction) bool {
	switch a {
	case ActionMonitorCreate, ActionMonitorClone, ActionMonitorUpdate,
		ActionMonitorPause, ActionMonitorResume, ActionMonitorDelete:
		return true
	}
	return false
}

// AutomationCallerKind is how the proposing request authenticated.
type AutomationCallerKind string

const (
	CallerSession AutomationCallerKind = "session"
	CallerAPIKey  AutomationCallerKind = "api_key"
	CallerOAuth   AutomationCallerKind = "oauth"
)

// AutomationTransport is the surface a proposal arrives on. Both need the
// dedicated MCPAutomationScope: never mcp, mcp:read or a broad REST write
// key, so only a key made through enrollment can propose.
type AutomationTransport string

const (
	TransportMCP  AutomationTransport = "mcp"
	TransportREST AutomationTransport = "rest"
)

func (t AutomationTransport) requiredScope() string {
	switch t {
	case TransportMCP:
		return MCPAutomationScope
	case TransportREST:
		return MCPAutomationScope
	}
	return ""
}

// AutomationPolicy holds installation settings for proposals.
type AutomationPolicy struct {
	// AdminOnly limits enrollment and proposals to live administrators. The
	// pilot runs with it set; later, owners who can edit monitors join.
	AdminOnly bool
	// MaxEnrollmentAge bounds how long an enrollment may last.
	MaxEnrollmentAge time.Duration
}

// PilotAutomationPolicy is the ratified pilot: administrators only, and an
// enrollment lasts at most 30 days.
func PilotAutomationPolicy() AutomationPolicy {
	return AutomationPolicy{AdminOnly: true, MaxEnrollmentAge: AutomationEnrollmentAgeCeiling}
}

// AutomationOwner is the key owner as read from storage for this request,
// never from the token that was presented.
type AutomationOwner struct {
	UserID  int64
	Active  bool
	IsAdmin bool
	// PrivilegeRevision changes on every role or capability change, including
	// demotion followed by re-promotion (User.PrivilegeRevision).
	PrivilegeRevision int64
}

// AutomationEnrollment is the record that lets one new key propose. Its owner
// creates it for themself in the signed-in UI with passkey proof; a key cannot
// enroll itself and nobody enrolls another person's key.
type AutomationEnrollment struct {
	ID         int64
	Revision   int64
	KeyID      int64
	OwnerID    int64
	EnrolledBy int64
	// OwnerPrivilegeRevision is the owner's revision when the enrollment was made.
	OwnerPrivilegeRevision int64
	Actions                []AutomationAction
	MonitorIDs             []int64
	GroupIDs               []int64
	ExpiresAt              time.Time
	RevokedAt              *time.Time
}

// AutomationTarget is the resource a proposal would change. A create targets
// its destination group; every other action targets an existing monitor and
// carries that monitor's current group.
type AutomationTarget struct {
	MonitorID int64
	GroupID   *int64
}

func (e *AutomationEnrollment) covers(t AutomationTarget) bool {
	if t.MonitorID > 0 && slices.Contains(e.MonitorIDs, t.MonitorID) {
		return true
	}
	return t.GroupID != nil && slices.Contains(e.GroupIDs, *t.GroupID)
}

// ProposalRequest gathers what is known about one proposal attempt. The
// caller resolves OwnerMayActOnTarget from the owner's live permissions for
// this action (for example CanEditMonitor, or CanCreateMonitorInGroup for a
// create) immediately before asking.
type ProposalRequest struct {
	Caller              AutomationCallerKind
	Transport           AutomationTransport
	KeyID               int64
	KeyScopes           []string
	Owner               AutomationOwner
	Enrollment          *AutomationEnrollment
	Action              AutomationAction
	Target              AutomationTarget
	OwnerMayActOnTarget bool
}

// ProposalDenied explains a refusal for audit logs and tests. It matches
// ErrUnauthorized so callers can treat every refusal alike on the wire.
type ProposalDenied struct{ Reason string }

func (e *ProposalDenied) Error() string { return "proposal denied: " + e.Reason }

// Is lets errors.Is(err, ErrUnauthorized) hold for every refusal.
func (e *ProposalDenied) Is(target error) bool { return target == ErrUnauthorized }

func deny(reason string) error { return &ProposalDenied{Reason: reason} }

// Refusal reasons, in the order AuthorizeProposal checks them.
const (
	DenyCallerKind      = "only an enrolled API key can propose"
	DenyTransportScope  = "key lacks the full transport scope"
	DenyNotEnrolled     = "key is not enrolled"
	DenyWrongKey        = "enrollment belongs to another key or owner"
	DenyEnrollmentEnded = "enrollment expired or was revoked"
	DenyOwnerInactive   = "owner is disabled"
	DenyPrivilegeChange = "owner privileges changed since enrollment"
	DenyAdminOnly       = "proposals are limited to administrators"
	DenyAction          = "action is not enrolled"
	DenyTarget          = "target is outside the enrollment"
	DenyOwnerRights     = "owner cannot make this change"
)

// AuthorizeProposal allows a proposal only at the intersection of the
// enrollment, the owner's live rights and the target. With no enrollment it
// always refuses, which is the state of every key made before L01 and of
// every key not made through owner self-enrollment.
func AuthorizeProposal(policy AutomationPolicy, req ProposalRequest, now time.Time) error {
	if req.Caller != CallerAPIKey {
		// Sessions approve rather than propose, and OAuth apps stay read-only.
		return deny(DenyCallerKind)
	}
	scope := req.Transport.requiredScope()
	if scope == "" || !slices.Contains(req.KeyScopes, scope) {
		return deny(DenyTransportScope)
	}
	e := req.Enrollment
	if e == nil {
		return deny(DenyNotEnrolled)
	}
	if e.KeyID != req.KeyID || e.OwnerID != req.Owner.UserID || e.EnrolledBy != e.OwnerID {
		return deny(DenyWrongKey)
	}
	if e.RevokedAt != nil || !now.Before(e.ExpiresAt) {
		return deny(DenyEnrollmentEnded)
	}
	if !req.Owner.Active {
		return deny(DenyOwnerInactive)
	}
	if e.OwnerPrivilegeRevision != req.Owner.PrivilegeRevision {
		return deny(DenyPrivilegeChange)
	}
	if policy.AdminOnly && !req.Owner.IsAdmin {
		return deny(DenyAdminOnly)
	}
	if !KnownAutomationAction(req.Action) || !slices.Contains(e.Actions, req.Action) {
		return deny(DenyAction)
	}
	if !e.covers(req.Target) {
		return deny(DenyTarget)
	}
	if !req.OwnerMayActOnTarget {
		return deny(DenyOwnerRights)
	}
	return nil
}

// ValidateAutomationEnrollment checks a new enrollment before it is stored.
// ownerMayActOnTargets reports whether the owner can currently edit every
// listed monitor and group. The key must be newly created for enrollment and
// carry a full transport scope; that pairing is enforced where keys are made.
func ValidateAutomationEnrollment(policy AutomationPolicy, e AutomationEnrollment, owner AutomationOwner, keyScopes []string, ownerMayActOnTargets bool, now time.Time) error {
	switch {
	case e.EnrolledBy != owner.UserID || e.OwnerID != owner.UserID:
		return deny(DenyWrongKey)
	case !owner.Active:
		return deny(DenyOwnerInactive)
	case policy.AdminOnly && !owner.IsAdmin:
		return deny(DenyAdminOnly)
	case e.OwnerPrivilegeRevision != owner.PrivilegeRevision:
		return deny(DenyPrivilegeChange)
	case !slices.Contains(keyScopes, MCPAutomationScope):
		return deny(DenyTransportScope)
	case !ownerMayActOnTargets:
		return deny(DenyOwnerRights)
	}
	if len(e.Actions) == 0 {
		return validation("choose at least one action")
	}
	for i, a := range e.Actions {
		if !KnownAutomationAction(a) || slices.Contains(e.Actions[:i], a) {
			return validation("unknown or repeated action")
		}
	}
	if len(e.MonitorIDs) == 0 && len(e.GroupIDs) == 0 {
		return validation("choose at least one monitor or group")
	}
	if policy.MaxEnrollmentAge <= 0 || !e.ExpiresAt.After(now) || e.ExpiresAt.After(now.Add(policy.MaxEnrollmentAge)) {
		return validation("expiry is outside the allowed lifetime")
	}
	return nil
}

func validation(msg string) error { return &enrollmentInvalid{msg} }

type enrollmentInvalid struct{ msg string }

func (e *enrollmentInvalid) Error() string        { return "enrollment invalid: " + e.msg }
func (e *enrollmentInvalid) Is(target error) bool { return target == ErrValidation }
