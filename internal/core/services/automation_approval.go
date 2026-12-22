package services

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

// AutomationApproval checks the human proof for one prepared automation plan
// (P02). The ratified method is passkey only, with user verification (PIN or
// biometric) required: there is no password, TOTP or login fallback. Each
// challenge is stored durably, bound to the plan digest and the signed-in
// session, so any replica can verify the answer.
//
// Verifying a proof applies nothing. VerifyApproval returns the challenge
// binding, and the applying commit spends it in the same transaction as its
// effect. The signed-in review routes (L01) call it through AutomationReviews.
type AutomationApproval struct {
	users      ports.UserRepository
	creds      ports.WebAuthnCredentialRepository
	passkeys   ports.WebAuthnApprover
	journal    ports.AutomationJournal
	challenges ports.AutomationChallengeStore
	clock      ports.Clock

	// Optional: set by WithApplier. Without them ApproveAndApply refuses.
	applier ports.AutomationApplier
	bus     ports.EventBus
	scopes  scopeInvalidator

	// validateConfig rechecks the stored plan with the shared checker
	// validation before it is applied (WithConfigValidator).
	validateConfig ports.MonitorConfigValidator
}

// WithConfigValidator rechecks each plan with the checker validation every
// other monitor create uses before applying it, so a plan prepared under
// older rules cannot apply settings the current checker refuses.
func (a *AutomationApproval) WithConfigValidator(v ports.MonitorConfigValidator) *AutomationApproval {
	a.validateConfig = v
	return a
}

// scopeInvalidator drops a user's cached monitor visibility after a commit
// that granted them a new monitor (AccessService.InvalidateUser).
type scopeInvalidator interface {
	InvalidateUser(userID int64)
}

// WithApplier enables ApproveAndApply. bus and scopes may be nil.
func (a *AutomationApproval) WithApplier(applier ports.AutomationApplier, bus ports.EventBus, scopes scopeInvalidator) *AutomationApproval {
	a.applier, a.bus, a.scopes = applier, bus, scopes
	return a
}

// ApproveAndApply verifies the owner's passkey answer and applies the plan
// in one database commit under the pilot policy. The monitor is created
// paused. Events and cache updates happen only after the commit. A refusal
// at any point applies nothing; the owner starts a new approval.
func (a *AutomationApproval) ApproveAndApply(ctx context.Context, userID int64, sessionToken, operationID string, response []byte) (domain.AutomationReceipt, error) {
	if a.applier == nil {
		return domain.AutomationReceipt{}, fmt.Errorf("automation approval: %w: applying plans is not enabled", domain.ErrValidation)
	}
	if a.validateConfig != nil {
		// Checked before the passkey answer is used, so a refusal spends nothing.
		op, err := a.journal.Operation(ctx, userID, operationID)
		if err == nil && op.Action == domain.ActionMonitorCreate {
			cmd, err := domain.DecodeAutomationHTTPCreate(op.Command)
			if err != nil {
				return domain.AutomationReceipt{}, err
			}
			if err := checkAutomationMonitor(a.validateConfig, cmd); err != nil {
				return domain.AutomationReceipt{}, err
			}
		}
	}
	binding, err := a.VerifyApproval(ctx, userID, sessionToken, operationID, response)
	if err != nil {
		return domain.AutomationReceipt{}, err
	}
	receipt, monitor, err := a.applier.ApplyAutomationCreate(ctx, domain.PilotAutomationPolicy(), binding, userID)
	if err != nil {
		return domain.AutomationReceipt{}, err
	}
	if a.scopes != nil {
		a.scopes.InvalidateUser(userID)
	}
	if a.bus != nil && monitor != nil {
		_ = a.bus.Publish(ctx, ports.Event{Type: "monitor.update", Payload: monitor})
	}
	return receipt, nil
}

// NewAutomationApproval wires the approval checks.
func NewAutomationApproval(users ports.UserRepository, creds ports.WebAuthnCredentialRepository,
	passkeys ports.WebAuthnApprover, journal ports.AutomationJournal,
	challenges ports.AutomationChallengeStore, clock ports.Clock) *AutomationApproval {
	return &AutomationApproval{users: users, creds: creds, passkeys: passkeys, journal: journal, challenges: challenges, clock: clock}
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// approvalContext loads the active owner, their passkeys and their pending
// plan. A settled or expired plan is ports.ErrConflict.
func (a *AutomationApproval) approvalContext(ctx context.Context, userID int64, sessionToken, operationID string) (ports.WebAuthnUser, domain.AutomationOperation, error) {
	if a.passkeys == nil || a.creds == nil {
		return ports.WebAuthnUser{}, domain.AutomationOperation{}, fmt.Errorf("%w", ErrWebAuthnNotConfigured)
	}
	if sessionToken == "" {
		return ports.WebAuthnUser{}, domain.AutomationOperation{}, fmt.Errorf("%w", ErrWebAuthnChallenge)
	}
	user, err := a.users.GetByID(ctx, userID)
	if err != nil {
		return ports.WebAuthnUser{}, domain.AutomationOperation{}, fmt.Errorf("automation approval: load owner: %w", err)
	}
	if !user.Active {
		return ports.WebAuthnUser{}, domain.AutomationOperation{}, fmt.Errorf("%w", ErrUserInactive)
	}
	op, err := a.journal.Operation(ctx, userID, operationID)
	if err != nil {
		return ports.WebAuthnUser{}, domain.AutomationOperation{}, err
	}
	if op.State != domain.OperationPending {
		return ports.WebAuthnUser{}, domain.AutomationOperation{}, ports.ErrConflict
	}
	creds, err := a.creds.ListByUser(ctx, userID)
	if err != nil {
		return ports.WebAuthnUser{}, domain.AutomationOperation{}, fmt.Errorf("automation approval: list passkeys: %w", err)
	}
	if len(creds) == 0 {
		// Passkey only: an owner without one adds a passkey first.
		return ports.WebAuthnUser{}, domain.AutomationOperation{}, fmt.Errorf("%w", ErrWebAuthnNoCredentials)
	}
	return ports.WebAuthnUser{ID: user.ID, Username: user.Username, DisplayName: user.Username, Credentials: creds}, op, nil
}

// BeginApproval issues a challenge for the owner's pending plan in this
// session and returns the passkey options and the challenge's expiry. A new
// challenge replaces any unanswered one for the same plan.
func (a *AutomationApproval) BeginApproval(ctx context.Context, userID int64, sessionToken, operationID string) ([]byte, time.Time, error) {
	wu, op, err := a.approvalContext(ctx, userID, sessionToken, operationID)
	if err != nil {
		return nil, time.Time{}, err
	}
	options, challenge, err := a.passkeys.BeginApproval(wu)
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("automation approval: begin: %w", err)
	}
	issued, err := a.challenges.IssueChallenge(ctx, domain.AutomationChallenge{
		OwnerID: userID, OperationID: op.OperationID, OperationDigest: op.Digest,
		SessionDigest: sha256Hex(sessionToken), ChallengeDigest: sha256Hex(challenge),
	})
	if err != nil {
		return nil, time.Time{}, err
	}
	return options, issued.ExpiresAt, nil
}

// VerifyApproval checks a passkey answer for the owner's pending plan in the
// same session, with user verification required, and records the passkey's
// use. It returns the challenge binding that the applying commit must spend;
// the challenge itself is not spent here and nothing is applied.
func (a *AutomationApproval) VerifyApproval(ctx context.Context, userID int64, sessionToken, operationID string, response []byte) (domain.AutomationChallenge, error) {
	wu, op, err := a.approvalContext(ctx, userID, sessionToken, operationID)
	if err != nil {
		return domain.AutomationChallenge{}, err
	}
	challenge, err := a.passkeys.ApprovalChallenge(response)
	if err != nil {
		return domain.AutomationChallenge{}, fmt.Errorf("%w: %v", ErrWebAuthnChallenge, err)
	}
	cred, err := a.passkeys.FinishApproval(wu, challenge, response)
	if err != nil {
		return domain.AutomationChallenge{}, fmt.Errorf("%w: %v", ErrWebAuthnChallenge, err)
	}
	stored, err := a.creds.GetByCredentialID(ctx, cred.CredentialID)
	if err != nil {
		return domain.AutomationChallenge{}, fmt.Errorf("automation approval: lookup passkey: %w", err)
	}
	if stored.UserID != userID {
		return domain.AutomationChallenge{}, fmt.Errorf("%w", ErrWebAuthnChallenge)
	}
	if err := a.creds.UpdateUsage(ctx, stored.ID, cred.SignCount, cred.Flags, cred.CloneWarning, cred.Attachment, a.clock.Now()); err != nil {
		return domain.AutomationChallenge{}, fmt.Errorf("automation approval: update passkey usage: %w", err)
	}
	binding := domain.AutomationChallenge{
		OwnerID: userID, OperationID: op.OperationID, OperationDigest: op.Digest,
		SessionDigest: sha256Hex(sessionToken), ChallengeDigest: sha256Hex(challenge),
	}
	if err := domain.ValidateAutomationChallenge(binding); err != nil {
		return domain.AutomationChallenge{}, errors.Join(ErrWebAuthnChallenge, err)
	}
	return binding, nil
}
