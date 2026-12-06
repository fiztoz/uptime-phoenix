package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/probe"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

// Re-enter the real probe CLI in an isolated process, including its signal
// handling, scheduler, enrollment endpoint and exclusive identity lock.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "--takeover-probe-child" {
		os.Args = append(os.Args[:1], os.Args[2:]...)
		main()
		return
	}
	os.Exit(m.Run())
}

func startTakeoverProbe(t *testing.T) (dir string, connection domain.ProbeCredentialMetadata, token string) {
	t.Helper()
	dir = filepath.Join(t.TempDir(), "edge")
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	startup, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	init := exec.CommandContext(startup, executable, "--takeover-probe-child", "init", "--data-dir", dir)
	init.Env = []string{}
	output, err := init.Output()
	if err != nil {
		t.Fatalf("initialize probe: %v", err)
	}
	var identity struct {
		ProbeID         string `json:"probe_id"`
		StreamID        string `json:"stream_id"`
		Fingerprint     string `json:"certificate_fingerprint"`
		EnrollmentToken string `json:"enrollment_token"`
	}
	if err := json.Unmarshal(output, &identity); err != nil {
		t.Fatalf("decode initialized probe identity: %v", err)
	}

	cmd := exec.Command(executable, "--takeover-probe-child", "run", "--data-dir", dir, "--listen", "127.0.0.1:0")
	cmd.Env = []string{}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	listening := make(chan string, 1)
	stopped := make(chan struct{})
	var stopErr error
	go func() {
		scanner := bufio.NewScanner(stderr)
		for scanner.Scan() {
			var entry struct {
				Message string `json:"msg"`
				Address string `json:"address"`
			}
			if json.Unmarshal(scanner.Bytes(), &entry) == nil && entry.Message == "probe runtime listening" {
				listening <- entry.Address
			}
		}
		stopErr = errors.Join(scanner.Err(), cmd.Wait())
		close(stopped)
	}()
	t.Cleanup(func() {
		_ = cmd.Process.Signal(os.Interrupt)
		select {
		case <-stopped:
		case <-time.After(25 * time.Second):
			_ = cmd.Process.Kill()
			<-stopped
			t.Error("probe failed to shut down within its drain period")
		}
		if stopErr != nil {
			t.Errorf("probe process exited: %v", stopErr)
		}
	})

	var address string
	select {
	case address = <-listening:
	case <-stopped:
		t.Fatalf("probe exited before listening: %v", stopErr)
	case <-startup.Done():
		t.Fatal("probe did not report its listening address before the startup deadline")
	}
	connection = domain.ProbeCredentialMetadata{
		HubID: uuid.NewString(), ProbeID: identity.ProbeID, StreamID: identity.StreamID,
		EnrollmentID: uuid.NewString(), CredentialVersion: 1,
		Endpoint: "wss://" + address + "/ws/probe/v1", Fingerprint: identity.Fingerprint,
	}
	var secret [32]byte
	if _, err := rand.Read(secret[:]); err != nil {
		t.Fatal(err)
	}
	token = "phx_probe_" + base64.RawURLEncoding.EncodeToString(secret[:])
	hub := probe.NewHubTransport(probe.EndpointPolicy{AllowedCIDRs: []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")}})
	if err := hub.Enroll(startup, connection, identity.EnrollmentToken, token); err != nil {
		t.Fatalf("enroll probe over pinned TLS: %v", err)
	}
	return dir, connection, token
}
