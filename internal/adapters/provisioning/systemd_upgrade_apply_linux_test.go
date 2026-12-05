//go:build linux

package provisioning

// These tests exercise ApplySystemdUpgrade's real Linux effects instead of a
// model of them: an actual renameat2(RENAME_EXCHANGE) swap between two real
// files in one temp directory, the exclusive same-directory inode holder, the
// rollback exchange, and the strict MainPID/executable check. Only the two
// things a test may not do are faked - the three borrowed protected parents are
// t.TempDir() descriptors standing in for /usr/local/bin, /opt and
// /etc/systemd/system, and systemctl is a recording ProbeSystemctl.
//
// The payload is genuinely built, not synthesized: a CGO-free linux/<hostarch>
// probe ELF with the release build info `validProbeBinary` requires. It is also
// a real, executable process image, so the fake systemctl can start a process on
// the runtime path and the helper's own /proc/<pid>/exe comparison has something
// true to compare. No sudo, no real systemctl, no network and no key material.
// Ownership checks are against the test process's own euid, so the real host's
// root-ownership requirement is not established here.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

const (
	upgradeTestOperationID = "11111111-1111-4111-8111-111111111111"
	upgradeTestOwnerID     = "22222222-2222-4222-8222-222222222222"
	upgradeTestAttemptID   = "33333333-3333-4333-8333-333333333333"
	upgradeTestUpgradeID   = "44444444-4444-4444-8444-444444444444"
	upgradeTestProbeID     = "55555555-5555-4555-8555-555555555555"
	upgradeTestStreamID    = "66666666-6666-4666-8666-666666666666"

	upgradeTestPreviousVersion = "1.2.3"
	upgradeTestTargetVersion   = "1.2.4"

	// upgradeTestHelperBytes stands in for the pinned phoenix-probe-admin
	// helper. ApplySystemdUpgrade checks its size and SHA-256, not its format.
	upgradeTestHelperBytes = "phoenix-probe-admin test helper, not an ELF\n"
)

var (
	upgradeFixtureMu sync.Mutex
	upgradeFixtures  = map[string][]byte{}
)

// upgradeFixtureBinary builds (once per version) a real CGO-free probe ELF for
// the architecture the test itself runs on, because the fake systemctl executes
// it. It mirrors the release contract validProbeBinary enforces: ET_EXEC, no
// PT_INTERP, linux, CGO_ENABLED=0 and a build info path of cmd/probe in this
// module. The program blocks on stdin so its executable inode stays mapped
// until the test closes the pipe.
func upgradeFixtureBinary(t *testing.T, version string) []byte {
	t.Helper()
	if arch := runtime.GOARCH; arch != "amd64" && arch != "arm64" {
		t.Skipf("the release ELF contract covers amd64 and arm64 only, not %s", arch)
	}
	upgradeFixtureMu.Lock()
	defer upgradeFixtureMu.Unlock()
	if data, ok := upgradeFixtures[version]; ok {
		return data
	}
	dir := t.TempDir()
	files := map[string]string{
		"go.mod": "module github.com/fiztoz/uptime-phoenix\n\ngo 1.23\n",
		"cmd/probe/main.go": `package main

import (
	"io"
	"os"
)

// Version is injected with -ldflags so two fixtures differ byte for byte.
var Version = "dev"

func main() {
	// Hold the executable inode mapped until the test closes stdin, so
	// /proc/<pid>/exe keeps resolving to this exact file.
	_, _ = io.Copy(io.Discard, os.Stdin)
	_, _ = os.Stdout.WriteString("probe " + Version + "\n")
}
`,
	}
	for name, body := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// go test puts the running toolchain's bin directory first on PATH, so this
	// is the same go that built the test binary.
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Skipf("no go toolchain to build the fixture: %v", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, goBin, "build", "-trimpath", "-buildmode=exe",
		"-ldflags=-s -w -X main.Version="+version, "-o", "fixture", "./cmd/probe")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOOS=linux", "GOARCH="+runtime.GOARCH, "CGO_ENABLED=0",
		"GOWORK=off", "GOENV=off", "GOTOOLCHAIN=local", "GOPROXY=off", "GOSUMDB=off", "GOFLAGS=")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("fixture build: %v: %s", err, out)
	}
	data, err := os.ReadFile(filepath.Join(dir, "fixture"))
	if err != nil {
		t.Fatal(err)
	}
	upgradeFixtures[version] = data
	return data
}

// upgradeFixturePin pins fixture bytes and proves the production ELF contract
// accepts them, so a fixture drift fails here instead of inside a swap.
func upgradeFixturePin(t *testing.T, data []byte, version string) domain.ProbeBinaryPin {
	t.Helper()
	pin := upgradePin(data, version)
	if !validProbeBinary(t.Context(), bytes.NewReader(data), pin) {
		t.Fatal("fixture is not an acceptable release ELF")
	}
	return pin
}

func upgradePin(data []byte, version string) domain.ProbeBinaryPin {
	sum := sha256.Sum256(data)
	return domain.ProbeBinaryPin{
		Version:      version,
		Architecture: runtime.GOARCH,
		SHA256:       hex.EncodeToString(sum[:]),
		Size:         int64(len(data)),
	}
}

func upgradeSHABytes(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func upgradeSHAFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return upgradeSHABytes(data)
}

// upgradeFingerprint is a canonical OpenSSH SHA256 fingerprint of one byte.
func upgradeFingerprint(b byte) string {
	return "SHA256:" + base64.RawStdEncoding.EncodeToString(bytes.Repeat([]byte{b}, 32))
}

// upgradeHost is the recorded systemd install ApplySystemdUpgrade upgrades: the
// three borrowed parents plus exactly one artifact directory holding the stage
// marker and the pinned previous release.
type upgradeHost struct {
	binRoot  string
	optRoot  string
	unitRoot string
	bin      *os.File
	opt      *os.File
	units    *os.File

	artifactDir string
	runtimePath string
	backupPath  string
	unitPath    string
	helperPath  string

	dirName  string
	execName string
	unitName string

	helperBytes []byte
	unitBytes   []byte
	markerBytes []byte

	previousIno unix.Stat_t
	helperPin   domain.ProbeBinaryPin
	previousPin domain.ProbeBinaryPin
	targetPin   domain.ProbeBinaryPin
	previous    []byte
	target      []byte

	intent    domain.ProbeUpgradeIntent
	systemctl *upgradeSystemctl
}

// newUpgradeHost builds the host layout a successful install leaves behind and
// the intent that describes replacing its release with target. Modes are set
// explicitly, never by umask.
func newUpgradeHost(t *testing.T, previous, target []byte) *upgradeHost {
	t.Helper()
	upgradeRequireExchange(t)
	h := &upgradeHost{
		previous:    previous,
		target:      target,
		previousPin: upgradeFixturePin(t, previous, upgradeTestPreviousVersion),
		targetPin:   upgradeFixturePin(t, target, upgradeTestTargetVersion),
		helperBytes: []byte(upgradeTestHelperBytes),
	}
	if h.previousPin.SHA256 == h.targetPin.SHA256 {
		t.Fatal("fixtures are byte-identical; the upgrade contract needs distinct releases")
	}
	h.helperPin = upgradePin(h.helperBytes, "0.9.0")

	identity := domain.ProbeInstallIdentity{
		OperationID:          upgradeTestOperationID,
		Host:                 domain.ProbeSSHHost{Address: "edge.example.test:22", User: "root"},
		HostKeyFingerprint:   upgradeFingerprint(0),
		ClientKeyFingerprint: upgradeFingerprint(1),
		RequestedBy:          7,
		LayoutVersion:        domain.ProbeInstallLayoutVersion,
		Mode:                 domain.ProbeInstallSystemd,
		// The original install receipt pins the bytes that are installed now.
		Binary: h.previousPin,
	}
	stage := domain.ProbeBinaryStageIntent{Identity: identity, OwnerID: upgradeTestOwnerID, AttemptID: upgradeTestAttemptID}
	h.intent = domain.ProbeUpgradeIntent{
		Stage:              stage,
		Previous:           h.previousPin,
		Target:             h.targetPin,
		UpgradeID:          upgradeTestUpgradeID,
		OwnerID:            upgradeTestOwnerID,
		ProbeID:            upgradeTestProbeID,
		StreamID:           upgradeTestStreamID,
		RequestedBy:        7,
		BaselineGeneration: 3,
	}
	if !h.intent.Valid() {
		t.Fatal("fixture intent is not a valid upgrade intent")
	}
	// Names come from the original install identity, never from the new pin.
	h.dirName = "uptime-phoenix-probe-" + upgradeTestOperationID
	h.execName = h.previousPin.ReleaseName()
	h.unitName = h.dirName + ".service"
	if base := filepath.Base(stage.Directory()); base != h.dirName {
		t.Fatalf("artifact directory %q, want %q", base, h.dirName)
	}
	if _, service, ok := domain.ProbeInstallLayout(identity); !ok || service.Reference != h.unitName {
		t.Fatalf("service reference %+v, want %q", service, h.unitName)
	}
	if layout, ok := systemdUpgradeLayoutFor(h.intent); !ok || layout.execName != h.execName || layout.backupName != h.execName+systemdUpgradeSuffix {
		t.Fatalf("layout %+v is not the recorded install's", layout)
	}

	h.unitBytes = []byte(domain.ProbeSystemdUnit(identity))
	h.markerBytes = []byte(stage.Marker())
	if len(h.unitBytes) == 0 || len(h.markerBytes) == 0 {
		t.Fatal("empty unit or stage marker")
	}

	h.binRoot, h.bin = hostActApplyParent(t)
	h.optRoot, h.opt = hostActApplyParent(t)
	h.unitRoot, h.units = hostActApplyParent(t)
	h.artifactDir = filepath.Join(h.optRoot, h.dirName)
	h.runtimePath = filepath.Join(h.artifactDir, h.execName)
	h.backupPath = h.runtimePath + systemdUpgradeSuffix
	h.unitPath = filepath.Join(h.unitRoot, h.unitName)
	h.helperPath = filepath.Join(h.binRoot, systemdUpgradeHelperName)
	if err := os.Mkdir(h.artifactDir, 0o700); err != nil {
		t.Fatal(err)
	}
	upgradeRequireMode(t, h.artifactDir, localStageDirPerm)
	upgradeWriteFile(t, h.runtimePath, previous, localStageBinPerm)
	upgradeWriteFile(t, filepath.Join(h.artifactDir, domain.ProbeBinaryStageMarkerName), h.markerBytes, os.FileMode(localStageMarkPerm))
	upgradeWriteFile(t, h.unitPath, h.unitBytes, 0o644)
	upgradeWriteFile(t, h.helperPath, h.helperBytes, systemdUpgradeHelperPerm)

	st, err := os.Lstat(h.runtimePath)
	if err != nil {
		t.Fatal(err)
	}
	h.previousIno = *upgradeStatOf(t, st)
	h.systemctl = &upgradeSystemctl{t: t, runtimePath: h.runtimePath, backupPath: h.backupPath, previousIno: h.previousIno, active: "active\n"}
	h.systemctl.mainPID = h.systemctl.spawnRuntime
	upgradeShortenWait(t)
	return h
}

// upgradeWriteFile writes data and then sets exactly mode, defeating the umask,
// and proves the mode is representable on this filesystem.
func upgradeWriteFile(t *testing.T, path string, data []byte, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	upgradeRequireMode(t, path, mode)
}

func upgradeRequireMode(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	if err := os.Chmod(path, mode); err != nil {
		t.Skipf("cannot set mode %v on this filesystem: %v", mode, err)
	}
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := hostActApplyBits(info); got != mode {
		t.Skipf("mode %v is not representable here: %v", mode, got)
	}
}

func upgradeStatOf(t *testing.T, info os.FileInfo) *unix.Stat_t {
	t.Helper()
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatal("no unix stat")
	}
	return &unix.Stat_t{Dev: st.Dev, Ino: st.Ino}
}

// upgradeShortenWait bounds the restart verification loop. The poll interval is
// a constant, so only the deadline can be shortened.
func upgradeShortenWait(t *testing.T) {
	t.Helper()
	previous := systemdUpgradeWait
	systemdUpgradeWait = 50 * time.Millisecond
	t.Cleanup(func() { systemdUpgradeWait = previous })
}

// upgradeRequireExchange skips rather than fails when the test filesystem cannot
// renameat2 exchange: the helper's swap needs it, and a container's overlay
// stack may not offer it.
func upgradeRequireExchange(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	for _, name := range []string{"a", "b"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	handle, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = handle.Close() }()
	if err := withFD(handle, func(fd int) error { return unix.Renameat2(fd, "a", fd, "b", unix.RENAME_EXCHANGE) }); err != nil {
		t.Skipf("this filesystem does not support renameat2(RENAME_EXCHANGE): %v", err)
	}
}

// upgradeRequireProcExe skips when /proc cannot name a process's executable: the
// strict MainPID assertions would otherwise pass for the wrong reason.
func upgradeRequireProcExe(t *testing.T) {
	t.Helper()
	var st unix.Stat_t
	if err := unix.Stat("/proc/self/exe", &st); err != nil {
		t.Skipf("/proc/self/exe is unreadable, so the strict executable check is unobservable: %v", err)
	}
}

// upgradeObservation is what the fake systemctl could see at one `show -p
// MainPID` call: the bytes live at the runtime path, whether the reported pid
// really executes those bytes, and whether the pre-upgrade inode is still held
// under the call's own exclusive name.
type upgradeObservation struct {
	PID          int
	Stdout       string
	RuntimeSHA   string
	ExeIsRuntime bool
	RetainsPrev  bool
}

// upgradeSystemctl is a recording ProbeSystemctl. It never runs a real
// systemctl: is-active, restart and show -p MainPID are scripted, and restart
// can start a real process on the runtime path so /proc/<pid>/exe resolves to
// the bytes that are actually live.
type upgradeSystemctl struct {
	t           *testing.T
	runtimePath string
	backupPath  string
	previousIno unix.Stat_t

	mu          sync.Mutex
	calls       []string
	active      string
	activeCode  int
	restartCode int
	mainPID     func() string
	observed    []upgradeObservation
}

func (s *upgradeSystemctl) Run(_ context.Context, args ...string) (string, int, error) {
	if len(args) == 0 {
		s.t.Fatal("systemctl invoked without a verb")
	}
	s.mu.Lock()
	s.calls = append(s.calls, strings.Join(args, " "))
	active, activeCode, restartCode := s.active, s.activeCode, s.restartCode
	s.mu.Unlock()
	switch args[0] {
	case "is-active":
		return active, activeCode, nil
	case "restart":
		return "", restartCode, nil
	case "show":
		return s.show(), 0, nil
	}
	s.t.Fatalf("unexpected systemctl verb %q", args[0])
	return "", 0, nil
}

func (s *upgradeSystemctl) show() string {
	out := s.mainPID()
	obs := upgradeObservation{Stdout: out, RuntimeSHA: upgradeSHAFile(s.t, s.runtimePath)}
	if pid, err := strconv.Atoi(strings.TrimSpace(out)); err == nil && pid > 0 {
		obs.PID = pid
		var exe, live unix.Stat_t
		if unix.Stat("/proc/"+strconv.Itoa(pid)+"/exe", &exe) == nil && unix.Stat(s.runtimePath, &live) == nil {
			obs.ExeIsRuntime = sameStat(exe, live)
		}
	}
	var retained unix.Stat_t
	if unix.Stat(s.backupPath, &retained) == nil {
		obs.RetainsPrev = sameStat(retained, s.previousIno)
	}
	s.mu.Lock()
	s.observed = append(s.observed, obs)
	s.mu.Unlock()
	return out
}

// spawnRuntime starts the bytes currently installed at the runtime path and
// reports that process's pid, the way systemd would after a successful restart.
func (s *upgradeSystemctl) spawnRuntime() string {
	cmd := exec.Command(s.runtimePath)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		s.t.Fatalf("fixture stdin: %v", err)
	}
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		s.t.Fatalf("cannot execute %s; the strict MainPID check needs an executable temp filesystem: %v", s.runtimePath, err)
	}
	s.t.Cleanup(func() {
		_ = stdin.Close()
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	})
	return strconv.Itoa(cmd.Process.Pid)
}

// useWrongMainPID reports the test process itself, which really exists and whose
// executable really is something else, so an observable mismatch is guaranteed.
func (s *upgradeSystemctl) useWrongMainPID() {
	s.mainPID = func() string { return strconv.Itoa(os.Getpid()) }
}

func (s *upgradeSystemctl) recordedCalls() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.calls)
}

func (s *upgradeSystemctl) observations() []upgradeObservation {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.observed)
}

func (s *upgradeSystemctl) requireNoRestart(t *testing.T) {
	t.Helper()
	for _, call := range s.recordedCalls() {
		if strings.HasPrefix(call, "restart ") {
			t.Fatalf("a refusal restarted the unit: %q", call)
		}
	}
}

// run performs one ApplySystemdUpgrade against this host.
func (h *upgradeHost) run(t *testing.T, payload io.Reader, confirm func(context.Context) bool) string {
	t.Helper()
	return ApplySystemdUpgrade(t.Context(), h.bin, h.opt, h.units, h.intent, h.helperPin, payload, h.systemctl, confirm)
}

// requireRuntime asserts the exact bytes, mode and link count at the runtime path.
func (h *upgradeHost) requireRuntime(t *testing.T, data []byte) {
	const perm os.FileMode = localStageBinPerm
	t.Helper()
	info, err := os.Lstat(h.runtimePath)
	if err != nil {
		t.Fatal(err)
	}
	if !info.Mode().IsRegular() || hostActApplyBits(info) != perm || hostActApplyNlink(t, info) != 1 {
		t.Fatalf("runtime path is %v mode %v nlink %d, want a single-link %v file",
			info.Mode(), hostActApplyBits(info), hostActApplyNlink(t, info), perm)
	}
	if got, want := upgradeSHAFile(t, h.runtimePath), upgradeSHABytes(data); got != want {
		t.Fatalf("runtime bytes are %s, want %s", got, want)
	}
}

// requireRuntimeInode returns the runtime path's inode so a test can prove the
// upgrade exchanged the file instead of rewriting it.
func (h *upgradeHost) runtimeInode(t *testing.T) unix.Stat_t {
	t.Helper()
	info, err := os.Lstat(h.runtimePath)
	if err != nil {
		t.Fatal(err)
	}
	return *upgradeStatOf(t, info)
}

// requireOutsideUntouched asserts nothing outside the artifact directory moved.
func (h *upgradeHost) requireOutsideUntouched(t *testing.T, want []upgradeEntry) {
	t.Helper()
	if got := upgradeSnapshotRoots(t, h.binRoot, h.unitRoot); !slices.Equal(got, want) {
		t.Fatalf("the borrowed bin/unit parents changed:\n got %+v\nwant %+v", got, want)
	}
}

// upgradeEntry is one observable file in a test tree.
type upgradeEntry struct {
	Path  string
	Mode  os.FileMode
	Nlink uint64
	SHA   string
}

// upgradeSnapshotRoots records one level of each root, including every file's
// mode, link count and bytes, so "nothing happened" is checkable.
func upgradeSnapshotRoots(t *testing.T, roots ...string) []upgradeEntry {
	t.Helper()
	var out []upgradeEntry
	for _, root := range roots {
		info, err := os.Lstat(root)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, upgradeEntry{Path: root, Mode: hostActApplyBits(info)})
		entries, err := os.ReadDir(root)
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			full := filepath.Join(root, entry.Name())
			info, err := os.Lstat(full)
			if err != nil {
				t.Fatal(err)
			}
			item := upgradeEntry{Path: full, Mode: hostActApplyBits(info)}
			if info.Mode().IsRegular() {
				item.Nlink = hostActApplyNlink(t, info)
				item.SHA = upgradeSHAFile(t, full)
			}
			out = append(out, item)
		}
	}
	return out
}

// TestSystemdUpgradeApplySwapsTargetInPlaceAndDiscardsPrevious is the whole
// contract in one call: the exchange puts the pinned target at the unchanged
// runtime path, the strict MainPID check sees that inode, and only after the
// hub's confirmation are the previous bytes removed.
func TestSystemdUpgradeApplySwapsTargetInPlaceAndDiscardsPrevious(t *testing.T) {
	upgradeRequireProcExe(t)
	h := newUpgradeHost(t, upgradeFixtureBinary(t, upgradeTestPreviousVersion), upgradeFixtureBinary(t, upgradeTestTargetVersion))
	outside := upgradeSnapshotRoots(t, h.binRoot, h.unitRoot)
	before := h.runtimeInode(t)
	confirmed := 0

	state := h.run(t, bytes.NewReader(h.target), func(context.Context) bool { confirmed++; return true })

	if state != ProbeUpgradeVerified {
		t.Fatalf("state %q, want %q", state, ProbeUpgradeVerified)
	}
	if confirmed != 1 {
		t.Fatalf("confirm called %d times, want exactly 1", confirmed)
	}
	h.requireRuntime(t, h.target)
	if after := h.runtimeInode(t); sameStat(before, after) {
		t.Fatal("the runtime path kept its inode, so the bytes were rewritten rather than exchanged")
	}
	hostActApplyRequireEntries(t, h.artifactDir, h.execName, domain.ProbeBinaryStageMarkerName)
	if _, err := os.Lstat(h.backupPath); !os.IsNotExist(err) {
		t.Fatalf("the previous bytes were not discarded: %v", err)
	}
	hostActApplyRequireEntries(t, h.optRoot, h.dirName)
	h.requireOutsideUntouched(t, outside)
	if got, want := upgradeSHAFile(t, filepath.Join(h.artifactDir, domain.ProbeBinaryStageMarkerName)), upgradeSHABytes(h.markerBytes); got != want {
		t.Fatalf("stage marker bytes are %s, want %s", got, want)
	}

	wantCalls := []string{
		"is-active " + h.unitName,
		"restart " + h.unitName,
		"is-active " + h.unitName,
		"show -p MainPID --value " + h.unitName,
	}
	if calls := h.systemctl.recordedCalls(); !slices.Equal(calls, wantCalls) {
		t.Fatalf("systemctl calls %q, want %q", calls, wantCalls)
	}
	observations := h.systemctl.observations()
	if len(observations) != 1 {
		t.Fatalf("%d MainPID observations, want 1", len(observations))
	}
	observed := observations[0]
	if observed.RuntimeSHA != h.targetPin.SHA256 {
		t.Fatalf("the restart saw %s, want the target %s", observed.RuntimeSHA, h.targetPin.SHA256)
	}
	if !observed.ExeIsRuntime {
		t.Fatal("the reported MainPID does not execute the live runtime path, so the strict check did not pass on its merits")
	}
	if !observed.RetainsPrev {
		t.Fatal("the pre-upgrade inode was not retained under the exclusive name across the restart")
	}
}

// TestSystemdUpgradeApplyRefusedConfirmationRestoresPreviousBytes exercises the
// rollback end to end: the exchange back onto the previous bytes, the restart
// onto them, and the removal of the target under the call's own name.
func TestSystemdUpgradeApplyRefusedConfirmationRestoresPreviousBytes(t *testing.T) {
	upgradeRequireProcExe(t)
	h := newUpgradeHost(t, upgradeFixtureBinary(t, upgradeTestPreviousVersion), upgradeFixtureBinary(t, upgradeTestTargetVersion))
	outside := upgradeSnapshotRoots(t, h.binRoot, h.unitRoot)
	confirmed := 0

	state := h.run(t, bytes.NewReader(h.target), func(context.Context) bool { confirmed++; return false })

	if state != ProbeUpgradeRolledBack {
		t.Fatalf("state %q, want %q", state, ProbeUpgradeRolledBack)
	}
	if confirmed != 1 {
		t.Fatalf("confirm called %d times, want exactly 1", confirmed)
	}
	h.requireRuntime(t, h.previous)
	hostActApplyRequireEntries(t, h.artifactDir, h.execName, domain.ProbeBinaryStageMarkerName)
	if _, err := os.Lstat(h.backupPath); !os.IsNotExist(err) {
		t.Fatalf("the rollback left its exclusive name behind: %v", err)
	}
	h.requireOutsideUntouched(t, outside)

	observations := h.systemctl.observations()
	if len(observations) != 2 {
		t.Fatalf("%d MainPID observations, want 2 (upgrade and rollback)", len(observations))
	}
	if observations[0].RuntimeSHA != h.targetPin.SHA256 {
		t.Fatalf("the upgrade restart saw %s, want the target", observations[0].RuntimeSHA)
	}
	if observations[1].RuntimeSHA != h.previousPin.SHA256 || !observations[1].ExeIsRuntime {
		t.Fatalf("the rollback restart did not verify the previous bytes: %+v", observations[1])
	}
	if got, want := len(h.systemctl.recordedCalls()), 7; got != want {
		t.Fatalf("%d systemctl calls, want %d: %q", got, want, h.systemctl.recordedCalls())
	}
}

// TestSystemdUpgradeApplyWrongMainPIDRefusesAndRestartsOntoPrevious is the
// strict-PID assertion. systemd reports a live pid that does not execute the
// target, so the upgrade restart must not count, the previous bytes must come
// back, and the same check must then pass on the rollback.
func TestSystemdUpgradeApplyWrongMainPIDRefusesAndRestartsOntoPrevious(t *testing.T) {
	upgradeRequireProcExe(t)
	h := newUpgradeHost(t, upgradeFixtureBinary(t, upgradeTestPreviousVersion), upgradeFixtureBinary(t, upgradeTestTargetVersion))
	// Only the first restart reports the wrong (but real) pid; the rollback
	// restart reports the bytes it really started, so a verified rollback proves
	// the refusal was caused by the pid mismatch and nothing else.
	calls := 0
	h.systemctl.mainPID = func() string {
		calls++
		if calls == 1 {
			return strconv.Itoa(os.Getpid())
		}
		return h.systemctl.spawnRuntime()
	}
	confirmed := 0

	state := h.run(t, bytes.NewReader(h.target), func(context.Context) bool { confirmed++; return true })

	if state != ProbeUpgradeRolledBack {
		t.Fatalf("state %q, want %q", state, ProbeUpgradeRolledBack)
	}
	if confirmed != 0 {
		t.Fatalf("confirm ran %d times although the upgrade restart never verified", confirmed)
	}
	h.requireRuntime(t, h.previous)
	hostActApplyRequireEntries(t, h.artifactDir, h.execName, domain.ProbeBinaryStageMarkerName)

	observations := h.systemctl.observations()
	if len(observations) != 2 {
		t.Fatalf("%d MainPID observations, want 2", len(observations))
	}
	refused := observations[0]
	if refused.ExeIsRuntime {
		t.Fatal("the strict check accepted a pid that does not execute the target")
	}
	if refused.PID != os.Getpid() {
		t.Fatalf("pid %d, want the scripted wrong pid %d", refused.PID, os.Getpid())
	}
	if refused.RuntimeSHA != h.targetPin.SHA256 {
		t.Fatalf("the refused restart saw %s, want the target %s", refused.RuntimeSHA, h.targetPin.SHA256)
	}
	if !observations[1].ExeIsRuntime || observations[1].RuntimeSHA != h.previousPin.SHA256 {
		t.Fatalf("the rollback restart did not verify the previous bytes: %+v", observations[1])
	}
	restarts := 0
	for _, call := range h.systemctl.recordedCalls() {
		if strings.HasPrefix(call, "restart ") {
			restarts++
		}
	}
	if restarts != 2 {
		t.Fatalf("%d restarts, want the upgrade and the rollback", restarts)
	}
}

// A Type=simple launcher can be active before exec. Only a later observation
// of the target inode, never the launcher, permits confirmation.
func TestSystemdUpgradeApplyWaitsForExec(t *testing.T) {
	upgradeRequireProcExe(t)
	h := newUpgradeHost(t, upgradeFixtureBinary(t, upgradeTestPreviousVersion), upgradeFixtureBinary(t, upgradeTestTargetVersion))
	systemdUpgradeWait = 3 * time.Second // restored by the fixture
	calls := 0
	h.systemctl.mainPID = func() string {
		calls++
		if calls == 1 {
			return strconv.Itoa(os.Getpid())
		}
		return h.systemctl.spawnRuntime()
	}
	state := h.run(t, bytes.NewReader(h.target), func(context.Context) bool {
		if calls < 2 {
			t.Fatal("confirmed the launcher")
		}
		return true
	})
	if state != ProbeUpgradeVerified || calls < 2 {
		t.Fatalf("got %s after %d observations", state, calls)
	}
}

// An active label without a usable executable identity is not a verified rollback.
func TestSystemdUpgradeApplyUnverifiableMainPIDStaysUnknown(t *testing.T) {
	previous := upgradeFixtureBinary(t, upgradeTestPreviousVersion)
	target := upgradeFixtureBinary(t, upgradeTestTargetVersion)
	for name, stdout := range map[string]string{
		"zero pid": "0\n",
		"no pid":   "\n",
		"garbage":  strings.Repeat("9", systemdUpgradeMainPIDMax+8) + "\n",
	} {
		t.Run(name, func(t *testing.T) {
			h := newUpgradeHost(t, previous, target)
			h.systemctl.mainPID = func() string { return stdout }
			state := h.run(t, bytes.NewReader(h.target), func(context.Context) bool { t.Fatal("unverified process reached confirmation"); return false })
			if state != ProbeUpgradeUnknown {
				t.Fatalf("state %q, want unknown", state)
			}
			h.requireRuntime(t, h.previous)
		})
	}
}

// TestSystemdUpgradeApplyUnverifiableRollbackRetainsTarget proves an
// unverifiable rollback is reported as unknown and leaves the target bytes under
// the call's exclusive name rather than deleting them on a guess.
func TestSystemdUpgradeApplyUnverifiableRollbackRetainsTarget(t *testing.T) {
	upgradeRequireProcExe(t)
	h := newUpgradeHost(t, upgradeFixtureBinary(t, upgradeTestPreviousVersion), upgradeFixtureBinary(t, upgradeTestTargetVersion))
	h.systemctl.useWrongMainPID()
	confirmed := 0

	state := h.run(t, bytes.NewReader(h.target), func(context.Context) bool { confirmed++; return true })

	if state != ProbeUpgradeUnknown {
		t.Fatalf("state %q, want %q", state, ProbeUpgradeUnknown)
	}
	if confirmed != 0 {
		t.Fatalf("confirm ran %d times although the restart never verified", confirmed)
	}
	// The exchange back still happened, so the previous bytes are live; the
	// target is retained, not discarded.
	h.requireRuntime(t, h.previous)
	hostActApplyRequireEntries(t, h.artifactDir, h.execName, h.execName+systemdUpgradeSuffix, domain.ProbeBinaryStageMarkerName)
	if got, want := upgradeSHAFile(t, h.backupPath), upgradeSHABytes(h.target); got != want {
		t.Fatalf("the retained bytes are %s, want the target %s", got, want)
	}
	if _, err := os.Lstat(h.backupPath); err != nil {
		t.Fatalf("the retained exclusive name is missing: %v", err)
	}
	observations := h.systemctl.observations()
	if len(observations) < 2 {
		t.Fatalf("%d MainPID observations, want at least 2", len(observations))
	}
	for _, observation := range observations {
		if observation.ExeIsRuntime {
			t.Fatalf("a wrong pid was accepted as the running release: %+v", observation)
		}
	}
}

// TestSystemdUpgradeApplyRefusesBeforeAnyEffect pins the boundary: every refusal
// leaves the runtime bytes, the layout and the unit exactly as they were and
// never restarts anything.
func TestSystemdUpgradeApplyRefusesBeforeAnyEffect(t *testing.T) {
	previous := upgradeFixtureBinary(t, upgradeTestPreviousVersion)
	target := upgradeFixtureBinary(t, upgradeTestTargetVersion)
	notELF := bytes.Repeat([]byte("not an ELF at all\n"), 512)

	cases := map[string]struct {
		mutate  func(t *testing.T, h *upgradeHost)
		payload func(h *upgradeHost) []byte
	}{
		"the unit is not active": {
			mutate: func(t *testing.T, h *upgradeHost) { h.systemctl.active, h.systemctl.activeCode = "inactive\n", 3 },
		},
		"the payload is one byte short": {
			payload: func(h *upgradeHost) []byte { return h.target[:len(h.target)-1] },
		},
		"the payload has one byte too many": {
			payload: func(h *upgradeHost) []byte { return append(slices.Clone(h.target), 'x') },
		},
		"the payload is the right size but not a release ELF": {
			mutate: func(t *testing.T, h *upgradeHost) { h.intent.Target = upgradePin(notELF, upgradeTestTargetVersion) },
			payload: func(*upgradeHost) []byte {
				return notELF
			},
		},
		"the installed bytes are not the recorded previous pin": {
			mutate: func(t *testing.T, h *upgradeHost) {
				tampered := slices.Clone(h.previous)
				tampered[len(tampered)-1] ^= 0xff
				// Replace the fixture, not its read-only contents. The new file
				// must still have the exact release mode to isolate digest drift.
				if err := os.Remove(h.runtimePath); err != nil {
					t.Fatal(err)
				}
				upgradeWriteFile(t, h.runtimePath, tampered, localStageBinPerm)
			},
		},
		"the helper bytes are not the pinned helper": {
			mutate: func(t *testing.T, h *upgradeHost) {
				upgradeWriteFile(t, h.helperPath, []byte("a different helper\n"), systemdUpgradeHelperPerm)
			},
		},
		"the artifact directory holds a foreign entry": {
			mutate: func(t *testing.T, h *upgradeHost) {
				upgradeWriteFile(t, filepath.Join(h.artifactDir, "operator-note"), []byte("handwritten\n"), 0o600)
			},
		},
		"the borrowed bin parent is group writable": {
			mutate: func(t *testing.T, h *upgradeHost) { upgradeRequireMode(t, h.binRoot, 0o775) },
		},
	}
	names := make([]string, 0, len(cases))
	for name := range cases {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			h := newUpgradeHost(t, previous, target)
			testCase := cases[name]
			if testCase.mutate != nil {
				testCase.mutate(t, h)
			}
			payload := target
			if testCase.payload != nil {
				payload = testCase.payload(h)
			}
			before := upgradeSnapshotRoots(t, h.binRoot, h.optRoot, h.unitRoot)
			confirmed := 0

			state := h.run(t, bytes.NewReader(payload), func(context.Context) bool { confirmed++; return true })

			if state != ProbeUpgradeNotStarted {
				t.Fatalf("state %q, want %q", state, ProbeUpgradeNotStarted)
			}
			if confirmed != 0 {
				t.Fatalf("confirm ran %d times", confirmed)
			}
			h.systemctl.requireNoRestart(t)
			if got := upgradeSnapshotRoots(t, h.binRoot, h.optRoot, h.unitRoot); !slices.Equal(got, before) {
				t.Fatalf("a refusal changed the tree:\n got %+v\nwant %+v", got, before)
			}
			if _, err := os.Lstat(h.backupPath); !os.IsNotExist(err) {
				t.Fatalf("a refused payload left its exclusive name behind: %v", err)
			}
			if got := h.systemctl.observations(); len(got) != 0 {
				t.Fatalf("a refusal consulted MainPID: %+v", got)
			}
		})
	}
}

var _ ProbeSystemctl = (*upgradeSystemctl)(nil)
