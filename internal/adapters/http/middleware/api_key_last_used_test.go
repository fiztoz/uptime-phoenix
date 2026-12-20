package middleware_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/auth"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/http/middleware"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository/memory"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

// countingUse counts the writes the middleware asks for.
type countingUse struct {
	*memory.APIKeyRepo
	calls int
}

func (c *countingUse) RecordUse(ctx context.Context, id int64, at time.Time) error {
	c.calls++
	return c.APIKeyRepo.RecordUse(ctx, id, at)
}

// failingUse is a key store whose use recording always fails.
type failingUse struct {
	*memory.APIKeyRepo
	calls int
}

func (f *failingUse) RecordUse(context.Context, int64, time.Time) error {
	f.calls++
	return errors.New("database down")
}

// TestAPIKeyLastUsed checks that only an accepted request records use, that
// a busy key skips the write until one is due, and that a failed write does
// not turn an authorized request away.
func TestAPIKeyLastUsed(t *testing.T) {
	ctx := t.Context()
	users := memory.NewUserRepo()
	owner := &domain.User{Username: "owner", Active: true, IsAdmin: true}
	if err := users.Create(ctx, owner); err != nil {
		t.Fatal(err)
	}
	jwt := auth.NewJWTAuthenticator(strings.Repeat("fixture", 8), 1, users)
	serve := func(svc *services.AuthService, repo ports.APIKeyRepository, scope, key string) int {
		t.Helper()
		e := echo.New()
		e.GET("/x", func(c echo.Context) error { return c.NoContent(http.StatusOK) }, middleware.SessionOrAPIKey(svc, repo, scope))
		r := httptest.NewRequest(http.MethodGet, "/x", nil)
		r.Header.Set("Authorization", "ApiKey "+key)
		w := httptest.NewRecorder()
		e.ServeHTTP(w, r)
		return w.Code
	}
	lastUsed := func(keys *memory.APIKeyRepo, id int64) *time.Time {
		t.Helper()
		list, err := keys.List(ctx, owner.ID)
		if err != nil {
			t.Fatal(err)
		}
		for _, k := range list {
			if k.ID == id {
				return k.LastUsedAt
			}
		}
		t.Fatalf("key %d not found", id)
		return nil
	}

	counted := &countingUse{APIKeyRepo: memory.NewAPIKeyRepo()}
	keys := counted.APIKeyRepo
	svc := services.NewAuthService(users, counted, jwt, nil)
	plaintext, ak, err := svc.CreateAPIKey(ctx, owner.ID, "automation", []string{"read"}, nil)
	if err != nil {
		t.Fatal(err)
	}

	if code := serve(svc, counted, "write", plaintext); code != http.StatusUnauthorized || lastUsed(keys, ak.ID) != nil || counted.calls != 0 {
		t.Fatalf("refused for scope: status %d, last used %v, writes %d", code, lastUsed(keys, ak.ID), counted.calls)
	}
	if code := serve(svc, counted, "read", "phx_not-a-key"); code != http.StatusUnauthorized {
		t.Fatalf("unknown key: status %d", code)
	}
	before := time.Now().UTC().Truncate(time.Second)
	if code := serve(svc, counted, "read", plaintext); code != http.StatusOK || counted.calls != 1 {
		t.Fatalf("accepted key: status %d, writes %d", code, counted.calls)
	}
	first := lastUsed(keys, ak.ID)
	if first == nil || first.Before(before) || first.After(time.Now()) || first.Location() != time.UTC || first.Nanosecond() != 0 {
		t.Fatalf("first use recorded as %v", first)
	}
	// Within the interval nothing is rewritten, even though requests succeed.
	stale := first.Add(-30 * time.Second)
	if err := keys.Update(ctx, &domain.APIKey{ID: ak.ID, UserID: owner.ID, Name: "automation", KeyHash: ak.KeyHash, Active: true, Scopes: []string{"read"}, LastUsedAt: &stale, CreatedAt: ak.CreatedAt}); err != nil {
		t.Fatal(err)
	}
	// The value read with the key avoids even asking for a write.
	for range 3 {
		if code := serve(svc, counted, "read", plaintext); code != http.StatusOK {
			t.Fatalf("within the interval: status %d", code)
		}
	}
	if !lastUsed(keys, ak.ID).Equal(stale) || counted.calls != 1 {
		t.Fatalf("within the interval: last used %v, want %v; writes %d, want 1", lastUsed(keys, ak.ID), stale, counted.calls)
	}
	// Once due, the next accepted request records it again.
	old := first.Add(-2 * domain.APIKeyActivityInterval)
	if err := keys.Update(ctx, &domain.APIKey{ID: ak.ID, UserID: owner.ID, Name: "automation", KeyHash: ak.KeyHash, Active: true, Scopes: []string{"read"}, LastUsedAt: &old, CreatedAt: ak.CreatedAt}); err != nil {
		t.Fatal(err)
	}
	if code := serve(svc, counted, "read", plaintext); code != http.StatusOK || !lastUsed(keys, ak.ID).After(old) || counted.calls != 2 {
		t.Fatalf("after the interval: status %d, last used %v", code, lastUsed(keys, ak.ID))
	}

	// A failed write is logged; the authorized request still succeeds.
	broken := &failingUse{APIKeyRepo: memory.NewAPIKeyRepo()}
	brokenSvc := services.NewAuthService(users, broken, jwt, nil)
	plain, _, err := brokenSvc.CreateAPIKey(ctx, owner.ID, "broken", []string{"read"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if code := serve(brokenSvc, broken, "read", plain); code != http.StatusOK || broken.calls != 1 {
		t.Fatalf("failed recording: status %d, calls %d", code, broken.calls)
	}
}
