//go:build linux && phoenix_systemd_acceptance

package provisioning

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

type acceptanceSystemctl struct{ t *testing.T }

func (s acceptanceSystemctl) Run(ctx context.Context, args ...string) (string, int, error) {
	cmd := exec.CommandContext(ctx, "/usr/bin/systemctl", args...)
	b, err := cmd.Output()
	s.t.Logf("systemd fixture: %s ok=%t", args[0], err == nil)
	if err != nil {
		return "", -1, err
	}
	return string(b), 0, nil
}

// TestDisposableSystemdUpgrade boots two differently pinned builds of the real
// probe with the generated unit. Never run on a shared host. PrivateNetwork
// isolates its listener; init output is intentionally discarded.
func TestDisposableSystemdUpgrade(t *testing.T) {
	if os.Geteuid() != 0 || os.Getenv("RUNNER_ENVIRONMENT") != "github-hosted" || os.Getenv("GITHUB_ACTIONS") != "true" {
		t.Fatal("disposable GitHub-hosted systemd runner required")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	fixture := os.Getenv("PHOENIX_UPGRADE_FIXTURES")
	if !filepath.IsAbs(fixture) {
		t.Fatal("missing fixture directory")
	}
	read := func(name string) []byte {
		b, err := os.ReadFile(filepath.Join(fixture, name))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	before, after := read("previous"), read("target")
	pin := func(v string, b []byte) domain.ProbeBinaryPin {
		return domain.ProbeBinaryPin{Version: v, SHA256: fmt.Sprintf("%x", sha256.Sum256(b)), Size: int64(len(b)), Architecture: "amd64"}
	}
	i := domain.ProbeUpgradeIntent{Stage: stageHeaderFixture(t, false, "amd64"), Previous: pin("1.0.0", before), Target: pin("1.1.0", after), UpgradeID: upgradeTestUpgradeID, OwnerID: upgradeTestOwnerID, ProbeID: upgradeTestProbeID, StreamID: upgradeTestStreamID, RequestedBy: 1, BaselineGeneration: 1}
	op, err := uuid.NewRandom()
	if err != nil {
		t.Fatal(err)
	}
	i.Stage.Identity.OperationID = op.String()
	i.Stage.Identity.ListenPort = 19443
	i.Stage.Identity.Host.User = "root"
	i.Stage.Identity.Binary = i.Previous
	if !i.Valid() {
		t.Fatal("invalid fixture")
	}
	base := filepath.Base(i.Stage.Directory())
	data := filepath.Join("/var/lib", base)
	// A hosted runner may share /opt with its tool cache. Exercise the same
	// protected descriptor contract without changing the runner's global /opt.
	optParent, err := os.MkdirTemp("/var/lib", "phoenix-acceptance-opt-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Remove(optParent); err != nil {
			t.Error(err)
		}
	})
	artifact := filepath.Join(optParent, base)
	unit := base + ".service"
	unitDir := "/etc/systemd/system"
	bin := t.TempDir()
	mkdir := func(p string) {
		if err := os.Mkdir(p, 0700); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := os.RemoveAll(p); err != nil {
				t.Error(err)
			}
		})
	}
	mkdir(data)
	mkdir(artifact)
	drop := filepath.Join(unitDir, unit+".d")
	mkdir(drop)
	write := func(p string, b []byte, m os.FileMode) {
		f, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_WRONLY, m)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := f.Close(); err != nil {
				t.Error(err)
			}
		}()
		if _, err = f.Write(b); err != nil {
			t.Fatal(err)
		}
		if err = f.Chmod(m); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(drop, "network.conf"), []byte("[Service]\nPrivateNetwork=yes\nBindReadOnlyPaths="+optParent+":/opt\n"), 0644)
	unitPath := filepath.Join(unitDir, unit)
	write(unitPath, []byte(domain.ProbeSystemdUnit(i.Stage.Identity)), 0644)
	t.Cleanup(func() { _ = os.Remove(unitPath) })
	exe := filepath.Join(artifact, i.Previous.ReleaseName())
	write(exe, before, 0555)
	write(filepath.Join(artifact, domain.ProbeBinaryStageMarkerName), []byte(i.Stage.Marker()), 0444)
	helperBytes := []byte("fixture-helper")
	helper := pin("1.1.0", helperBytes)
	write(filepath.Join(bin, "phoenix-probe-admin"), helperBytes, 0755)
	if err := exec.CommandContext(ctx, exe, "init", "--data-dir", data).Run(); err != nil {
		t.Fatalf("initializing fixture: %v", err)
	}
	write(filepath.Join(data, "acceptance-sentinel"), []byte("preserved"), 0600)
	system := acceptanceSystemctl{t: t}
	manage := func(args ...string) {
		if _, _, err := system.Run(ctx, args...); err != nil {
			t.Fatal(err)
		}
	}
	manage("daemon-reload")
	t.Cleanup(func() {
		end, stop := context.WithTimeout(context.Background(), 20*time.Second)
		defer stop()
		_, _, _ = system.Run(end, "stop", unit)
	})
	manage("start", unit)
	open := func(p string) *os.File {
		f, err := os.Open(p)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = f.Close() })
		return f
	}
	bp, opt, units := open(bin), open(optParent), open(unitDir)
	layout, ok := systemdUpgradeLayoutFor(i)
	if !ok {
		t.Fatal("fixture: invalid layout")
	}
	for label, p := range map[string]*os.File{"helper parent": bp, "runtime parent": opt, "unit parent": units} {
		if !systemdUpgradeProtectedParent(p) {
			t.Fatalf("fixture: unprotected %s", label)
		}
	}
	if !systemdUpgradeHelperMatches(bp, helper) {
		t.Fatal("fixture: helper mismatch")
	}
	ad := open(artifact)
	previous, ok := systemdUpgradeArtifactMatches(ad, layout, i.Previous)
	if !ok {
		t.Fatal("fixture: original runtime/marker mismatch")
	}
	if !hostActionUnitMatches(units, layout.unitName, layout.unit) {
		t.Fatal("fixture: unit bytes or metadata mismatch")
	}
	if !validProbeBinary(ctx, bytes.NewReader(after), i.Target) {
		t.Fatal("fixture: invalid release ELF")
	}
	if s, code, e := system.Run(ctx, "is-active", unit); e != nil || code != 0 || s != "active\n" {
		t.Fatalf("fixture: systemd unit not active (exit %d)", code)
	}
	for deadline := time.Now().Add(10 * time.Second); ; {
		if systemdUpgradeMainPID(ctx, system, unit, previous) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("fixture: systemd did not boot with recorded executable inode")
		}
		time.Sleep(50 * time.Millisecond)
	}
	for _, commit := range []bool{false, true} {
		want := "rolled_back"
		if commit {
			want = "verified"
		}
		var seen bool
		got := ApplySystemdUpgrade(ctx, bp, opt, units, i, helper, bytes.NewReader(after), system, func(context.Context) bool { seen = true; return commit })
		if got != want || !seen {
			t.Fatalf("systemd switch: got %s, want %s; confirm invoked=%t", got, want, seen)
		}
	}
	f, err := os.Open(exe)
	if err != nil {
		t.Fatal(err)
	}
	h := sha256.New()
	_, err = io.Copy(h, f)
	_ = f.Close()
	if err != nil || fmt.Sprintf("%x", h.Sum(nil)) != i.Target.SHA256 {
		t.Fatal("wrong effective release")
	}
	if b, err := os.ReadFile(filepath.Join(data, "acceptance-sentinel")); err != nil || string(b) != "preserved" {
		t.Fatal("lost data")
	}
}
