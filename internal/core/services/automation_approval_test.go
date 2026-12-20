package services

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

// fakeApprover answers with a fixed challenge and records what it verified.
type fakeApprover struct {
	challenge  string
	answered   string // challenge carried by the response
	finishErr  error
	credential []byte
	verified   []string
}

func (f *fakeApprover) BeginApproval(user ports.WebAuthnUser) ([]byte, string, error) {
	if len(user.Credentials) == 0 {
		return nil, "", errors.New("no credentials")
	}
	return []byte(`{"publicKey":{}}`), f.challenge, nil
}

func (f *fakeApprover) ApprovalChallenge([]byte) (string, error) {
	if f.answered == "" {
		return "", errors.New("no challenge")
	}
	return f.answered, nil
}

func (f *fakeApprover) FinishApproval(_ ports.WebAuthnUser, challenge string, _ []byte) (*domain.WebAuthnCredential, error) {
	f.verified = append(f.verified, challenge)
	if f.finishErr != nil {
		return nil, f.finishErr
	}
	return &domain.WebAuthnCredential{CredentialID: f.credential, SignCount: 7, Flags: 0x05, FlagsKnown: true}, nil
}

type fakeApprovalJournal struct {
	ports.AutomationJournal
	op domain.AutomationOperation
}

func (j *fakeApprovalJournal) Operation(_ context.Context, ownerID int64, operationID string) (domain.AutomationOperation, error) {
	if ownerID != j.op.OwnerID || operationID != j.op.OperationID {
		return domain.AutomationOperation{}, ports.ErrNotFound
	}
	return j.op, nil
}

type fakeChallengeStore struct {
	issued []domain.AutomationChallenge
}

func (s *fakeChallengeStore) IssueChallenge(_ context.Context, c domain.AutomationChallenge) (domain.AutomationChallenge, error) {
	c.ExpiresAt = time.Unix(1_800_000_060, 0)
	s.issued = append(s.issued, c)
	return c, nil
}

func (s *fakeChallengeStore) ConsumeChallenge(context.Context, domain.AutomationChallenge) error {
	return errors.New("approval must not spend a challenge")
}

type approvalFixture struct {
	svc        *AutomationApproval
	approver   *fakeApprover
	journal    *fakeApprovalJournal
	challenges *fakeChallengeStore
	creds      *inMemWebAuthnRepo
	users      *inMemUserRepo
	owner      *domain.User
}

func newApprovalFixture(t *testing.T) approvalFixture {
	t.Helper()
	ctx := context.Background()
	users := newInMemUserRepo()
	owner := &domain.User{Username: "owner", Active: true, IsAdmin: true}
	if err := users.Create(ctx, owner); err != nil {
		t.Fatal(err)
	}
	creds := newInMemWebAuthnRepo()
	if err := creds.Create(ctx, &domain.WebAuthnCredential{UserID: owner.ID, CredentialID: []byte("cred-1"), FlagsKnown: true}); err != nil {
		t.Fatal(err)
	}
	f := approvalFixture{
		approver: &fakeApprover{challenge: "challenge-1", answered: "challenge-1", credential: []byte("cred-1")},
		journal: &fakeApprovalJournal{op: domain.AutomationOperation{
			OwnerID: owner.ID, OperationID: "op_ABCDEFGHIJKLMNOPQRSTUVWXYZ", State: domain.OperationPending,
			Digest: sha256Hex("plan"),
		}},
		challenges: &fakeChallengeStore{},
		creds:      creds,
		users:      users,
		owner:      owner,
	}
	f.svc = NewAutomationApproval(users, creds, f.approver, f.journal, f.challenges, &fakeClock{now: time.Unix(1_800_000_000, 0).UTC()})
	return f
}

func TestAutomationApprovalBindsPlanAndSession(t *testing.T) {
	ctx := context.Background()
	f := newApprovalFixture(t)
	opts, expires, err := f.svc.BeginApproval(ctx, f.owner.ID, "session-token", f.journal.op.OperationID)
	if err != nil {
		t.Fatal(err)
	}
	if len(opts) == 0 || expires.IsZero() || len(f.challenges.issued) != 1 {
		t.Fatal("begin did not issue one stored challenge")
	}
	want := domain.AutomationChallenge{
		OwnerID: f.owner.ID, OperationID: f.journal.op.OperationID, OperationDigest: f.journal.op.Digest,
		SessionDigest: sha256Hex("session-token"), ChallengeDigest: sha256Hex("challenge-1"),
	}
	got := f.challenges.issued[0]
	got.ExpiresAt = time.Time{}
	if got != want {
		t.Fatalf("issued %+v, want %+v", got, want)
	}
	binding, err := f.svc.VerifyApproval(ctx, f.owner.ID, "session-token", f.journal.op.OperationID, []byte(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	if binding != want {
		t.Fatalf("verified binding %+v, want %+v", binding, want)
	}
	if len(f.approver.verified) != 1 || f.approver.verified[0] != "challenge-1" {
		t.Fatal("the answer was not verified against its own challenge")
	}
	stored, err := f.creds.GetByCredentialID(ctx, []byte("cred-1"))
	if err != nil || stored.SignCount != 7 || stored.LastUsedAt == nil {
		t.Fatal("passkey use was not recorded")
	}
	// Another session yields another binding, which the stored challenge refuses.
	other, err := f.svc.VerifyApproval(ctx, f.owner.ID, "other-session", f.journal.op.OperationID, []byte(`{}`))
	if err != nil || other.SessionDigest == want.SessionDigest {
		t.Fatal("verification did not bind the presenting session")
	}
}

func TestAutomationApprovalRefusals(t *testing.T) {
	ctx := context.Background()
	cases := map[string]struct {
		setup func(*approvalFixture)
		want  error
	}{
		"no passkey": {func(f *approvalFixture) {
			list, _ := f.creds.ListByUser(ctx, f.owner.ID)
			for _, c := range list {
				_ = f.creds.Delete(ctx, c.ID, f.owner.ID)
			}
		}, ErrWebAuthnNoCredentials},
		"inactive owner": {func(f *approvalFixture) {
			u, _ := f.users.GetByID(ctx, f.owner.ID)
			u.Active = false
			_ = f.users.Update(ctx, u)
		}, ErrUserInactive},
		"settled plan":   {func(f *approvalFixture) { f.journal.op.State = domain.OperationCancelled }, ports.ErrConflict},
		"expired plan":   {func(f *approvalFixture) { f.journal.op.State = domain.OperationExpired }, ports.ErrConflict},
		"another plan":   {func(f *approvalFixture) { f.journal.op.OperationID = "op_ZBCDEFGHIJKLMNOPQRSTUVWXYZ" }, ports.ErrNotFound},
		"no session":     {nil, ErrWebAuthnChallenge},
		"not configured": {func(f *approvalFixture) { f.svc.passkeys = nil }, ErrWebAuthnNotConfigured},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := newApprovalFixture(t)
			if tc.setup != nil {
				tc.setup(&f)
			}
			session := "session-token"
			if name == "no session" {
				session = ""
			}
			if _, _, err := f.svc.BeginApproval(ctx, f.owner.ID, session, "op_ABCDEFGHIJKLMNOPQRSTUVWXYZ"); !errors.Is(err, tc.want) {
				t.Fatalf("begin: want %v, got %v", tc.want, err)
			}
			if _, err := f.svc.VerifyApproval(ctx, f.owner.ID, session, "op_ABCDEFGHIJKLMNOPQRSTUVWXYZ", []byte(`{}`)); !errors.Is(err, tc.want) {
				t.Fatalf("verify: want %v, got %v", tc.want, err)
			}
			if len(f.challenges.issued) != 0 {
				t.Fatal("a refused approval issued a challenge")
			}
		})
	}

	t.Run("failed assertion", func(t *testing.T) {
		f := newApprovalFixture(t)
		f.approver.finishErr = errors.New("user verification missing")
		if _, err := f.svc.VerifyApproval(ctx, f.owner.ID, "session-token", f.journal.op.OperationID, []byte(`{}`)); !errors.Is(err, ErrWebAuthnChallenge) {
			t.Fatalf("want challenge error, got %v", err)
		}
		stored, _ := f.creds.GetByCredentialID(ctx, []byte("cred-1"))
		if stored.LastUsedAt != nil {
			t.Fatal("a failed assertion recorded passkey use")
		}
	})
	t.Run("another user's passkey", func(t *testing.T) {
		f := newApprovalFixture(t)
		other := &domain.User{Username: "other", Active: true}
		if err := f.users.Create(ctx, other); err != nil {
			t.Fatal(err)
		}
		if err := f.creds.Create(ctx, &domain.WebAuthnCredential{UserID: other.ID, CredentialID: []byte("cred-2"), FlagsKnown: true}); err != nil {
			t.Fatal(err)
		}
		f.approver.credential = []byte("cred-2")
		if _, err := f.svc.VerifyApproval(ctx, f.owner.ID, "session-token", f.journal.op.OperationID, []byte(`{}`)); !errors.Is(err, ErrWebAuthnChallenge) {
			t.Fatalf("want challenge error, got %v", err)
		}
	})
}
