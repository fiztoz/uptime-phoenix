package ports

import (
	"context"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

// AutomationEnrollmentStore keeps the records that let one new API key
// propose lifecycle changes (P01 policy, P02 storage). Every method locks the
// owner first and checks stored state on the database clock. It enforces
// storage invariants only; callers still run domain.ValidateAutomationEnrollment
// and the owner's live target rights.
type AutomationEnrollmentStore interface {
	// CreateEnrollment stores e for an active, unused key of its owner that
	// carries a full transport scope and has never been enrolled. It returns
	// the new ID, ErrConflict for a key already enrolled, and ErrNotFound when
	// the owner, key or privilege revision does not match.
	CreateEnrollment(ctx context.Context, e domain.AutomationEnrollment) (int64, error)
	// EnrollmentForKey returns the key's enrollment, revoked or not.
	EnrollmentForKey(ctx context.Context, keyID int64) (domain.AutomationEnrollment, error)
	// RevokeEnrollment ends the owner's enrollment and invalidates its
	// pending plans in the same commit.
	RevokeEnrollment(ctx context.Context, ownerID, enrollmentID int64) error
}

// AutomationJournal stores prepared plans across replicas. A plan is never an
// effect: no method here changes a monitor.
type AutomationJournal interface {
	// Prepare stores a pending plan for a live, matching enrollment, or returns
	// the plan already stored for the same owner, key, action and request ID
	// with replay=true. Different content under that request ID is ErrConflict.
	Prepare(ctx context.Context, op domain.AutomationOperation) (stored domain.AutomationOperation, replay bool, err error)
	// Operation returns the owner's plan. A pending plan past its expiry reads
	// as expired even before Sweep records it.
	Operation(ctx context.Context, ownerID int64, operationID string) (domain.AutomationOperation, error)
	// Cancel ends the owner's pending, unexpired plan. It returns ErrConflict
	// for a plan that already settled and ErrNotFound for anyone else's.
	Cancel(ctx context.Context, ownerID int64, operationID string) error
	// Sweep records expiry of pending plans and deletes settled plans past
	// the replay retention.
	Sweep(ctx context.Context) (expired, pruned int64, err error)
}

// AutomationChallengeStore keeps the single-use challenges a human proof must
// answer before a plan is applied. It stores digests only and decides nothing
// about which proof is acceptable.
type AutomationChallengeStore interface {
	// IssueChallenge binds a new challenge to the owner's pending, unexpired
	// plan and session, replacing any unspent challenge for that plan. It sets
	// ExpiresAt to at most 60 seconds of database time, never past the plan.
	// A settled plan is ErrConflict; anyone else's plan is ErrNotFound.
	IssueChallenge(ctx context.Context, c domain.AutomationChallenge) (domain.AutomationChallenge, error)
	// ConsumeChallenge spends the matching challenge once, across replicas,
	// while its plan is still pending and unexpired. Any mismatch or reuse is
	// ErrNotFound and spends nothing. Spending applies nothing by itself.
	ConsumeChallenge(ctx context.Context, c domain.AutomationChallenge) error
}

// AutomationApplier applies one approved plan in a single transaction that
// rechecks every authority, spends the approval challenge, writes the effect,
// settles the plan with a receipt and writes the audit record. Any failure
// leaves no effect, the plan pending and the challenge unspent.
type AutomationApplier interface {
	// ApplyAutomationCreate applies a monitor.create plan as a paused HTTP
	// monitor and returns the receipt and the created monitor.
	ApplyAutomationCreate(ctx context.Context, policy domain.AutomationPolicy, c domain.AutomationChallenge, approverID int64) (domain.AutomationReceipt, *domain.Monitor, error)
}

// AutomationKeyEnroller creates enrolled keys for owner self-enrollment (L01).
// A new key and its enrollment are made in the same commit that spends the
// owner's passkey challenge, so a key is never left half enrolled and an
// answer is never used twice.
type AutomationKeyEnroller interface {
	// IssueEnrollmentChallenge stores a challenge for the active owner in one
	// session, valid for at most 60 seconds of database time. It replaces any
	// unspent enrollment challenge of that owner and session.
	IssueEnrollmentChallenge(ctx context.Context, c domain.AutomationEnrollmentChallenge) (domain.AutomationEnrollmentChallenge, error)
	// CreateEnrolledKey spends c, stores key and stores e for it, all in one
	// commit. It sets key.ID and returns the stored enrollment. A spent,
	// expired or mismatched challenge is ErrNotFound and stores nothing.
	CreateEnrolledKey(ctx context.Context, c domain.AutomationEnrollmentChallenge, key *domain.APIKey, e domain.AutomationEnrollment) (domain.AutomationEnrollment, error)
	// ListEnrollments returns the owner's enrollments, newest first, revoked
	// ones included.
	ListEnrollments(ctx context.Context, ownerID int64) ([]domain.AutomationEnrollmentSummary, error)
}
