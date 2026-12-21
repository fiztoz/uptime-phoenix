package domain

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"
)

// This file defines the P02 operation journal records
// (advisor-plans/001-api-mcp-webmcp.md, section 7). A stored plan executes
// nothing; only the owner's passkey approval applies it.

// AutomationEnrollmentAgeCeiling is the longest an enrollment may last in any
// policy. Storage refuses a longer one even if a caller skipped validation.
const AutomationEnrollmentAgeCeiling = 30 * 24 * time.Hour

// AutomationPlanLifetime is how long a prepared plan waits for review. It is
// counted on the database clock and never extended by a read or a retry.
const AutomationPlanLifetime = 5 * time.Minute

// AutomationReplayRetention is how long a settled plan stays in the journal so
// a retried prepare returns the original plan instead of a new one. After it,
// the same request ID starts a new plan.
const AutomationReplayRetention = 24 * time.Hour

// AutomationCommandMaxBytes bounds the stored canonical command.
const AutomationCommandMaxBytes = 16 << 10

// Limits on what one key can prepare. They bound the rows a leaked or
// looping key can write and how long it can hold its owner's lock. A replay
// of a stored request is never counted.
const (
	// AutomationMaxPendingPlansPerKey is how many plans may wait for approval
	// at once for one key.
	AutomationMaxPendingPlansPerKey = 10
	// AutomationMaxPlansPerKeyPerHour is how many new plans one key may
	// prepare in any 60 minutes of database time.
	AutomationMaxPlansPerKeyPerHour = 60
)

// ErrAutomationPlanLimit refuses a new plan over one of the per-key limits.
var ErrAutomationPlanLimit = errors.New("automation plan limit reached")

// AutomationSchemaVersion is the version of the canonical command and digest
// encoding written by this release.
const AutomationSchemaVersion = 1

// AutomationOperationState is where a stored plan stands.
type AutomationOperationState string

const (
	OperationPending        AutomationOperationState = "pending_confirmation"
	OperationCancelled      AutomationOperationState = "cancelled" //nolint:misspell // state name from the plan (001 section 7)
	OperationExpired        AutomationOperationState = "expired"
	OperationInvalidated    AutomationOperationState = "invalidated"
	OperationFailedNoEffect AutomationOperationState = "failed_no_effect"
	OperationApplied        AutomationOperationState = "applied"
)

// Terminal reports whether no further transition is allowed from s.
func (s AutomationOperationState) Terminal() bool {
	switch s {
	case OperationCancelled, OperationExpired, OperationInvalidated,
		OperationFailedNoEffect, OperationApplied:
		return true
	}
	return false
}

// Reasons recorded when a pending plan is invalidated. They are generic on
// purpose: a reader who lost access learns nothing about why.
const (
	InvalidEnrollmentRevoked = "enrollment_revoked"
	InvalidPrivilegeChanged  = "privilege_changed"
)

// AutomationOperation is one prepared plan in the journal. The command is the
// canonical, secret-free form of the requested change; it never holds a model
// prompt, a key, an assertion or secret checker settings.
type AutomationOperation struct {
	ID int64
	// OperationID is the opaque public identifier. It is not a credential.
	OperationID string
	OwnerID     int64
	KeyID       int64
	// EnrollmentID and EnrollmentRevision bind the plan to the enrollment
	// that allowed it. OwnerPrivilegeRevision binds it to the owner's roles.
	EnrollmentID           int64
	EnrollmentRevision     int64
	OwnerPrivilegeRevision int64
	Origin                 AutomationTransport
	Action                 AutomationAction
	SchemaVersion          int
	// RequestID is the client's idempotency key, unique per owner, key and action.
	RequestID string
	Target    AutomationTarget
	Command   string
	// IntentDigest identifies the request regardless of when it was made, so
	// a replay with the same content is recognized. Digest also covers the
	// operation ID and expiry, and is what a confirmation must name.
	IntentDigest  string
	Digest        string
	State         AutomationOperationState
	StateVersion  int64
	InvalidReason string
	// Receipt is the stored outcome of an applied plan (EncodeAutomationReceipt).
	Receipt   string
	CreatedAt time.Time
	ExpiresAt time.Time
	SettledAt *time.Time
}

// ValidateAutomationIntent checks the parts of a plan the caller supplies
// before storage assigns its identity, times and digests.
func ValidateAutomationIntent(op AutomationOperation) error {
	switch {
	case op.OwnerID <= 0 || op.KeyID <= 0 || op.EnrollmentID <= 0 || op.EnrollmentRevision <= 0:
		return validation("plan needs an owner, key and enrollment")
	case op.Origin.requiredScope() == "":
		return validation("unknown origin")
	case !KnownAutomationAction(op.Action):
		return validation("unknown action")
	case op.SchemaVersion != AutomationSchemaVersion:
		return validation("unsupported schema version")
	case !validRequestID(op.RequestID):
		return validation("request ID must be 1 to 128 visible ASCII characters")
	case op.Target.MonitorID < 0 || (op.Target.MonitorID == 0) == (op.Target.GroupID == nil):
		return validation("plan needs exactly one monitor or group target")
	case op.Target.GroupID != nil && *op.Target.GroupID <= 0:
		return validation("invalid group target")
	case op.Action == ActionMonitorCreate && op.Target.GroupID == nil:
		return validation("a create targets its destination group")
	case op.Action != ActionMonitorCreate && op.Target.MonitorID == 0:
		return validation("this action targets an existing monitor")
	}
	if len(op.Command) == 0 || len(op.Command) > AutomationCommandMaxBytes || !json.Valid([]byte(op.Command)) ||
		op.Command[0] != '{' {
		return validation("command must be a JSON object within the size limit")
	}
	return nil
}

func validRequestID(id string) bool {
	if len(id) == 0 || len(id) > 128 {
		return false
	}
	for i := 0; i < len(id); i++ {
		if id[i] <= ' ' || id[i] > '~' {
			return false
		}
	}
	return true
}

// ValidOperationID reports whether id has the shape storage issues:
// "op_" followed by 26 base32 characters (128 random bits).
func ValidOperationID(id string) bool {
	if len(id) != 29 || id[:3] != "op_" {
		return false
	}
	for i := 3; i < len(id); i++ {
		c := id[i]
		if (c < 'A' || c > 'Z') && (c < '2' || c > '7') {
			return false
		}
	}
	return true
}

// digestWriter hashes length-prefixed fields so no two field lists share an encoding.
type digestWriter struct{ buf []byte }

func (w *digestWriter) str(s string) {
	w.buf = binary.BigEndian.AppendUint32(w.buf, uint32(len(s)))
	w.buf = append(w.buf, s...)
}

func (w *digestWriter) num(n int64) { w.buf = binary.BigEndian.AppendUint64(w.buf, uint64(n)) }

func (w *digestWriter) sum() string {
	d := sha256.Sum256(w.buf)
	return hex.EncodeToString(d[:])
}

func (op *AutomationOperation) writeIntent(w *digestWriter) {
	w.str("phoenix.automation.intent")
	w.num(int64(op.SchemaVersion))
	w.num(op.OwnerID)
	w.num(op.KeyID)
	w.num(op.EnrollmentID)
	w.num(op.EnrollmentRevision)
	w.num(op.OwnerPrivilegeRevision)
	w.str(string(op.Origin))
	w.str(string(op.Action))
	w.num(op.Target.MonitorID)
	group := int64(-1)
	if op.Target.GroupID != nil {
		group = *op.Target.GroupID
	}
	w.num(group)
	w.str(op.Command)
}

// AutomationIntentDigest identifies a request's content for idempotent replay.
func AutomationIntentDigest(op AutomationOperation) string {
	var w digestWriter
	op.writeIntent(&w)
	return w.sum()
}

// AutomationOperationDigest binds the intent to one stored plan and its
// expiry, which storage assigns on the database clock in whole seconds.
func AutomationOperationDigest(op AutomationOperation) string {
	var w digestWriter
	op.writeIntent(&w)
	w.str("phoenix.automation.plan")
	w.str(op.OperationID)
	w.num(op.ExpiresAt.Unix())
	return w.sum()
}

// AutomationChallengeLifetime bounds how long a human has to answer one
// approval challenge. It never outlasts the plan it belongs to.
const AutomationChallengeLifetime = 60 * time.Second

// AutomationChallenge is one single-use challenge that a human proof must
// answer before a plan can be applied. It binds the plan (whose digest
// already covers the action, owner, original key and its revisions and the
// plan's expiry) to one signed-in session. Only digests are stored: never the
// challenge itself, the session token or any assertion. Which proofs may
// answer it is decided separately (decision log: human verification).
type AutomationChallenge struct {
	OwnerID     int64
	OperationID string
	// OperationDigest must equal the stored plan's Digest.
	OperationDigest string
	// SessionDigest is the SHA-256 of the signed-in session's token.
	SessionDigest string
	// ChallengeDigest is the SHA-256 of the random challenge sent to the browser.
	ChallengeDigest string
	ExpiresAt       time.Time
}

// ValidAutomationDigest reports whether d is a lowercase hex SHA-256 digest.
func ValidAutomationDigest(d string) bool {
	if len(d) != 2*sha256.Size {
		return false
	}
	for i := 0; i < len(d); i++ {
		if (d[i] < '0' || d[i] > '9') && (d[i] < 'a' || d[i] > 'f') {
			return false
		}
	}
	return true
}

// ValidateAutomationChallenge checks the bindings a caller supplies.
func ValidateAutomationChallenge(c AutomationChallenge) error {
	if c.OwnerID <= 0 || !ValidOperationID(c.OperationID) || !ValidAutomationDigest(c.OperationDigest) ||
		!ValidAutomationDigest(c.SessionDigest) || !ValidAutomationDigest(c.ChallengeDigest) {
		return validation("challenge needs an owner, plan, plan digest, session and challenge digest")
	}
	return nil
}

// AutomationEnrollableActions returns the actions an owner can enroll a key
// for in this release. L01 ships monitor.create only; later slices add more.
func AutomationEnrollableActions() []AutomationAction {
	return []AutomationAction{ActionMonitorCreate}
}

// AutomationEnrollmentChallenge is the single-use passkey challenge an owner
// answers to create an enrolled key. Only digests are stored, bound to the
// owner and the signed-in session.
type AutomationEnrollmentChallenge struct {
	OwnerID         int64
	SessionDigest   string
	ChallengeDigest string
	ExpiresAt       time.Time
}

// ValidateAutomationEnrollmentChallenge checks the binding's shape.
func ValidateAutomationEnrollmentChallenge(c AutomationEnrollmentChallenge) error {
	if c.OwnerID <= 0 || !ValidAutomationDigest(c.SessionDigest) || !ValidAutomationDigest(c.ChallengeDigest) ||
		c.SessionDigest == c.ChallengeDigest {
		return validation("enrollment challenge needs an owner and two distinct digests")
	}
	return nil
}

// AutomationEnrollmentSummary is one enrollment as its owner sees it in
// settings, with the name and last use of its key.
type AutomationEnrollmentSummary struct {
	Enrollment    AutomationEnrollment
	KeyName       string
	KeyLastUsedAt *time.Time
	CreatedAt     time.Time
}
