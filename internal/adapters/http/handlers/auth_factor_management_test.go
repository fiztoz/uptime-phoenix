package handlers_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/http/handlers"
)

func TestAuthHandlers_FactorMutationsRequireRecentProof(t *testing.T) {
	h := newHarness(t)
	register := h.do(t, http.MethodPost, "/api/auth/register", map[string]string{
		"setup_token": testSetupToken,
		"username":    "alice",
		"password":    "supersecret",
	}, "")
	if register.Code != http.StatusCreated {
		t.Fatalf("register status = %d; body=%s", register.Code, register.Body.String())
	}
	var session handlers.LoginResponse
	if err := json.Unmarshal(register.Body.Bytes(), &session); err != nil {
		t.Fatalf("decode register response: %v", err)
	}

	if rec := h.do(t, http.MethodPost, "/api/auth/setup-2fa", nil, session.Token); rec.Code != http.StatusForbidden {
		t.Fatalf("session-only TOTP setup status = %d; want 403", rec.Code)
	}
	if rec := h.do(t, http.MethodPost, "/api/auth/webauthn/register/begin", nil, session.Token); rec.Code != http.StatusForbidden {
		t.Fatalf("session-only passkey registration status = %d; want 403", rec.Code)
	}
	wrong := h.do(t, http.MethodPost, "/api/auth/factor-management/authorize", map[string]string{
		"password": "wrong-password",
	}, session.Token)
	if wrong.Code != http.StatusForbidden {
		t.Fatalf("wrong password authorization status = %d; want 403", wrong.Code)
	}

	ticket := h.authorizeFactorManagementWithPassword(t, session.Token, "supersecret")
	setup := h.doWithFactorTicket(t, http.MethodPost, "/api/auth/setup-2fa", nil, session.Token, ticket)
	if setup.Code != http.StatusOK {
		t.Fatalf("authorized TOTP setup status = %d; body=%s", setup.Code, setup.Body.String())
	}
	user, err := h.users.GetByID(t.Context(), 1)
	if err != nil {
		t.Fatal(err)
	}
	generation := user.TOTPGeneration
	replay := h.doWithFactorTicket(t, http.MethodPost, "/api/auth/setup-2fa", nil, session.Token, ticket)
	if replay.Code != http.StatusForbidden {
		t.Fatalf("replayed factor ticket status = %d; want 403", replay.Code)
	}
	user, err = h.users.GetByID(t.Context(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if user.TOTPGeneration != generation {
		t.Fatalf("replayed ticket rotated TOTP generation from %d to %d", generation, user.TOTPGeneration)
	}

	registrationTicket := h.authorizeFactorManagementWithPassword(t, session.Token, "supersecret")
	begin := h.doWithFactorTicket(t, http.MethodPost, "/api/auth/webauthn/register/begin", nil, session.Token, registrationTicket)
	if begin.Code != http.StatusOK {
		t.Fatalf("authorized passkey registration status = %d; body=%s", begin.Code, begin.Body.String())
	}
}
