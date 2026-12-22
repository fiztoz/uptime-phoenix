package services

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

// Limits on owner self-enrollment (L01).
const (
	// MaxAutomationEnrollmentDays is the longest enrollment an owner can pick.
	MaxAutomationEnrollmentDays = int(domain.AutomationEnrollmentAgeCeiling / (24 * time.Hour))
	// MaxAutomationEnrollmentGroups bounds the folders one key may plan for.
	MaxAutomationEnrollmentGroups = 20
	maxAutomationKeyName          = 100
	// automationClockSlack keeps a requested lifetime inside the ceiling when
	// this replica's clock runs slightly ahead of the database clock.
	automationClockSlack = time.Minute
)

// automationRights are the owner's live monitor-creation rights
// (AccessService). Callers pass a WithLiveAccess context.
type automationRights interface {
	CanCreateMonitorInGroup(ctx context.Context, userID int64, groupID *int64) (bool, error)
	CanUseMonitorType(ctx context.Context, userID int64, monitorType string) (bool, error)
}

// ownerMayCreateIn reports whether the owner may create an HTTP monitor in an
// existing group right now. A missing group is false, so an admin cannot
// enroll or plan for a folder that does not exist.
func ownerMayCreateIn(ctx context.Context, rights automationRights, groups ports.MonitorGroupRepository, userID, groupID int64) (bool, error) {
	if groupID <= 0 {
		return false, nil
	}
	if _, err := groups.GetByID(ctx, groupID); err != nil {
		if isNotFound(err) {
			return false, nil
		}
		return false, err
	}
	ctx = WithLiveAccess(ctx)
	ok, err := rights.CanCreateMonitorInGroup(ctx, userID, &groupID)
	if err != nil || !ok {
		return false, err
	}
	return rights.CanUseMonitorType(ctx, userID, "http")
}

func automationOwner(u *domain.User) domain.AutomationOwner {
	return domain.AutomationOwner{UserID: u.ID, Active: u.Active, IsAdmin: u.IsAdmin, PrivilegeRevision: u.PrivilegeRevision}
}

// AutomationEnrollmentRequest is what an owner chooses when making an
// enrolled key in settings.
type AutomationEnrollmentRequest struct {
	Name     string
	GroupIDs []int64
	Days     int
}

// AutomationEnrollments lets an owner make a new MCP key that can prepare
// monitor changes for chosen folders (option 3, owner self-enrollment). Each
// enrollment is proven with a fresh passkey answer that requires user
// verification; the key, its enrollment and the spent challenge are stored in
// one commit. Existing keys are never enrolled, so they gain nothing.
type AutomationEnrollments struct {
	users       ports.UserRepository
	creds       ports.WebAuthnCredentialRepository
	passkeys    ports.WebAuthnApprover
	keys        ports.AutomationKeyEnroller
	enrollments ports.AutomationEnrollmentStore
	groups      ports.MonitorGroupRepository
	rights      automationRights
	clock       ports.Clock
}

// NewAutomationEnrollments wires owner self-enrollment. passkeys may be nil
// when passkeys are not configured; every ceremony then refuses.
func NewAutomationEnrollments(users ports.UserRepository, creds ports.WebAuthnCredentialRepository,
	passkeys ports.WebAuthnApprover, keys ports.AutomationKeyEnroller, enrollments ports.AutomationEnrollmentStore,
	groups ports.MonitorGroupRepository, rights automationRights, clock ports.Clock) *AutomationEnrollments {
	if clock == nil {
		clock = realClock{}
	}
	return &AutomationEnrollments{users: users, creds: creds, passkeys: passkeys, keys: keys,
		enrollments: enrollments, groups: groups, rights: rights, clock: clock}
}

// passkeyOwner loads the active owner allowed by the pilot, with passkeys.
func (s *AutomationEnrollments) passkeyOwner(ctx context.Context, userID int64, sessionToken string) (*domain.User, ports.WebAuthnUser, error) {
	if s.passkeys == nil || s.creds == nil {
		return nil, ports.WebAuthnUser{}, fmt.Errorf("%w", ErrWebAuthnNotConfigured)
	}
	if sessionToken == "" {
		return nil, ports.WebAuthnUser{}, fmt.Errorf("%w", ErrWebAuthnChallenge)
	}
	user, err := s.users.GetByID(ctx, userID)
	if err != nil {
		return nil, ports.WebAuthnUser{}, fmt.Errorf("automation enrollment: load owner: %w", err)
	}
	if !user.Active {
		return nil, ports.WebAuthnUser{}, fmt.Errorf("%w", ErrUserInactive)
	}
	if domain.PilotAutomationPolicy().AdminOnly && !user.IsAdmin {
		return nil, ports.WebAuthnUser{}, &domain.ProposalDenied{Reason: domain.DenyAdminOnly}
	}
	creds, err := s.creds.ListByUser(ctx, userID)
	if err != nil {
		return nil, ports.WebAuthnUser{}, fmt.Errorf("automation enrollment: list passkeys: %w", err)
	}
	if len(creds) == 0 {
		// Passkey only: an owner without one adds a passkey first.
		return nil, ports.WebAuthnUser{}, fmt.Errorf("%w", ErrWebAuthnNoCredentials)
	}
	return user, ports.WebAuthnUser{ID: user.ID, Username: user.Username, DisplayName: user.Username, Credentials: creds}, nil
}

// enrollmentBinding is what the stored enrollment challenge is bound to: the
// signed-in session and the owner's exact choices. A passkey answer given
// for one set of folders, days and name cannot enroll another.
func enrollmentBinding(sessionToken string, req AutomationEnrollmentRequest) string {
	groups := make([]string, len(req.GroupIDs))
	for i, g := range req.GroupIDs {
		groups[i] = fmt.Sprint(g)
	}
	return sha256Hex(sessionToken + "\x00" + req.Name + "\x00" + strings.Join(groups, ",") + "\x00" + fmt.Sprint(req.Days))
}

// BeginEnrollment issues a passkey challenge for making the enrolled key
// described by req in this session and returns the browser options and the
// challenge's expiry. FinishEnrollment must name the same choices.
func (s *AutomationEnrollments) BeginEnrollment(ctx context.Context, userID int64, sessionToken string, req AutomationEnrollmentRequest) ([]byte, time.Time, error) {
	req, err := normalizeEnrollmentRequest(req)
	if err != nil {
		return nil, time.Time{}, err
	}
	_, wu, err := s.passkeyOwner(ctx, userID, sessionToken)
	if err != nil {
		return nil, time.Time{}, err
	}
	options, challenge, err := s.passkeys.BeginApproval(wu)
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("automation enrollment: begin: %w", err)
	}
	issued, err := s.keys.IssueEnrollmentChallenge(ctx, domain.AutomationEnrollmentChallenge{
		OwnerID: userID, SessionDigest: enrollmentBinding(sessionToken, req), ChallengeDigest: sha256Hex(challenge),
	})
	if err != nil {
		return nil, time.Time{}, err
	}
	return options, issued.ExpiresAt, nil
}

// normalizeEnrollmentRequest trims the name and returns the groups sorted.
func normalizeEnrollmentRequest(req AutomationEnrollmentRequest) (AutomationEnrollmentRequest, error) {
	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" {
		req.Name = "MCP automation"
	}
	if utf8.RuneCountInString(req.Name) > maxAutomationKeyName {
		return req, fmt.Errorf("%w: key name is at most %d characters", domain.ErrValidation, maxAutomationKeyName)
	}
	if req.Days < 1 || req.Days > MaxAutomationEnrollmentDays {
		return req, fmt.Errorf("%w: choose 1 to %d days", domain.ErrValidation, MaxAutomationEnrollmentDays)
	}
	groups := slices.Clone(req.GroupIDs)
	slices.Sort(groups)
	if len(groups) == 0 || len(groups) > MaxAutomationEnrollmentGroups || groups[0] <= 0 ||
		len(slices.Compact(slices.Clone(groups))) != len(groups) {
		return req, fmt.Errorf("%w: choose 1 to %d different folders", domain.ErrValidation, MaxAutomationEnrollmentGroups)
	}
	req.GroupIDs = groups
	return req, nil
}

// FinishEnrollment verifies the owner's passkey answer and makes a new MCP
// key enrolled to create monitors in the chosen folders. It returns the key
// in plain text once; Phoenix keeps only its digest. The key expires with its
// enrollment.
func (s *AutomationEnrollments) FinishEnrollment(ctx context.Context, userID int64, sessionToken string, req AutomationEnrollmentRequest, response []byte) (string, domain.AutomationEnrollmentSummary, error) {
	plaintext, e, key, err := s.finishEnrollment(ctx, userID, sessionToken, req, response)
	if err != nil {
		return "", domain.AutomationEnrollmentSummary{}, err
	}
	return plaintext, domain.AutomationEnrollmentSummary{Enrollment: e, KeyName: key.Name, CreatedAt: key.CreatedAt}, nil
}

func (s *AutomationEnrollments) finishEnrollment(ctx context.Context, userID int64, sessionToken string, req AutomationEnrollmentRequest, response []byte) (string, domain.AutomationEnrollment, *domain.APIKey, error) {
	req, err := normalizeEnrollmentRequest(req)
	if err != nil {
		return "", domain.AutomationEnrollment{}, nil, err
	}
	user, wu, err := s.passkeyOwner(ctx, userID, sessionToken)
	if err != nil {
		return "", domain.AutomationEnrollment{}, nil, err
	}
	mayAct := true
	for _, g := range req.GroupIDs {
		ok, err := ownerMayCreateIn(ctx, s.rights, s.groups, userID, g)
		if err != nil {
			return "", domain.AutomationEnrollment{}, nil, fmt.Errorf("automation enrollment: check folder: %w", err)
		}
		mayAct = mayAct && ok
	}
	now := s.clock.Now().UTC().Truncate(time.Second)
	expires := now.Add(time.Duration(req.Days)*24*time.Hour - automationClockSlack)
	scopes := []string{domain.MCPAutomationScope}
	e := domain.AutomationEnrollment{
		OwnerID: userID, EnrolledBy: userID, OwnerPrivilegeRevision: user.PrivilegeRevision,
		Actions: domain.AutomationEnrollableActions(), GroupIDs: req.GroupIDs, ExpiresAt: expires,
	}
	if err := domain.ValidateAutomationEnrollment(domain.PilotAutomationPolicy(), e, automationOwner(user), scopes, mayAct, now); err != nil {
		return "", domain.AutomationEnrollment{}, nil, err
	}
	challenge, err := s.passkeys.ApprovalChallenge(response)
	if err != nil {
		return "", domain.AutomationEnrollment{}, nil, fmt.Errorf("%w: %v", ErrWebAuthnChallenge, err)
	}
	cred, err := s.passkeys.FinishApproval(wu, challenge, response)
	if err != nil {
		return "", domain.AutomationEnrollment{}, nil, fmt.Errorf("%w: %v", ErrWebAuthnChallenge, err)
	}
	stored, err := s.creds.GetByCredentialID(ctx, cred.CredentialID)
	if err != nil || stored.UserID != userID {
		return "", domain.AutomationEnrollment{}, nil, fmt.Errorf("%w", ErrWebAuthnChallenge)
	}
	if err := s.creds.UpdateUsage(ctx, stored.ID, cred.SignCount, cred.Flags, cred.CloneWarning, cred.Attachment, s.clock.Now()); err != nil {
		return "", domain.AutomationEnrollment{}, nil, fmt.Errorf("automation enrollment: update passkey usage: %w", err)
	}
	plaintext, err := generateAPIKey()
	if err != nil {
		return "", domain.AutomationEnrollment{}, nil, fmt.Errorf("automation enrollment: make key: %w", err)
	}
	key := &domain.APIKey{
		UserID: userID, Name: req.Name, KeyHash: hashAPIKey(plaintext), Active: true,
		Scopes: scopes, ExpiresAt: &expires, CreatedAt: now,
	}
	enrolled, err := s.keys.CreateEnrolledKey(ctx, domain.AutomationEnrollmentChallenge{
		OwnerID: userID, SessionDigest: enrollmentBinding(sessionToken, req), ChallengeDigest: sha256Hex(challenge),
	}, key, e)
	if err != nil {
		if errors.Is(err, ports.ErrNotFound) {
			return "", domain.AutomationEnrollment{}, nil, fmt.Errorf("%w", ErrWebAuthnChallenge)
		}
		return "", domain.AutomationEnrollment{}, nil, err
	}
	return plaintext, enrolled, key, nil
}

// ListEnrollments returns the owner's enrolled keys, revoked ones included.
func (s *AutomationEnrollments) ListEnrollments(ctx context.Context, userID int64) ([]domain.AutomationEnrollmentSummary, error) {
	return s.keys.ListEnrollments(ctx, userID)
}

// RevokeEnrollment ends one of the owner's enrollments and its pending plans.
// It needs no passkey: ending authority is always allowed.
func (s *AutomationEnrollments) RevokeEnrollment(ctx context.Context, userID, enrollmentID int64) error {
	return s.enrollments.RevokeEnrollment(ctx, userID, enrollmentID)
}

// AutomationProposals is the key-facing side (L01): an enrolled key prepares
// a plan that does nothing until its owner approves it in Phoenix with a
// passkey. Every call rechecks the enrollment, the owner and the owner's live
// rights; the journal rechecks them again under the owner lock.
type AutomationProposals struct {
	users       ports.UserRepository
	enrollments ports.AutomationEnrollmentStore
	journal     ports.AutomationJournal
	groups      ports.MonitorGroupRepository
	rights      automationRights
	clock       ports.Clock

	// validateConfig is the shared checker validation (WithConfigValidator).
	validateConfig ports.MonitorConfigValidator
}

// WithConfigValidator makes every plan also pass the checker validation that
// every other monitor create uses, on top of the plan's own allowlist.
func (p *AutomationProposals) WithConfigValidator(v ports.MonitorConfigValidator) *AutomationProposals {
	p.validateConfig = v
	return p
}

// checkAutomationMonitor runs the shared checker validation on the monitor a
// plan would create. Without a validator only the plan's own rules apply.
func checkAutomationMonitor(validate ports.MonitorConfigValidator, cmd domain.AutomationHTTPCreate) error {
	if validate == nil {
		return nil
	}
	m := cmd.Monitor(0, 0, time.Time{})
	if err := validate(m.Type, m.Config); err != nil {
		if errors.Is(err, domain.ErrValidation) {
			return err
		}
		return fmt.Errorf("%w: %s", domain.ErrValidation, err.Error())
	}
	return nil
}

// NewAutomationProposals wires the prepare side.
func NewAutomationProposals(users ports.UserRepository, enrollments ports.AutomationEnrollmentStore,
	journal ports.AutomationJournal, groups ports.MonitorGroupRepository, rights automationRights, clock ports.Clock) *AutomationProposals {
	if clock == nil {
		clock = realClock{}
	}
	return &AutomationProposals{users: users, enrollments: enrollments, journal: journal, groups: groups, rights: rights, clock: clock}
}

// Enrolled reports whether the key has ever been enrolled. An enrolled key,
// even revoked or expired, never receives the older direct admin tools.
func (p *AutomationProposals) Enrolled(ctx context.Context, keyID int64) (bool, error) {
	if keyID <= 0 {
		return false, nil
	}
	_, err := p.enrollments.EnrollmentForKey(ctx, keyID)
	if errors.Is(err, ports.ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}

// PrepareCreate stores a plan for a paused HTTP monitor in groupID, arriving
// over transport (MCP or REST). It creates nothing. The same request ID with
// the same fields within 24 hours returns the plan already stored, with
// replay true.
func (p *AutomationProposals) PrepareCreate(ctx context.Context, userID int64, key domain.APIKeyPrincipal, transport domain.AutomationTransport, requestID string, groupID int64, fields map[string]any) (domain.AutomationOperation, bool, error) {
	var enrollment *domain.AutomationEnrollment
	if e, err := p.enrollments.EnrollmentForKey(ctx, key.ID); err == nil {
		enrollment = &e
	} else if !errors.Is(err, ports.ErrNotFound) {
		return domain.AutomationOperation{}, false, err
	}
	user, err := p.users.GetByID(ctx, userID)
	if err != nil {
		return domain.AutomationOperation{}, false, err
	}
	cmd, command, err := domain.NormalizeAutomationHTTPCreate(fields)
	if err != nil {
		return domain.AutomationOperation{}, false, err
	}
	if err := checkAutomationMonitor(p.validateConfig, cmd); err != nil {
		return domain.AutomationOperation{}, false, err
	}
	mayAct, err := ownerMayCreateIn(ctx, p.rights, p.groups, userID, groupID)
	if err != nil {
		return domain.AutomationOperation{}, false, err
	}
	target := domain.AutomationTarget{GroupID: &groupID}
	if err := domain.AuthorizeProposal(domain.PilotAutomationPolicy(), domain.ProposalRequest{
		Caller: domain.CallerAPIKey, Transport: transport, KeyID: key.ID, KeyScopes: key.Scopes,
		Owner: automationOwner(user), Enrollment: enrollment, Action: domain.ActionMonitorCreate,
		Target: target, OwnerMayActOnTarget: mayAct,
	}, p.clock.Now()); err != nil {
		return domain.AutomationOperation{}, false, err
	}
	return p.journal.Prepare(ctx, domain.AutomationOperation{
		OwnerID: userID, KeyID: key.ID, EnrollmentID: enrollment.ID, EnrollmentRevision: enrollment.Revision,
		OwnerPrivilegeRevision: user.PrivilegeRevision, Origin: transport, Action: domain.ActionMonitorCreate,
		SchemaVersion: domain.AutomationSchemaVersion, RequestID: requestID, Target: target, Command: command,
	})
}

// PlanForKey returns one of the key's own plans, so a key can follow what
// happened to what it prepared. Another key's plan is ErrNotFound.
func (p *AutomationProposals) PlanForKey(ctx context.Context, userID, keyID int64, operationID string) (domain.AutomationOperation, error) {
	op, err := p.journal.Operation(ctx, userID, operationID)
	if err != nil {
		return domain.AutomationOperation{}, err
	}
	if op.KeyID != keyID {
		return domain.AutomationOperation{}, ports.ErrNotFound
	}
	return op, nil
}

// AutomationReviews is the signed-in owner's side: read a plan, cancel it,
// and approve it with a passkey (AutomationApproval).
type AutomationReviews struct {
	journal  ports.AutomationJournal
	approval *AutomationApproval
}

// NewAutomationReviews wires the review side.
func NewAutomationReviews(journal ports.AutomationJournal, approval *AutomationApproval) *AutomationReviews {
	return &AutomationReviews{journal: journal, approval: approval}
}

// Plan returns the owner's plan. Anyone else's is ErrNotFound.
func (r *AutomationReviews) Plan(ctx context.Context, userID int64, operationID string) (domain.AutomationOperation, error) {
	return r.journal.Operation(ctx, userID, operationID)
}

// Cancel ends the owner's pending plan. It needs no passkey.
func (r *AutomationReviews) Cancel(ctx context.Context, userID int64, operationID string) error {
	return r.journal.Cancel(ctx, userID, operationID)
}

// BeginApproval starts the passkey ceremony for the owner's pending plan.
func (r *AutomationReviews) BeginApproval(ctx context.Context, userID int64, sessionToken, operationID string) ([]byte, time.Time, error) {
	return r.approval.BeginApproval(ctx, userID, sessionToken, operationID)
}

// Approve verifies the passkey answer and applies the plan in one commit.
func (r *AutomationReviews) Approve(ctx context.Context, userID int64, sessionToken, operationID string, response []byte) (domain.AutomationReceipt, error) {
	return r.approval.ApproveAndApply(ctx, userID, sessionToken, operationID, response)
}
