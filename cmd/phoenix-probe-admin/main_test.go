package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// Use the real command entry point in separate processes. Capturing only the
// injected result writer would miss migrations accidentally writing to stdout.
func TestProbeAdminHelperProcess(t *testing.T) {
	if os.Getenv("PHOENIX_PROBE_ADMIN_TEST_PROCESS") != "1" {
		return
	}
	separator := slices.Index(os.Args, "--")
	if separator < 0 {
		t.Fatal("missing command arguments")
	}
	os.Args = append([]string{"phoenix-probe-admin"}, os.Args[separator+1:]...)
	main()
}

// A missing or weak JWT_SECRET must be named on stderr: the generic
// "Invalid hub environment configuration" left operators guessing which of
// the hub's settings broke the CLI.
func TestProbeAdminNamesJWTSecretWhenItIsTheConfigProblem(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for _, secret := range []string{"", "change_me_jwt", "short-but-not-published"} {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		cmd := exec.CommandContext(ctx, executable, "-test.run=^TestProbeAdminHelperProcess$", "--", "status")
		cmd.Env = append(os.Environ(), "PHOENIX_PROBE_ADMIN_TEST_PROCESS=1", "DB_ENGINE=sqlite",
			"DB_DSN=file:"+filepath.Join(dir, "hub.db"), "PROBES_ENABLED=false", "PROBE_HUB_ID=",
			"PRODUCTION=false", "JWT_SECRET="+secret)
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		runErr := cmd.Run()
		cancel()
		var exitErr *exec.ExitError
		if !errors.As(runErr, &exitErr) || exitErr.ExitCode() != 2 {
			t.Fatalf("JWT_SECRET of length %d: exit = %v, want exit code 2; stderr=%s", len(secret), runErr, stderr.String())
		}
		if !strings.Contains(stderr.String(), "JWT_SECRET") {
			t.Fatalf("JWT_SECRET of length %d: stderr does not name JWT_SECRET: %q", len(secret), stderr.String())
		}
		if secret != "" && strings.Contains(stderr.String(), secret) {
			t.Fatalf("stderr echoes the configured JWT_SECRET")
		}
		if stdout.Len() != 0 {
			t.Fatalf("config failure wrote to stdout: %q", stdout.String())
		}
	}
}

// Help must work on a machine with no hub config: the release gate runs
// `phoenix-probe-admin help` on the built artifact, and operators run it to
// read usage before configuring anything.
func TestProbeAdminHelpNeedsNoHubConfig(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		args []string
		exit int
	}{{[]string{"help"}, 0}, {[]string{"--help"}, 0}, {nil, 2}, {[]string{"no-such-command"}, 2}} {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		cmd := exec.CommandContext(ctx, executable, append([]string{"-test.run=^TestProbeAdminHelperProcess$", "--"}, tc.args...)...)
		cmd.Env = append(os.Environ(), "PHOENIX_PROBE_ADMIN_TEST_PROCESS=1", "JWT_SECRET=")
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		runErr := cmd.Run()
		cancel()
		code := 0
		var exitErr *exec.ExitError
		if errors.As(runErr, &exitErr) {
			code = exitErr.ExitCode()
		} else if runErr != nil {
			t.Fatalf("%v: %v", tc.args, runErr)
		}
		if code != tc.exit {
			t.Fatalf("%v: exit %d, want %d; stderr=%s", tc.args, code, tc.exit, stderr.String())
		}
		usage := stdout.String() + stderr.String()
		if strings.Contains(usage, "JWT_SECRET is required") || !strings.Contains(usage, "register") {
			t.Fatalf("%v: want usage without a config error; stdout=%q stderr=%q", tc.args, stdout.String(), stderr.String())
		}
	}
}

func TestHubConfigErrorMessageStaysGenericForOtherErrors(t *testing.T) {
	t.Parallel()
	if got := hubConfigErrorMessage(errors.New(`DB_DSN "user:pw@tcp(x)/db" invalid`)); got != "Invalid hub environment configuration" {
		t.Fatalf("non-JWT config error message = %q; must stay generic (other errors may quote values)", got)
	}
}

func TestProbeAdminWatchdogSettingsAcrossProcesses(t *testing.T) {
	dir := t.TempDir()
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	keyFile, policyFile := filepath.Join(dir, "hub.key"), filepath.Join(dir, "endpoints.json")
	if err := os.WriteFile(keyFile, key, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(policyFile, []byte(`{"allowed_cidrs":["127.0.0.1/32"]}`), 0600); err != nil {
		t.Fatal(err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	env := append(os.Environ(), "PHOENIX_PROBE_ADMIN_TEST_PROCESS=1", "DB_ENGINE=sqlite",
		"DB_DSN=file:"+filepath.Join(dir, "hub.db")+"?_pragma=foreign_keys(1)&_pragma=busy_timeout(10000)",
		"PROBE_SECRET_KEY_FILE="+keyFile, "PROBE_ENDPOINT_POLICY_FILE="+policyFile,
		"PROBES_ENABLED=false", "PROBE_HUB_ID=", "JWT_SECRET=probe-admin-cli-test-only-jwt-secret-0123456789", "PRODUCTION=false")
	type result struct {
		State           string `json:"state"`
		AppliedRevision string `json:"applied_revision"`
		Watchdog        struct {
			Revision         string  `json:"revision"`
			Enabled          bool    `json:"enabled"`
			LostAfterSeconds int     `json:"lost_after_seconds"`
			NotificationIDs  []int64 `json:"notification_ids"`
		} `json:"watchdog"`
		AlertChannels struct {
			Revision string `json:"revision"`
			Channels []struct {
				NotificationID int64 `json:"notification_id"`
			} `json:"channels"`
		} `json:"alert_channels"`
	}
	run := func(success bool, args ...string) result {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, executable, append([]string{"-test.run=^TestProbeAdminHelperProcess$", "--"}, args...)...)
		cmd.Env = env
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		err := cmd.Run()
		if (err == nil) != success {
			t.Fatalf("%s exit: %v; %s", args[0], err, stderr.String())
		}
		var out result
		if success {
			if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
				t.Fatalf("%s did not return one JSON result: %v; stdout=%s", args[0], err, stdout.String())
			}
		} else if stdout.Len() != 0 {
			t.Fatal("failed command emitted a success result")
		}
		return out
	}
	const probeID = "26dbf694-6b24-4e35-b710-cf8734c6015d"
	run(true, "register", "--probe-id", probeID, "--stream-id", "443c8055-a01f-4361-b01c-9425b0c920be", "--key", "bkk-edge", "--name", "Bangkok", "--location", "TH", "--endpoint", "wss://127.0.0.1:49999/ws/probe/v1", "--fingerprint", "abababababababababababababababababababababababababababababababab")
	s := run(true, "status", "--probe-id", probeID)
	if s.Watchdog.Revision != "0" || s.Watchdog.Enabled {
		t.Fatal("new registration not disabled by default")
	}
	s = run(true, "watchdog", "--probe-id", probeID, "--expected-revision", "0", "--enabled=false")
	if s.Watchdog.Revision != "0" {
		t.Fatal("unchanged default created an edit")
	}
	s = run(true, "watchdog", "--probe-id", probeID, "--expected-revision", "0", "--enabled=true", "--lost-after-seconds", "120", "--resend-interval", "5")
	if s.State != "watchdog_saved" || s.Watchdog.Revision != "1" {
		t.Fatal("settings did not commit")
	}
	s = run(true, "status", "--probe-id", probeID)
	if !s.Watchdog.Enabled || s.Watchdog.LostAfterSeconds != 120 || s.AppliedRevision != "0" || len(s.Watchdog.NotificationIDs) != 0 {
		t.Fatal("restart lost intent or invented an applied receipt")
	}
	run(false, "watchdog", "--probe-id", probeID, "--expected-revision", "0", "--enabled=false")
	run(false, "watchdog", "--probe-id", probeID, "--expected-revision", "1")
	run(false, "watchdog", "--probe-id", probeID, "--expected-revision", "1", "--enabled=false", "--lost-after-seconds", "4294967386")
	s = run(true, "watchdog", "--probe-id", probeID, "--expected-revision", "1", "--enabled=false")
	if s.Watchdog.Revision != "2" || s.Watchdog.Enabled {
		t.Fatal("complete disable did not persist")
	}
	if s = run(true, "status", "--probe-id", probeID); s.AlertChannels.Revision != "0" || s.AlertChannels.Channels == nil || len(s.AlertChannels.Channels) != 0 {
		t.Fatalf("new registration has an alert list: %+v", s.AlertChannels)
	}
	if s = run(true, "alert-channels", "--probe-id", probeID, "--expected-revision", "0", "--notifications", ""); s.State != "alert_channels_saved" || s.AlertChannels.Revision != "0" {
		t.Fatalf("clearing an empty list: %+v", s)
	}
	run(false, "alert-channels", "--probe-id", probeID, "--expected-revision", "0")
	run(false, "alert-channels", "--probe-id", probeID, "--expected-revision", "0", "--notifications", "987654321")
}
