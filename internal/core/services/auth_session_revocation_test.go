package services

import (
	"context"
	"errors"
	"testing"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

type sessionUserRepo struct {
	ports.UserRepository
	user  *domain.User
	err   error
	calls int
}

func (r *sessionUserRepo) GetByID(context.Context, int64) (*domain.User, error) {
	r.calls++
	return r.user, r.err
}

func TestAuthSessionRevocation(t *testing.T) {
	ctx := context.Background()
	svc, auth, _ := newTestService(t)
	auth.sessions["existing-session"] = 42
	repo := &sessionUserRepo{user: &domain.User{ID: 42, Active: true}}
	svc.users = repo
	if id, err := svc.VerifyToken(ctx, "existing-session"); err != nil || id != 42 {
		t.Fatalf("active session: id=%d err=%v", id, err)
	}
	repo.user.Active = false
	if id, err := svc.VerifyToken(ctx, "existing-session"); id != 0 || !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("deactivated session: id=%d err=%v", id, err)
	}
	repo.user, repo.err = nil, ports.ErrNotFound
	if id, err := svc.VerifyToken(ctx, "existing-session"); id != 0 || !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("deleted session: id=%d err=%v", id, err)
	}
	repo.err = errors.New("repository unavailable")
	if id, err := svc.VerifyToken(ctx, "existing-session"); id != 0 || !errors.Is(err, repo.err) {
		t.Fatalf("storage failure must fail closed: id=%d err=%v", id, err)
	}
	repo.user, repo.err = nil, nil
	if id, err := svc.VerifyToken(ctx, "existing-session"); id != 0 || !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("missing principal must fail closed: id=%d err=%v", id, err)
	}
	calls := repo.calls
	if id, err := svc.VerifyToken(ctx, "invalid-session"); id != 0 || err == nil || repo.calls != calls {
		t.Fatalf("invalid token must not query users: id=%d err=%v calls=%d", id, err, repo.calls)
	}
	svc.users = nil
	if id, err := svc.VerifyToken(ctx, "existing-session"); id != 0 || !errors.Is(err, domain.ErrInternal) {
		t.Fatalf("unconfigured principal lookup must fail closed: id=%d err=%v", id, err)
	}
}

// credentialAuthenticator ties every token to the password hash its user had
// when the token was issued.
type credentialAuthenticator struct {
	*fakeAuthenticator
	users  ports.UserRepository
	issued map[string]string
}

func (a *credentialAuthenticator) bind(ctx context.Context, token string, id int64) (string, error) {
	user, err := a.users.GetByID(ctx, id)
	if err != nil {
		return "", err
	}
	token += ":" + user.PasswordHash
	a.issued[token] = user.PasswordHash
	return token, nil
}

func (a *credentialAuthenticator) IssueSession(ctx context.Context, id int64) (string, error) {
	token, err := a.fakeAuthenticator.IssueSession(ctx, id)
	if err != nil {
		return "", err
	}
	if token, err = a.bind(ctx, token, id); err == nil {
		a.sessions[token] = id
	}
	return token, err
}

func (a *credentialAuthenticator) IssuePending2FATicket(ctx context.Context, id int64) (string, error) {
	token, err := a.fakeAuthenticator.IssuePending2FATicket(ctx, id)
	if err != nil {
		return "", err
	}
	if token, err = a.bind(ctx, token, id); err == nil {
		a.tickets[token] = id
	}
	return token, err
}

func (a *credentialAuthenticator) VerifyTokenCredential(token string, user *domain.User) error {
	if a.issued[token] != user.PasswordHash {
		return errors.New("credentials changed")
	}
	return nil
}

func TestPasswordChangeEndsSessionsAndPendingSignIns(t *testing.T) {
	ctx := context.Background()
	svc, fake, totp := newTestService(t)
	svc.auth = &credentialAuthenticator{fakeAuthenticator: fake, users: svc.users, issued: map[string]string{}}
	first, second := "supersecret", "second password"
	user, err := svc.Register(ctx, "alice", first)
	if err != nil {
		t.Fatal(err)
	}
	session, err := svc.auth.IssueSession(ctx, user.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := svc.SetupTOTP(ctx, user.ID, authorizeFactorManagementForTest(t, svc, "")); err != nil {
		t.Fatal(err)
	}
	totp.SetValidCode("123456")
	if err := svc.EnableTOTP(ctx, user.ID, "123456"); err != nil {
		t.Fatal(err)
	}
	ticket, _, err := svc.Begin2FALogin(ctx, "alice", first)
	if err != nil || ticket == "" {
		t.Fatalf("ticket = %q, error = %v", ticket, err)
	}
	if _, err := svc.VerifyToken(ctx, session); err != nil {
		t.Fatalf("session before the change: %v", err)
	}

	if _, err := svc.UpdateUser(ctx, user.ID, nil, nil, nil, nil, &second, CapabilityUpdate{}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.VerifyToken(ctx, session); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("session after the change: %v, want ErrInvalidCredentials", err)
	}
	totp.SetValidCode("654321")
	if token, _, err := svc.Complete2FALogin(ctx, ticket, "654321"); token != "" || !errors.Is(err, ErrTicketInvalid) {
		t.Fatalf("ticket after the change: token %q, error %v, want ErrTicketInvalid", token, err)
	}
}
