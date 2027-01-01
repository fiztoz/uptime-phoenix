package middleware_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/labstack/echo/v4"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/auth"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/http/middleware"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository/memory"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

func TestSessionPrincipalRevocation(t *testing.T) {
	for _, transport := range []string{"bearer", "cookie", "session or key", "optional"} {
		t.Run(transport, func(t *testing.T) {
			users := memory.NewUserRepo()
			user := &domain.User{Username: "session-owner", Active: true}
			if err := users.Create(t.Context(), user); err != nil {
				t.Fatal(err)
			}
			jwt := auth.NewJWTAuthenticator(strings.Repeat("fixture", 8), 1, users)
			svc := services.NewAuthService(users, nil, jwt, nil)
			token, err := jwt.IssueSession(t.Context(), user.ID)
			if err != nil {
				t.Fatal(err)
			}
			gate := middleware.AuthMiddleware(svc)
			switch transport {
			case "cookie":
				gate = middleware.BearerOrSessionCookie(svc)
			case "session or key":
				gate = middleware.SessionOrAPIKey(svc, nil, "read")
			case "optional":
				gate = middleware.OptionalAuthMiddleware(svc)
			}
			reached := false
			e := echo.New()
			e.GET("/protected", func(c echo.Context) error {
				reached = true
				if transport == "optional" && c.Get(middleware.ContextUserIDKey) == nil {
					return c.NoContent(http.StatusOK)
				}
				return c.NoContent(http.StatusNoContent)
			}, gate)
			request := func(want int, wantReached bool) {
				t.Helper()
				reached = false
				req := httptest.NewRequest(http.MethodGet, "/protected", nil)
				if transport == "cookie" {
					req.AddCookie(&http.Cookie{Name: middleware.SessionCookieName, Value: token})
				} else {
					req.Header.Set("Authorization", "Bearer "+token)
				}
				rec := httptest.NewRecorder()
				e.ServeHTTP(rec, req)
				if rec.Code != want || reached != wantReached {
					t.Fatalf("HTTP=%d reached=%v; want %d/%v", rec.Code, reached, want, wantReached)
				}
			}
			request(http.StatusNoContent, true)
			user.Active = false
			if err := users.Update(t.Context(), user); err != nil {
				t.Fatal(err)
			}
			want, wantReached := http.StatusUnauthorized, false
			if transport == "optional" {
				want, wantReached = http.StatusOK, true
			}
			request(want, wantReached)
			if err := users.Delete(t.Context(), user.ID); err != nil {
				t.Fatal(err)
			}
			request(want, wantReached)
		})
	}
}

func TestSessionEndsWhenPasswordChanges(t *testing.T) {
	users := memory.NewUserRepo()
	jwt := auth.NewJWTAuthenticator(strings.Repeat("fixture", 8), 1, users)
	svc := services.NewAuthService(users, nil, jwt, nil)
	first, second := "first password", "second password"
	admin, err := svc.Register(t.Context(), "admin", first)
	if err != nil {
		t.Fatal(err)
	}
	member, err := svc.CreateUser(t.Context(), "member", first, true, false, "UTC", services.UserCapabilities{})
	if err != nil {
		t.Fatal(err)
	}
	login := func(username, password string) string {
		t.Helper()
		token, err := svc.Login(t.Context(), username, password)
		if err != nil {
			t.Fatal(err)
		}
		return token
	}
	e := echo.New()
	e.GET("/protected", func(c echo.Context) error { return c.NoContent(http.StatusNoContent) }, middleware.AuthMiddleware(svc))
	status := func(token string) int {
		req := httptest.NewRequest(http.MethodGet, "/protected", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		return rec.Code
	}

	adminSession, memberSession := login("admin", first), login("member", first)
	timezone := "Asia/Bangkok"
	if _, err := svc.UpdateUser(t.Context(), member.ID, nil, nil, nil, &timezone, nil, services.CapabilityUpdate{}); err != nil {
		t.Fatal(err)
	}
	if got := status(memberSession); got != http.StatusNoContent {
		t.Fatalf("session after an unrelated account change = %d, want 204", got)
	}
	if _, err := svc.UpdateUser(t.Context(), member.ID, nil, nil, nil, nil, &second, services.CapabilityUpdate{}); err != nil {
		t.Fatal(err)
	}
	if got := status(memberSession); got != http.StatusUnauthorized {
		t.Fatalf("session from before the password change = %d, want 401", got)
	}
	if _, _, err := svc.VerifySession(t.Context(), memberSession); err == nil {
		t.Fatal("a long-lived transport still accepts the earlier session")
	}
	if got := status(login("member", second)); got != http.StatusNoContent {
		t.Fatalf("session under the new password = %d, want 204", got)
	}
	if got := status(adminSession); got != http.StatusNoContent {
		t.Fatalf("session of user %d = %d, want 204", admin.ID, got)
	}
}

func TestAPIKeyPrincipalRevocation(t *testing.T) {
	for _, tc := range []struct {
		name       string
		authHeader string
		gate       func(*services.AuthService, *memory.APIKeyRepo) echo.MiddlewareFunc
	}{
		{
			name:       "session or key",
			authHeader: "X-API-Key",
			gate: func(svc *services.AuthService, keys *memory.APIKeyRepo) echo.MiddlewareFunc {
				return middleware.SessionOrAPIKey(svc, keys, "read")
			},
		},
		{
			name:       "api key only",
			authHeader: "Authorization",
			gate: func(svc *services.AuthService, keys *memory.APIKeyRepo) echo.MiddlewareFunc {
				return middleware.APIKeyMiddleware(svc, keys)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			users := memory.NewUserRepo()
			keys := memory.NewAPIKeyRepo()
			user := &domain.User{Username: "api-key-owner", Active: true, IsAdmin: true}
			if err := users.Create(t.Context(), user); err != nil {
				t.Fatal(err)
			}
			jwt := auth.NewJWTAuthenticator(strings.Repeat("fixture", 8), 1, users)
			svc := services.NewAuthService(users, keys, jwt, nil)
			plaintext, _, err := svc.CreateAPIKey(t.Context(), user.ID, "fixture", []string{"read", "metrics"}, nil)
			if err != nil {
				t.Fatal(err)
			}

			reached := false
			e := echo.New()
			e.GET("/protected", func(c echo.Context) error {
				reached = true
				return c.NoContent(http.StatusNoContent)
			}, tc.gate(svc, keys))
			request := func(want int, wantReached bool) {
				t.Helper()
				reached = false
				req := httptest.NewRequest(http.MethodGet, "/protected", nil)
				value := plaintext
				if tc.authHeader == "Authorization" {
					value = "ApiKey " + plaintext
				}
				req.Header.Set(tc.authHeader, value)
				rec := httptest.NewRecorder()
				e.ServeHTTP(rec, req)
				if rec.Code != want || reached != wantReached {
					t.Fatalf("HTTP=%d reached=%v; want %d/%v", rec.Code, reached, want, wantReached)
				}
			}

			request(http.StatusNoContent, true)
			user.Active = false
			if err := users.Update(t.Context(), user); err != nil {
				t.Fatal(err)
			}
			request(http.StatusUnauthorized, false)
			if err := users.Delete(t.Context(), user.ID); err != nil {
				t.Fatal(err)
			}
			request(http.StatusUnauthorized, false)
		})
	}
}
