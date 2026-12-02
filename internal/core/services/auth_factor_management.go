package services

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

const (
	factorManagementTicketTTL    = 5 * time.Minute
	factorManagementTicketPrefix = "phx_fm_"
)

// AuthorizeFactorManagementWithPassword verifies the current password and,
// when TOTP is enabled, consumes a current TOTP code before issuing a
// short-lived ticket that can authorize exactly one factor mutation.
func (s *AuthService) AuthorizeFactorManagementWithPassword(ctx context.Context, userID int64, password, totpToken string) (string, error) {
	user, err := s.users.GetByID(ctx, userID)
	if err != nil {
		return "", fmt.Errorf("auth service: authorize factor management: %w", err)
	}
	att, err := s.reserveLoginAttempt(ctx, userAccountKey(user.ID), user.Username)
	if err != nil {
		return "", err
	}
	defer s.throttle.release(att)
	if !user.Active {
		return "", fmt.Errorf("%w", ErrUserInactive)
	}
	if password == "" || s.auth.VerifyPassword(user.PasswordHash, password) != nil {
		s.recordLoginFailure(ctx, att, user.Username, "bad factor-management password")
		return "", fmt.Errorf("%w", ErrFactorManagementProofInvalid)
	}
	if user.TOTPEnabled {
		if totpToken == "" {
			s.recordLoginFailure(ctx, att, user.Username, "missing factor-management totp")
			return "", fmt.Errorf("%w", ErrFactorManagementProofInvalid)
		}
		if err := s.consumeTOTP(ctx, user, totpToken, false); err != nil {
			if errors.Is(err, ErrTOTPInvalid) {
				s.recordLoginFailure(ctx, att, user.Username, "bad factor-management totp")
				return "", fmt.Errorf("%w", ErrFactorManagementProofInvalid)
			}
			return "", err
		}
	}
	ticket, err := s.issueFactorManagementTicket(ctx, user.ID)
	if err != nil {
		return "", err
	}
	s.throttle.succeed(att)
	return ticket, nil
}

func (s *AuthService) issueFactorManagementTicket(ctx context.Context, userID int64) (string, error) {
	random, err := randomToken(32)
	if err != nil {
		return "", fmt.Errorf("auth service: issue factor-management ticket: %w", err)
	}
	ticket := factorManagementTicketPrefix + random
	hash := sha256.Sum256([]byte(ticket))
	now := s.clock.Now().UTC()
	if err := s.factorManagementTickets.Issue(ctx, userID, hash, now, now.Add(factorManagementTicketTTL)); err != nil {
		return "", fmt.Errorf("%w: %v", ErrFactorManagementUnavailable, err)
	}
	return ticket, nil
}

func (s *AuthService) consumeFactorManagementTicket(ctx context.Context, userID int64, ticket string) error {
	if !strings.HasPrefix(ticket, factorManagementTicketPrefix) {
		return fmt.Errorf("%w", ErrFactorManagementAuthorization)
	}
	hash := sha256.Sum256([]byte(ticket))
	ok, err := s.factorManagementTickets.Consume(ctx, userID, hash, s.clock.Now().UTC())
	if err != nil {
		return fmt.Errorf("%w: %v", ErrFactorManagementUnavailable, err)
	}
	if !ok {
		return fmt.Errorf("%w", ErrFactorManagementAuthorization)
	}
	return nil
}

type memoryFactorManagementTicket struct {
	userID    int64
	expiresAt time.Time
}

type memoryFactorManagementTicketStore struct {
	mu      sync.Mutex
	tickets map[[32]byte]memoryFactorManagementTicket
}

func newMemoryFactorManagementTicketStore() *memoryFactorManagementTicketStore {
	return &memoryFactorManagementTicketStore{tickets: make(map[[32]byte]memoryFactorManagementTicket)}
}

func (s *memoryFactorManagementTicketStore) Issue(_ context.Context, userID int64, tokenHash [32]byte, issuedAt, expiresAt time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for hash, ticket := range s.tickets {
		if !issuedAt.Before(ticket.expiresAt) {
			delete(s.tickets, hash)
		}
	}
	s.tickets[tokenHash] = memoryFactorManagementTicket{userID: userID, expiresAt: expiresAt.UTC()}
	return nil
}

func (s *memoryFactorManagementTicketStore) Consume(_ context.Context, userID int64, tokenHash [32]byte, at time.Time) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ticket, ok := s.tickets[tokenHash]
	if !ok || ticket.userID != userID {
		return false, nil
	}
	delete(s.tickets, tokenHash)
	return at.UTC().Before(ticket.expiresAt), nil
}

var _ ports.FactorManagementTicketRepository = (*memoryFactorManagementTicketStore)(nil)
