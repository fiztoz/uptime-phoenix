package http

import (
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fiztoz/ecs-phoenix-ext/internal/identity"
	"github.com/fiztoz/ecs-phoenix-ext/internal/store"
)

// This file is overlaid into the pinned extension's internal/http test package.
func TestServeFederationECSFixture(t *testing.T) {
	dir := os.Getenv("PHOENIX_FEDERATION_FIXTURE_DIR")
	if dir == "" {
		t.Fatal("fixture directory is required")
	}
	verifier, err := identity.NewVerifier(strings.Repeat("e", 32), "storage")
	if err != nil {
		t.Fatal(err)
	}
	snap := activitySnapshot()
	snap.Namespace = "fixture-private-ecs-namespace"
	snap.PolledAt = time.Now().UTC()
	snap.NamespaceUptodateTill = snap.PolledAt
	snap.InventoryOK = true
	receiver, err := New(Deps{
		Namespace: "fixture-storage", BasePath: "/storage", Identity: verifier,
		Snapshots: &fakeSnap{snap: snap, th: time.Hour}, Store: store.NewMem(),
		Log: slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(receiver.Handler())
	defer server.Close()
	if err := os.WriteFile(filepath.Join(dir, "ecs.address"), []byte(server.URL), 0600); err != nil {
		t.Fatal(err)
	}
	waitForFederationStop(t, dir)
}

func waitForFederationStop(t *testing.T, dir string) {
	t.Helper()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	timer := time.NewTimer(90 * time.Second)
	defer timer.Stop()
	for {
		select {
		case <-ticker.C:
			if _, err := os.Stat(filepath.Join(dir, "stop")); err == nil {
				return
			} else if !os.IsNotExist(err) {
				t.Fatal(err)
			}
		case <-timer.C:
			t.Fatal("Phoenix fixture did not signal completion")
		}
	}
}
