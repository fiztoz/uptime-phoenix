package http

import (
	"context"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/fiztoz/kafka-phoenix-ext/internal/identity"
)

// This file is overlaid into the pinned Kafka receiver's internal/http test
// package by scripts/f02-cluster/build-images.sh. It serves the production
// receiver mux on a Kubernetes Service port with two synthetic clusters of
// 35 bytes each. The chart supplies PHOENIX_EXTENSION_ID (audience) and
// PHOENIX_IDENTITY_SECRET. No Kafka broker is contacted.
func TestServeClusterKafkaFixture(t *testing.T) {
	addr, base := os.Getenv("F02_LISTEN"), os.Getenv("F02_BASE_PATH")
	aud, secret := os.Getenv("PHOENIX_EXTENSION_ID"), os.Getenv("PHOENIX_IDENTITY_SECRET")
	if addr == "" || base == "" || aud == "" || len(secret) < 32 {
		t.Fatal("F02_LISTEN, F02_BASE_PATH, PHOENIX_EXTENSION_ID and a 32-byte PHOENIX_IDENTITY_SECRET are required")
	}
	verifier, err := identity.NewVerifier(secret, aud)
	if err != nil {
		t.Fatal(err)
	}
	fixtures, order := v1Clusters()
	src := newMultiSource(order, nil)
	// Stand in for the poller: keep every cluster's successful poll fresh.
	// fixtures is never written, so reading it here needs no lock.
	refresh := func() {
		for _, id := range order {
			snap := fixtures[id]
			snap.ClusterID = "fixture-private-kafka-identifier"
			snap.PolledAt, snap.PollOK = time.Now().UTC(), true
			snap.SizeIncomplete, snap.MetadataUnavailable = false, false
			snap.TotalBytes = 35
			src.set(id, snap)
		}
	}
	refresh()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				refresh()
			}
		}
	}()
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	receiver, err := New(Deps{
		BasePath: base, Identity: verifier, ExtensionID: aud,
		Clusters: src, Store: newMultiStore(), Log: logger,
	})
	if err != nil {
		t.Fatal(err)
	}
	serveClusterFixture(t, addr, clusterClaimLog(logger, func(raw string) (string, string, []string, error) {
		p, err := verifier.Verify(raw)
		return p.Subject, p.Kind, p.Scopes, err
	}, receiver.Handler()))
}
