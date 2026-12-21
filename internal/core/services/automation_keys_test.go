package services

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

type fakeKeyEnroller struct {
	issued    []domain.AutomationEnrollmentChallenge
	spent     []domain.AutomationEnrollmentChallenge
	keys      []*domain.APIKey
	createErr error
}

func (f *fakeKeyEnroller) IssueEnrollmentChallenge(_ context.Context, c domain.AutomationEnrollmentChallenge) (domain.AutomationEnrollmentChallenge, error) {
	c.ExpiresAt = time.Unix(1_800_000_060, 0)
	f.issued = append(f.issued, c)
	return c, nil
}

func (f *fakeKeyEnroller) CreateEnrolledKey(_ context.Context, c domain.AutomationEnrollmentChallenge, key *domain.APIKey, e domain.AutomationEnrollment) (domain.AutomationEnrollment, error) {
	if f.createErr != nil {
		return domain.AutomationEnrollment{}, f.createErr
	}
	f.spent = append(f.spent, c)
	key.ID = int64(100 + len(f.keys))
	f.keys = append(f.keys, key)
	e.ID, e.Revision, e.KeyID = 1, 1, key.ID
	return e, nil
}

func (f *fakeKeyEnroller) ListEnrollments(context.Context, int64) ([]domain.AutomationEnrollmentSummary, error) {
	return nil, nil
}

type fakeEnrollmentStore struct {
	ports.AutomationEnrollmentStore
	byKey map[int64]domain.AutomationEnrollment
}

func (f *fakeEnrollmentStore) EnrollmentForKey(_ context.Context, keyID int64) (domain.AutomationEnrollment, error) {
	e, ok := f.byKey[keyID]
	if !ok {
		return domain.AutomationEnrollment{}, ports.ErrNotFound
	}
	return e, nil
}

type fakeGroups struct {
	ports.MonitorGroupRepository
	ids []int64
}

func (f *fakeGroups) GetByID(_ context.Context, id int64) (*domain.MonitorGroup, error) {
	if !slices.Contains(f.ids, id) {
		return nil, ports.ErrNotFound
	}
	return &domain.MonitorGroup{ID: id}, nil
}

// fakeRights allows creating monitors in the listed groups only.
type fakeRights struct{ groups []int64 }

func (f *fakeRights) CanCreateMonitorInGroup(_ context.Context, _ int64, groupID *int64) (bool, error) {
	return groupID != nil && slices.Contains(f.groups, *groupID), nil
}

func (f *fakeRights) CanUseMonitorType(_ context.Context, _ int64, monitorType string) (bool, error) {
	return monitorType == "http", nil
}

type fakePrepareJournal struct {
	ports.AutomationJournal
	prepared []domain.AutomationOperation
	stored   domain.AutomationOperation
}

func (j *fakePrepareJournal) Prepare(_ context.Context, op domain.AutomationOperation) (domain.AutomationOperation, bool, error) {
	j.prepared = append(j.prepared, op)
	op.OperationID = "op_ABCDEFGHIJKLMNOPQRSTUVWXYZ"
	return op, false, nil
}

func (j *fakePrepareJournal) Operation(_ context.Context, ownerID int64, operationID string) (domain.AutomationOperation, error) {
	if ownerID != j.stored.OwnerID || operationID != j.stored.OperationID {
		return domain.AutomationOperation{}, ports.ErrNotFound
	}
	return j.stored, nil
}

type enrollmentFixture struct {
	svc      *AutomationEnrollments
	approver *fakeApprover
	keys     *fakeKeyEnroller
	rights   *fakeRights
	users    *inMemUserRepo
	creds    *inMemWebAuthnRepo
	owner    *domain.User
	now      time.Time
}

func newEnrollmentFixture(t *testing.T) enrollmentFixture {
	t.Helper()
	ctx := context.Background()
	users := newInMemUserRepo()
	owner := &domain.User{Username: "owner", Active: true, IsAdmin: true, PrivilegeRevision: 4}
	if err := users.Create(ctx, owner); err != nil {
		t.Fatal(err)
	}
	creds := newInMemWebAuthnRepo()
	if err := creds.Create(ctx, &domain.WebAuthnCredential{UserID: owner.ID, CredentialID: []byte("cred-1"), FlagsKnown: true}); err != nil {
		t.Fatal(err)
	}
	f := enrollmentFixture{
		approver: &fakeApprover{challenge: "challenge-1", answered: "challenge-1", credential: []byte("cred-1")},
		keys:     &fakeKeyEnroller{},
		rights:   &fakeRights{groups: []int64{3, 9}},
		users:    users,
		creds:    creds,
		owner:    owner,
		now:      time.Unix(1_800_000_000, 0).UTC(),
	}
	f.svc = NewAutomationEnrollments(users, creds, f.approver, f.keys, &fakeEnrollmentStore{},
		&fakeGroups{ids: []int64{3, 9, 11}}, f.rights, &fakeClock{now: f.now})
	return f
}

func TestAutomationEnrollmentMakesEnrolledKey(t *testing.T) {
	ctx := context.Background()
	f := newEnrollmentFixture(t)
	choice := AutomationEnrollmentRequest{Name: "  deploy bot ", GroupIDs: []int64{9, 3}, Days: 30}
	opts, expires, err := f.svc.BeginEnrollment(ctx, f.owner.ID, "session-token", choice)
	if err != nil {
		t.Fatal(err)
	}
	bound := enrollmentBinding("session-token", AutomationEnrollmentRequest{Name: "deploy bot", GroupIDs: []int64{3, 9}, Days: 30})
	want := domain.AutomationEnrollmentChallenge{OwnerID: f.owner.ID, SessionDigest: bound, ChallengeDigest: sha256Hex("challenge-1")}
	if len(opts) == 0 || expires.IsZero() || len(f.keys.issued) != 1 {
		t.Fatal("begin did not issue one stored challenge")
	}
	if got := f.keys.issued[0]; got.OwnerID != want.OwnerID || got.SessionDigest != want.SessionDigest || got.ChallengeDigest != want.ChallengeDigest {
		t.Fatalf("issued %+v, want %+v", got, want)
	}
	plaintext, summary, err := f.svc.FinishEnrollment(ctx, f.owner.ID, "session-token", choice, []byte(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	e := summary.Enrollment
	if summary.KeyName != "deploy bot" || !summary.CreatedAt.Equal(f.now) {
		t.Fatalf("unexpected summary %+v", summary)
	}
	if len(f.keys.keys) != 1 || len(f.keys.spent) != 1 || f.keys.spent[0] != want {
		t.Fatal("the key was not stored with the verified challenge")
	}
	key := f.keys.keys[0]
	wantExpiry := f.now.Add(30*24*time.Hour - time.Minute)
	if !strings.HasPrefix(plaintext, "phx_") || key.KeyHash != FingerprintAPIKey(plaintext) || key.Name != "deploy bot" ||
		!slices.Equal(key.Scopes, []string{domain.MCPAutomationScope}) || key.ExpiresAt == nil || !key.ExpiresAt.Equal(wantExpiry) ||
		!key.Active || key.LastUsedAt != nil || key.UserID != f.owner.ID {
		t.Fatalf("unexpected key %+v", key)
	}
	if e.KeyID != key.ID || !slices.Equal(e.GroupIDs, []int64{3, 9}) || len(e.MonitorIDs) != 0 ||
		!slices.Equal(e.Actions, []domain.AutomationAction{domain.ActionMonitorCreate}) ||
		e.OwnerPrivilegeRevision != 4 || !e.ExpiresAt.Equal(wantExpiry) || e.EnrolledBy != f.owner.ID {
		t.Fatalf("unexpected enrollment %+v", e)
	}
	if len(f.approver.verified) != 1 || f.approver.verified[0] != "challenge-1" {
		t.Fatal("the passkey answer was not verified against its own challenge")
	}
}

func TestAutomationEnrollmentRefusals(t *testing.T) {
	ctx := context.Background()
	request := AutomationEnrollmentRequest{Name: "bot", GroupIDs: []int64{3}, Days: 7}
	finish := func(f enrollmentFixture, req AutomationEnrollmentRequest) error {
		_, _, err := f.svc.FinishEnrollment(ctx, f.owner.ID, "session-token", req, []byte(`{}`))
		return err
	}
	cases := map[string]struct {
		setup func(t *testing.T, f *enrollmentFixture)
		req   AutomationEnrollmentRequest
		want  error
	}{
		"non-admin under the pilot": {setup: func(t *testing.T, f *enrollmentFixture) {
			f.owner.IsAdmin = false
			if err := f.users.Update(ctx, f.owner); err != nil {
				t.Fatal(err)
			}
		}, req: request, want: domain.ErrUnauthorized},
		"no passkey": {setup: func(t *testing.T, f *enrollmentFixture) {
			creds, err := f.creds.ListByUser(ctx, f.owner.ID)
			if err != nil {
				t.Fatal(err)
			}
			for _, c := range creds {
				if err := f.creds.Delete(ctx, c.ID, f.owner.ID); err != nil {
					t.Fatal(err)
				}
			}
		}, req: request, want: ErrWebAuthnNoCredentials},
		"folder outside the owner's rights": {req: AutomationEnrollmentRequest{Name: "bot", GroupIDs: []int64{11}, Days: 7}, want: domain.ErrUnauthorized},
		"missing folder":                    {req: AutomationEnrollmentRequest{Name: "bot", GroupIDs: []int64{404}, Days: 7}, want: domain.ErrUnauthorized},
		"no folder":                         {req: AutomationEnrollmentRequest{Name: "bot", Days: 7}, want: domain.ErrValidation},
		"repeated folder":                   {req: AutomationEnrollmentRequest{Name: "bot", GroupIDs: []int64{3, 3}, Days: 7}, want: domain.ErrValidation},
		"too long":                          {req: AutomationEnrollmentRequest{Name: "bot", GroupIDs: []int64{3}, Days: 31}, want: domain.ErrValidation},
		"no days":                           {req: AutomationEnrollmentRequest{Name: "bot", GroupIDs: []int64{3}}, want: domain.ErrValidation},
		"long name":                         {req: AutomationEnrollmentRequest{Name: strings.Repeat("x", 101), GroupIDs: []int64{3}, Days: 7}, want: domain.ErrValidation},
		"passkey refused": {setup: func(_ *testing.T, f *enrollmentFixture) {
			f.approver.finishErr = errors.New("user not verified")
		}, req: request, want: ErrWebAuthnChallenge},
		"another user's passkey": {setup: func(t *testing.T, f *enrollmentFixture) {
			other := &domain.User{Username: "other", Active: true}
			if err := f.users.Create(ctx, other); err != nil {
				t.Fatal(err)
			}
			if err := f.creds.Create(ctx, &domain.WebAuthnCredential{UserID: other.ID, CredentialID: []byte("cred-2"), FlagsKnown: true}); err != nil {
				t.Fatal(err)
			}
			f.approver.credential = []byte("cred-2")
		}, req: request, want: ErrWebAuthnChallenge},
		"challenge already spent": {setup: func(_ *testing.T, f *enrollmentFixture) {
			f.keys.createErr = ports.ErrNotFound
		}, req: request, want: ErrWebAuthnChallenge},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := newEnrollmentFixture(t)
			if tc.setup != nil {
				tc.setup(t, &f)
			}
			if err := finish(f, tc.req); !errors.Is(err, tc.want) {
				t.Fatalf("expected %v, got %v", tc.want, err)
			}
			if len(f.keys.keys) != 0 {
				t.Fatal("a refused enrollment stored a key")
			}
		})
	}
	t.Run("begin refuses non-admins before any challenge", func(t *testing.T) {
		f := newEnrollmentFixture(t)
		f.owner.IsAdmin = false
		if err := f.users.Update(ctx, f.owner); err != nil {
			t.Fatal(err)
		}
		if _, _, err := f.svc.BeginEnrollment(ctx, f.owner.ID, "session-token", request); !errors.Is(err, domain.ErrUnauthorized) {
			t.Fatalf("expected a pilot refusal, got %v", err)
		}
		if len(f.keys.issued) != 0 {
			t.Fatal("a refused owner got a challenge")
		}
	})
	t.Run("passkeys not configured", func(t *testing.T) {
		f := newEnrollmentFixture(t)
		svc := NewAutomationEnrollments(f.users, f.creds, nil, f.keys, &fakeEnrollmentStore{}, &fakeGroups{}, f.rights, nil)
		if _, _, err := svc.BeginEnrollment(ctx, f.owner.ID, "session-token", request); !errors.Is(err, ErrWebAuthnNotConfigured) {
			t.Fatalf("expected passkeys not configured, got %v", err)
		}
	})
}

func TestAutomationProposalsPrepareCreate(t *testing.T) {
	ctx := context.Background()
	users := newInMemUserRepo()
	owner := &domain.User{Username: "owner", Active: true, IsAdmin: true, PrivilegeRevision: 2}
	if err := users.Create(ctx, owner); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1_800_000_000, 0).UTC()
	enrolledKey := domain.APIKeyPrincipal{ID: 50, Scopes: []string{domain.MCPAutomationScope}}
	store := &fakeEnrollmentStore{byKey: map[int64]domain.AutomationEnrollment{50: {
		ID: 8, Revision: 3, KeyID: 50, OwnerID: owner.ID, EnrolledBy: owner.ID, OwnerPrivilegeRevision: 2,
		Actions: []domain.AutomationAction{domain.ActionMonitorCreate}, GroupIDs: []int64{3}, ExpiresAt: now.Add(time.Hour),
	}}}
	journal := &fakePrepareJournal{}
	p := NewAutomationProposals(users, store, journal, &fakeGroups{ids: []int64{3, 9}}, &fakeRights{groups: []int64{3, 9}}, &fakeClock{now: now})
	fields := map[string]any{"name": "Checkout", "url": "https://shop.example.com/health"}

	op, replay, err := p.PrepareCreate(ctx, owner.ID, enrolledKey, domain.TransportMCP, "req-1", 3, fields)
	if err != nil || replay {
		t.Fatalf("prepare: %v (replay %v)", err, replay)
	}
	if len(journal.prepared) != 1 {
		t.Fatal("prepare did not reach the journal")
	}
	got := journal.prepared[0]
	if got.OwnerID != owner.ID || got.KeyID != 50 || got.EnrollmentID != 8 || got.EnrollmentRevision != 3 ||
		got.OwnerPrivilegeRevision != 2 || got.Origin != domain.TransportMCP || got.Action != domain.ActionMonitorCreate ||
		got.Target.GroupID == nil || *got.Target.GroupID != 3 || got.RequestID != "req-1" || op.OperationID == "" {
		t.Fatalf("unexpected plan %+v", got)
	}
	if _, err := domain.DecodeAutomationHTTPCreate(got.Command); err != nil {
		t.Fatalf("plan command is not canonical: %v", err)
	}

	for name, tc := range map[string]struct {
		key    domain.APIKeyPrincipal
		group  int64
		fields map[string]any
		want   error
	}{
		"key never enrolled":          {key: domain.APIKeyPrincipal{ID: 51, Scopes: []string{domain.MCPAutomationScope}}, group: 3, fields: fields, want: domain.ErrUnauthorized},
		"full mcp scope instead":      {key: domain.APIKeyPrincipal{ID: 50, Scopes: []string{"mcp"}}, group: 3, fields: fields, want: domain.ErrUnauthorized},
		"read-only scope":             {key: domain.APIKeyPrincipal{ID: 50, Scopes: []string{"mcp:read"}}, group: 3, fields: fields, want: domain.ErrUnauthorized},
		"folder outside enrollment":   {key: enrolledKey, group: 9, fields: fields, want: domain.ErrUnauthorized},
		"missing folder":              {key: enrolledKey, group: 404, fields: fields, want: domain.ErrUnauthorized},
		"query string in URL":         {key: enrolledKey, group: 3, fields: map[string]any{"name": "x", "url": "https://a.example.com/?key=abc"}, want: domain.ErrValidation},
		"field outside the allowlist": {key: enrolledKey, group: 3, fields: map[string]any{"name": "x", "url": "https://a.example.com/", "headers": "x"}, want: domain.ErrValidation},
	} {
		t.Run(name, func(t *testing.T) {
			before := len(journal.prepared)
			if _, _, err := p.PrepareCreate(ctx, owner.ID, tc.key, domain.TransportMCP, "req-2", tc.group, tc.fields); !errors.Is(err, tc.want) {
				t.Fatalf("expected %v, got %v", tc.want, err)
			}
			if len(journal.prepared) != before {
				t.Fatal("a refused proposal reached the journal")
			}
		})
	}

	// The same enrolled key may prepare over REST; the plan records it.
	if _, _, err := p.PrepareCreate(ctx, owner.ID, enrolledKey, domain.TransportREST, "req-rest", 3, fields); err != nil {
		t.Fatalf("REST prepare: %v", err)
	}
	if last := journal.prepared[len(journal.prepared)-1]; last.Origin != domain.TransportREST || last.RequestID != "req-rest" {
		t.Fatalf("REST plan recorded as %+v", last)
	}
	if _, _, err := p.PrepareCreate(ctx, owner.ID, domain.APIKeyPrincipal{ID: 50, Scopes: []string{"read", "write"}},
		domain.TransportREST, "req-write", 3, fields); !errors.Is(err, domain.ErrUnauthorized) {
		t.Fatalf("a REST write key must not propose, got %v", err)
	}
	if ok, err := p.Enrolled(ctx, 50); err != nil || !ok {
		t.Fatalf("enrolled key not recognized: %v", err)
	}
	if ok, err := p.Enrolled(ctx, 51); err != nil || ok {
		t.Fatalf("plain key reported enrolled: %v", err)
	}
	journal.stored = domain.AutomationOperation{OwnerID: owner.ID, KeyID: 50, OperationID: "op_ABCDEFGHIJKLMNOPQRSTUVWXYZ"}
	if _, err := p.PlanForKey(ctx, owner.ID, 50, journal.stored.OperationID); err != nil {
		t.Fatal(err)
	}
	if _, err := p.PlanForKey(ctx, owner.ID, 51, journal.stored.OperationID); !errors.Is(err, ports.ErrNotFound) {
		t.Fatalf("another key read the plan: %v", err)
	}
}

func TestEnrollmentBindingCoversEveryChoice(t *testing.T) {
	base := AutomationEnrollmentRequest{Name: "bot", GroupIDs: []int64{3, 9}, Days: 7}
	want := enrollmentBinding("session", base)
	for name, other := range map[string]AutomationEnrollmentRequest{
		"name":    {Name: "bot2", GroupIDs: []int64{3, 9}, Days: 7},
		"folders": {Name: "bot", GroupIDs: []int64{3, 9, 11}, Days: 7},
		"days":    {Name: "bot", GroupIDs: []int64{3, 9}, Days: 30},
	} {
		if enrollmentBinding("session", other) == want {
			t.Errorf("changing the %s did not change the binding", name)
		}
	}
	if enrollmentBinding("other session", base) == want {
		t.Error("another session produced the same binding")
	}
}
