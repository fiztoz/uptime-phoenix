package ws

import (
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/auth"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/eventbus"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository/memory"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

func TestHandleWebSocket_RevokedSessionClosesUnauthorized(t *testing.T) {
	for _, state := range []string{"deactivated", "deleted", "password changed"} {
		t.Run(state, func(t *testing.T) {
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
			switch state {
			case "deactivated":
				user.Active = false
				err = users.Update(t.Context(), user)
			case "deleted":
				err = users.Delete(t.Context(), user.ID)
			case "password changed":
				password := "another password"
				_, err = svc.UpdateUser(t.Context(), user.ID, nil, nil, nil, nil, &password, services.CapabilityUpdate{})
			}
			if err != nil {
				t.Fatal(err)
			}
			server := serveHandleWebSocket(t, newAuthCloseHub(t), svc, token)
			t.Cleanup(server.Close)
			conn, cancel := dialWS(t, server)
			defer cancel()
			if got := readWSUntilClose(t, conn, 2*time.Second); got != StatusUnauthorized {
				t.Fatalf("revoked session close status=%d, want unauthorized", got)
			}
		})
	}
}

func TestHandleWebSocket_RevokedSessionClosesEstablishedConnection(t *testing.T) {
	users := memory.NewUserRepo()
	user := &domain.User{Username: "connected-session-owner", Active: true}
	if err := users.Create(t.Context(), user); err != nil {
		t.Fatal(err)
	}

	bus := eventbus.NewMemoryBus()
	t.Cleanup(bus.Close)
	access := services.NewAccessService(users, memory.NewUserPermissionRepo(), nil, nil)
	access.SetEventBus(bus)
	hub := NewHub(bus, nil, nil, access, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if !hub.waitReady(2 * time.Second) {
		t.Fatal("hub never subscribed to access invalidations")
	}
	authSvc := services.NewAuthService(users, nil, closeAuthn{
		userID:    user.ID,
		expiresAt: time.Now().Add(time.Hour),
	}, nil)
	authSvc.SetUserChangeHook(access.InvalidateUser)

	server := serveHandleWebSocket(t, hub, authSvc, "established-session")
	t.Cleanup(server.Close)
	conn, cancel := dialWS(t, server)
	defer cancel()

	deadline := time.Now().Add(2 * time.Second)
	for hub.ActiveConnections() != 1 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if hub.ActiveConnections() != 1 {
		t.Fatal("session was not established before deactivation")
	}
	active := false
	if _, err := authSvc.UpdateUser(t.Context(), user.ID, nil, &active, nil, nil, nil, services.CapabilityUpdate{}); err != nil {
		t.Fatal(err)
	}

	if got := readWSUntilClose(t, conn, 2*time.Second); got != StatusUnauthorized {
		t.Fatalf("revoked established session close status=%d, want unauthorized", got)
	}
}
