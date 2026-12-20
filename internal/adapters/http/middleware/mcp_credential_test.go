package middleware_test

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/labstack/echo/v4"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/auth"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/http/handlers"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/http/middleware"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository/memory"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

// accessStore answers every digest with one configurable grant.
type accessStore struct {
	grant         domain.MCPOAuthGrant
	err           error
	lookups, uses int
}

func (s *accessStore) ActiveGrant(context.Context, string) (domain.MCPOAuthGrant, error) {
	s.lookups++
	return s.grant, s.err
}

func (s *accessStore) RecordUse(context.Context, string) error { s.uses++; return nil }

func (s *accessStore) ListOwned(context.Context, int64, int64, int) ([]domain.MCPOAuthIssuedGrant, error) {
	return nil, nil
}

func (s *accessStore) RevokeOwned(context.Context, int64, int64) error { return nil }

func TestMCPCredential(t *testing.T) {
	const origin = "https://phoenix.example"
	client := services.MCPOAuthClient{ID: "desktop", Name: "Desktop", RedirectURI: "http://127.0.0.1:8001/callback"}
	policy, err := services.NewMCPOAuthPolicy(origin, []services.MCPOAuthClient{client})
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(strings.Repeat("v", 43)))
	binding := domain.MCPOAuthBinding{ClientID: client.ID, RedirectURI: client.RedirectURI, Resource: origin + "/api/mcp",
		Scope: services.MCPOAuthScope, CodeChallenge: base64.RawURLEncoding.EncodeToString(sum[:])}
	users := memory.NewUserRepo()
	owner := &domain.User{Username: "owner", Active: true, IsAdmin: true}
	if err := users.Create(t.Context(), owner); err != nil {
		t.Fatal(err)
	}
	jwt := auth.NewJWTAuthenticator(strings.Repeat("fixture", 8), 1, users)
	authSvc := services.NewAuthService(users, nil, jwt, nil)
	session, err := jwt.IssueSession(t.Context(), owner.ID)
	if err != nil {
		t.Fatal(err)
	}
	raw := make([]byte, 32)
	_, _ = rand.Read(raw)
	token := "mcpa_" + base64.RawURLEncoding.EncodeToString(raw)
	challenge := `Bearer resource_metadata="https://phoenix.example/.well-known/oauth-protected-resource/api/mcp", scope="mcp:read"`

	type seen struct {
		called           bool
		caller           any
		userID, keyPrinc any
	}
	serve := func(oauth *services.MCPOAuthAccess, prepare func(*http.Request)) (*httptest.ResponseRecorder, seen) {
		t.Helper()
		var got seen
		e := echo.New()
		e.POST("/api/mcp", func(c echo.Context) error {
			got = seen{called: true, caller: c.Get(handlers.ContextMCPOAuthKey), userID: c.Get(handlers.ContextUserIDKey), keyPrinc: c.Get(handlers.ContextAPIKeyKey)}
			return c.NoContent(http.StatusOK)
		}, middleware.MCPCredential(authSvc, nil, oauth))
		r := httptest.NewRequest(http.MethodPost, origin+"/api/mcp", strings.NewReader("{}"))
		prepare(r)
		w := httptest.NewRecorder()
		e.ServeHTTP(w, r)
		return w, got
	}
	bearer := func(value string) func(*http.Request) {
		return func(r *http.Request) { r.Header.Set("Authorization", value) }
	}

	t.Run("WithoutOAuthNothingChanges", func(t *testing.T) {
		w, got := serve(nil, bearer("Bearer "+token))
		if w.Code != http.StatusUnauthorized || got.called || w.Header().Get("WWW-Authenticate") != "" {
			t.Fatalf("status %d, called %v, challenge %q", w.Code, got.called, w.Header().Get("WWW-Authenticate"))
		}
		if w, got := serve(nil, bearer("Bearer "+session)); w.Code != http.StatusOK || got.userID != owner.ID {
			t.Fatalf("session: status %d, user %v", w.Code, got.userID)
		}
	})

	store := &accessStore{grant: domain.MCPOAuthGrant{ID: 9, UserID: owner.ID, Binding: binding}}
	oauth := services.NewMCPOAuthAccess(policy, store)

	t.Run("ChallengeOnEvery401", func(t *testing.T) {
		for name, prepare := range map[string]func(*http.Request){
			"none":        func(*http.Request) {},
			"bad session": bearer("Bearer not-a-session"),
			"bad key":     bearer("ApiKey phx_unknown"),
		} {
			w, got := serve(oauth, prepare)
			if w.Code != http.StatusUnauthorized || got.called || w.Header().Get("WWW-Authenticate") != challenge {
				t.Fatalf("%s: status %d, challenge %q", name, w.Code, w.Header().Get("WWW-Authenticate"))
			}
		}
	})

	t.Run("SessionStillWorks", func(t *testing.T) {
		w, got := serve(oauth, bearer("Bearer "+session))
		if w.Code != http.StatusOK || got.userID != owner.ID || got.caller != nil || w.Header().Get("WWW-Authenticate") != "" {
			t.Fatalf("status %d, user %v, caller %v", w.Code, got.userID, got.caller)
		}
	})

	t.Run("DistinctPrincipal", func(t *testing.T) {
		*store = accessStore{grant: store.grant}
		w, got := serve(oauth, bearer("bearer "+token))
		caller, ok := got.caller.(handlers.MCPOAuthCaller)
		if w.Code != http.StatusOK || !ok || got.userID != nil || got.keyPrinc != nil {
			t.Fatalf("status %d, caller %v, user %v, key %v", w.Code, got.caller, got.userID, got.keyPrinc)
		}
		if caller.UserID != owner.ID || caller.GrantID != 9 || caller.ClientID != client.ID || caller.Scope != "mcp:read" ||
			caller.Recheck == nil || w.Header().Get("Cache-Control") != "no-store" || store.uses != 1 {
			t.Fatalf("caller %+v, uses %d", caller.MCPOAuthPrincipal, store.uses)
		}
		if err := caller.Recheck(t.Context()); err != nil || store.uses != 1 {
			t.Fatalf("recheck: %v, uses %d", err, store.uses)
		}
	})

	t.Run("RefusedToken", func(t *testing.T) {
		*store = accessStore{err: ports.ErrNotFound}
		w, got := serve(oauth, bearer("Bearer "+token))
		if w.Code != http.StatusUnauthorized || got.called || store.uses != 0 ||
			w.Header().Get("WWW-Authenticate") != challenge+`, error="invalid_token"` {
			t.Fatalf("status %d, challenge %q, uses %d", w.Code, w.Header().Get("WWW-Authenticate"), store.uses)
		}
	})

	t.Run("StorageUnavailable", func(t *testing.T) {
		*store = accessStore{err: errors.New("database down")}
		if w, got := serve(oauth, bearer("Bearer "+token)); w.Code != http.StatusServiceUnavailable || got.called {
			t.Fatalf("status %d", w.Code)
		}
	})

	t.Run("OneCredentialOnly", func(t *testing.T) {
		*store = accessStore{grant: domain.MCPOAuthGrant{ID: 9, UserID: owner.ID, Binding: binding}}
		for name, prepare := range map[string]func(*http.Request){
			"api key header too": func(r *http.Request) {
				r.Header.Set("Authorization", "Bearer "+token)
				r.Header.Set("X-API-Key", "phx_other")
			},
			"session header too": func(r *http.Request) {
				r.Header.Add("Authorization", "Bearer "+session)
				r.Header.Add("Authorization", "Bearer "+token)
			},
		} {
			w, got := serve(oauth, prepare)
			if w.Code != http.StatusBadRequest || got.called || store.lookups != 0 ||
				w.Header().Get("WWW-Authenticate") != challenge+`, error="invalid_request"` {
				t.Fatalf("%s: status %d, lookups %d", name, w.Code, store.lookups)
			}
		}
	})

	t.Run("CrossOriginRefusedBeforeUse", func(t *testing.T) {
		*store = accessStore{grant: domain.MCPOAuthGrant{ID: 9, UserID: owner.ID, Binding: binding}}
		w, got := serve(oauth, func(r *http.Request) {
			r.Header.Set("Authorization", "Bearer "+token)
			r.Header.Set("Sec-Fetch-Site", "cross-site")
			r.Header.Set("Origin", "https://attacker.example")
		})
		if w.Code != http.StatusForbidden || got.called || store.lookups != 0 || store.uses != 0 {
			t.Fatalf("status %d, lookups %d, uses %d", w.Code, store.lookups, store.uses)
		}
	})
}
