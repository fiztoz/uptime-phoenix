package repository_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/auth"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/http/middleware"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

// TestAPIKeyLastUsedContract pins RecordUse on each engine: second precision
// in UTC, at most once per interval, never backward, one key only, and the
// production middleware recording only accepted requests.
func TestAPIKeyLastUsedContract(t *testing.T) {
	for _, engine := range []string{"sqlite", "mariadb"} {
		t.Run(engine, func(t *testing.T) { verifyAPIKeyLastUsed(t, newTOTPReplayFixture(t, engine)) })
	}
}

func verifyAPIKeyLastUsed(t *testing.T, f totpReplayFixture) {
	ctx := t.Context()
	repos, keys := bearerRepos(f.engine, f.open(t))
	jwt := auth.NewJWTAuthenticator(strings.Repeat("last-used-", 4), 1, repos.users)
	svc := services.NewAuthService(repos.users, keys, jwt, nil)
	owner, err := svc.CreateUser(ctx, "last-used-owner", "SafePassword1", true, true, "UTC", services.UserCapabilities{})
	if err != nil {
		t.Fatal(err)
	}
	mint := func(name string) (string, *domain.APIKey) {
		t.Helper()
		plaintext, ak, err := svc.CreateAPIKey(ctx, owner.ID, name, []string{"read"}, nil)
		if err != nil {
			t.Fatal(err)
		}
		return plaintext, ak
	}
	stored := func(t *testing.T, id int64) *time.Time {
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
		t.Fatalf("key %d not listed", id)
		return nil
	}
	same := func(t *testing.T, step string, got *time.Time, want time.Time) {
		t.Helper()
		if got == nil || !got.Equal(want) {
			t.Fatalf("%s: last used %v, want %v", step, got, want)
		}
	}
	_, key := mint("stamped")
	_, other := mint("untouched")
	// A sub-second, non-UTC instant: storage must keep the UTC second (rule 6).
	bangkok := time.FixedZone("UTC+7", 7*3600)
	base := time.Date(2026, 12, 20, 17, 30, 15, 900_000_000, bangkok)
	want := base.UTC().Truncate(time.Second)

	t.Run("NeverUsedIsNull", func(t *testing.T) {
		if got := stored(t, key.ID); got != nil {
			t.Fatalf("new key last used %v", got)
		}
	})
	t.Run("FirstUse", func(t *testing.T) {
		if err := keys.RecordUse(ctx, key.ID, base); err != nil {
			t.Fatal(err)
		}
		same(t, "first use", stored(t, key.ID), want)
		if got := stored(t, other.ID); got != nil {
			t.Fatalf("another key was stamped: %v", got)
		}
	})
	// Later calls alternate zones, as replicas configured differently would.
	t.Run("WithinInterval", func(t *testing.T) {
		if err := keys.RecordUse(ctx, key.ID, base.UTC().Add(domain.APIKeyActivityInterval-time.Second)); err != nil {
			t.Fatal(err)
		}
		same(t, "59 seconds later", stored(t, key.ID), want)
	})
	t.Run("NeverBackward", func(t *testing.T) {
		// A replica whose clock is ten minutes slow.
		if err := keys.RecordUse(ctx, key.ID, base.Add(-10*time.Minute)); err != nil {
			t.Fatal(err)
		}
		same(t, "slow clock", stored(t, key.ID), want)
	})
	t.Run("AfterInterval", func(t *testing.T) {
		next := base.UTC().Add(domain.APIKeyActivityInterval)
		if err := keys.RecordUse(ctx, key.ID, next); err != nil {
			t.Fatal(err)
		}
		same(t, "one interval later", stored(t, key.ID), next.UTC().Truncate(time.Second))
	})
	t.Run("MissingKey", func(t *testing.T) {
		if err := keys.RecordUse(ctx, 1<<40, base); err != nil {
			t.Fatalf("missing key: %v", err)
		}
	})
	t.Run("ProductionMiddleware", func(t *testing.T) {
		plaintext, fresh := mint("middleware")
		call := func(scope string) int {
			t.Helper()
			e := echo.New()
			e.GET("/x", func(c echo.Context) error { return c.NoContent(http.StatusOK) },
				middleware.SessionOrAPIKey(services.NewAuthService(repos.users, keys, jwt, nil), keys, scope))
			r := httptest.NewRequest(http.MethodGet, "/x", nil)
			r.Header.Set("X-API-Key", plaintext)
			w := httptest.NewRecorder()
			e.ServeHTTP(w, r)
			return w.Code
		}
		if code := call("write"); code != http.StatusUnauthorized || stored(t, fresh.ID) != nil {
			t.Fatalf("refused for scope: status %d, last used %v", code, stored(t, fresh.ID))
		}
		before := time.Now().UTC().Truncate(time.Second)
		if code := call("read"); code != http.StatusOK {
			t.Fatalf("accepted: status %d", code)
		}
		got := stored(t, fresh.ID)
		if got == nil || got.Before(before) || got.After(time.Now().Add(time.Second)) {
			t.Fatalf("accepted request recorded %v, want within [%v, now]", got, before)
		}
	})
}
