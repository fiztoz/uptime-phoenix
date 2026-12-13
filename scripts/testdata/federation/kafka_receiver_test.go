package http

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// This file is overlaid into the pinned extension's internal/http test package.
func TestServeFederationKafkaFixture(t *testing.T) {
	dir := os.Getenv("PHOENIX_FEDERATION_FIXTURE_DIR")
	if dir == "" {
		t.Fatal("fixture directory is required")
	}
	snaps, order := v1Clusters()
	for _, id := range order {
		snap := snaps[id]
		snap.ClusterID = "fixture-private-kafka-identifier"
		snap.PolledAt, snap.PollOK = time.Now().UTC(), true
		snap.SizeIncomplete, snap.MetadataUnavailable = false, false
		snap.TotalBytes = 35
		snaps[id] = snap
	}
	receiver, _, _ := newV1With(t, v1Config{secret: strings.Repeat("k", 32)}, snaps, order)
	server := httptest.NewServer(receiver.Handler())
	defer server.Close()
	if err := os.WriteFile(filepath.Join(dir, "kafka.address"), []byte(server.URL), 0600); err != nil {
		t.Fatal(err)
	}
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
