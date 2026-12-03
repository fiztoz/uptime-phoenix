package services

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestFactorManagementPasswordProofProtectsTOTPRotation(t *testing.T) {
	svc, _, totp := newTestService(t)
	ctx := context.Background()
	alice, err := svc.Register(ctx, "alice", "supersecret")
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	bob, err := svc.CreateUser(ctx, "bob", "another-secret", true, false, "UTC", UserCapabilities{})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	if _, _, err := svc.SetupTOTP(ctx, alice.ID, ""); !errors.Is(err, ErrFactorManagementAuthorization) {
		t.Fatalf("session-only SetupTOTP = %v; want ErrFactorManagementAuthorization", err)
	}
	if user, _ := svc.GetUser(ctx, alice.ID); user.TOTPSecret != "" || user.TOTPGeneration != 0 {
		t.Fatalf("unauthorized setup changed TOTP state: %+v", user)
	}
	if _, err := svc.AuthorizeFactorManagementWithPassword(ctx, alice.ID, "wrong-password", ""); !errors.Is(err, ErrFactorManagementProofInvalid) {
		t.Fatalf("wrong-password authorization = %v; want ErrFactorManagementProofInvalid", err)
	}

	ticket, err := svc.AuthorizeFactorManagementWithPassword(ctx, alice.ID, "supersecret", "")
	if err != nil {
		t.Fatalf("authorize Alice: %v", err)
	}
	if _, _, err := svc.SetupTOTP(ctx, bob.ID, ticket); !errors.Is(err, ErrFactorManagementAuthorization) {
		t.Fatalf("cross-user ticket = %v; want ErrFactorManagementAuthorization", err)
	}
	secret, _, err := svc.SetupTOTP(ctx, alice.ID, ticket)
	if err != nil || secret == "" {
		t.Fatalf("authorized SetupTOTP = %q, %v", secret, err)
	}
	if _, _, err := svc.SetupTOTP(ctx, alice.ID, ticket); !errors.Is(err, ErrFactorManagementAuthorization) {
		t.Fatalf("replayed ticket = %v; want ErrFactorManagementAuthorization", err)
	}

	totp.SetValidCode("111111")
	if err := svc.EnableTOTP(ctx, alice.ID, "111111"); err != nil {
		t.Fatalf("EnableTOTP: %v", err)
	}
	if _, err := svc.AuthorizeFactorManagementWithPassword(ctx, alice.ID, "supersecret", ""); !errors.Is(err, ErrFactorManagementProofInvalid) {
		t.Fatalf("missing current TOTP = %v; want ErrFactorManagementProofInvalid", err)
	}
	totp.SetValidCode("222222")
	rotationTicket, err := svc.AuthorizeFactorManagementWithPassword(ctx, alice.ID, "supersecret", "222222")
	if err != nil {
		t.Fatalf("authorize TOTP rotation: %v", err)
	}
	before, _ := svc.GetUser(ctx, alice.ID)
	if _, _, err := svc.SetupTOTP(ctx, alice.ID, rotationTicket); err != nil {
		t.Fatalf("authorized TOTP rotation: %v", err)
	}
	after, _ := svc.GetUser(ctx, alice.ID)
	if after.TOTPGeneration != before.TOTPGeneration+1 || after.TOTPEnabled {
		t.Fatalf("rotation state = %+v; want next pending generation", after)
	}
}

func TestFactorManagementTicketExpiresBeforeMutation(t *testing.T) {
	svc, _, _ := newTestService(t)
	ctx := context.Background()
	user, err := svc.Register(ctx, "alice", "supersecret")
	if err != nil {
		t.Fatal(err)
	}
	ticket, err := svc.AuthorizeFactorManagementWithPassword(ctx, user.ID, "supersecret", "")
	if err != nil {
		t.Fatal(err)
	}
	clock := svc.clock.(*fakeClock)
	clock.now = clock.now.Add(factorManagementTicketTTL + time.Second)
	if _, _, err := svc.SetupTOTP(ctx, user.ID, ticket); !errors.Is(err, ErrFactorManagementAuthorization) {
		t.Fatalf("expired ticket = %v; want ErrFactorManagementAuthorization", err)
	}
	if user, _ := svc.GetUser(ctx, user.ID); user.TOTPSecret != "" {
		t.Fatal("expired ticket changed TOTP state")
	}
}
