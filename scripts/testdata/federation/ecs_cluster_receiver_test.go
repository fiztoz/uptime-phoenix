package http

import (
	"log/slog"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/fiztoz/ecs-phoenix-ext/internal/identity"
	"github.com/fiztoz/ecs-phoenix-ext/internal/poller"
	"github.com/fiztoz/ecs-phoenix-ext/internal/store"
)

// This file is overlaid into the pinned ECS receiver's internal/http test
// package by scripts/f02-cluster/build-images.sh. It serves the production
// receiver mux on a Kubernetes Service port with a synthetic snapshot. The
// chart supplies PHOENIX_EXTENSION_ID (audience) and PHOENIX_IDENTITY_SECRET.
// It logs only verified claim fields and header presence, never tokens.
func TestServeClusterECSFixture(t *testing.T) {
	addr, base := os.Getenv("F02_LISTEN"), os.Getenv("F02_BASE_PATH")
	aud, secret := os.Getenv("PHOENIX_EXTENSION_ID"), os.Getenv("PHOENIX_IDENTITY_SECRET")
	if addr == "" || base == "" || aud == "" || len(secret) < 32 {
		t.Fatal("F02_LISTEN, F02_BASE_PATH, PHOENIX_EXTENSION_ID and a 32-byte PHOENIX_IDENTITY_SECRET are required")
	}
	verifier, err := identity.NewVerifier(secret, aud)
	if err != nil {
		t.Fatal(err)
	}
	snap := activitySnapshot()
	snap.Namespace = "fixture-private-ecs-namespace"
	snap.InventoryOK = true
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	receiver, err := New(Deps{
		Namespace: "fixture-storage", BasePath: base, Identity: verifier, ExtensionID: aud,
		Snapshots: &clusterFreshSnap{snap: snap, th: time.Hour}, Store: store.NewMem(), Log: logger,
	})
	if err != nil {
		t.Fatal(err)
	}
	serveClusterFixture(t, addr, clusterClaimLog(logger, func(raw string) (string, string, []string, error) {
		p, err := verifier.Verify(raw)
		return p.Subject, p.Kind, p.Scopes, err
	}, receiver.Handler()))
}

// clusterFreshSnap stands in for the poller: every read reports a poll and
// metering timestamp of "now", so the fixture stays fresh for the whole run.
type clusterFreshSnap struct {
	mu   sync.Mutex
	snap poller.Snapshot
	th   time.Duration
}

func (c *clusterFreshSnap) Snapshot() poller.Snapshot {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.snap
	s.PolledAt = time.Now().UTC()
	s.NamespaceUptodateTill = s.PolledAt
	return s
}

func (c *clusterFreshSnap) StaleThreshold() time.Duration { return c.th }
