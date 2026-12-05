//go:build linux

package provisioning

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

// The four outcomes ApplySystemdUpgrade reports. They describe what this
// helper observed on the host, never what the hub should record: only the
// hub's own new authenticated session may turn verified into a committed
// upgrade, and only the hub may decide that unknown needs an operator.
const (
	// ProbeUpgradeVerified means the target bytes are live at the unchanged
	// runtime path, systemd restarted the unit onto them and the hub confirmed
	// a new authenticated session before the previous bytes were discarded.
	ProbeUpgradeVerified = "verified"
	// ProbeUpgradeRolledBack means the previous bytes are live again at the
	// same path, the unit was restarted onto them and this call's own name was
	// removed, so the layout is exactly what it was before the call.
	ProbeUpgradeRolledBack = "rolled_back"
	// ProbeUpgradeNotStarted means no effect happened: every refusal and every
	// failed payload check leaves the runtime, the unit and the layout as they
	// were.
	ProbeUpgradeNotStarted = "not_started"
	// ProbeUpgradeUnknown means the runtime or the layout may have changed and
	// neither outcome could be established. Recovery is operator work: a retry
	// must not assume the previous bytes are installed.
	ProbeUpgradeUnknown = "unknown"
)

const (
	// systemdUpgradeHelperName is the only helper name a systemd install owns
	// beneath the borrowed /usr/local/bin descriptor.
	systemdUpgradeHelperName = "phoenix-probe-admin"
	systemdUpgradeHelperPerm = 0o755
	// systemdUpgradeSuffix names the upgrade's exclusive same-directory inode
	// holder. It exists only for the duration of one call: it holds the
	// previous bytes between the exchange and the confirmed discard, or the
	// target bytes between a rollback exchange and their removal. A crash
	// deliberately leaves it, and cleanup then refuses rather than guess.
	systemdUpgradeSuffix     = ".phoenix-upgrade-v1"
	systemdUpgradePoll       = 500 * time.Millisecond
	systemdUpgradeMainPIDMax = 32
	// systemdUpgradeRollbackBound bounds restoration. It is deliberately
	// independent of the caller's deadline: the last known-good bytes must come
	// back even when the originating request has already died.
	systemdUpgradeRollbackBound = 2 * time.Minute
)

// systemdUpgradeWait bounds how long a restart may take to report active with
// the expected runtime inode. It is a variable only so a test can shorten it;
// nothing else assigns it.
var systemdUpgradeWait = 20 * time.Second

// systemdUpgradeLayout is every name and byte contract one upgrade touches.
// execName is derived from the ORIGINAL install identity, never from the
// previous pin: the unit's ExecStart line and cleanup both address the runtime
// by that name, so it must survive every upgrade unchanged.
type systemdUpgradeLayout struct {
	dirName      string // artifact directory beneath the borrowed /opt
	execName     string // original identity release file, stable across upgrades
	backupName   string // exclusive same-directory name for the exchanged inode
	unitName     string // unit file beneath the borrowed /etc/systemd/system
	unit         []byte // exact ProbeSystemdUnit bytes, never rewritten
	marker       []byte // exact original stage marker bytes
	markerSHA256 string
}

// systemdUpgradeStageResult distinguishes "nothing happened" from "something
// may have happened" once this call has created its own name.
type systemdUpgradeStageResult int

const (
	systemdUpgradeStaged systemdUpgradeStageResult = iota
	systemdUpgradeStageRefused
	systemdUpgradeStageUnresolved
)

// ApplySystemdUpgrade replaces the runtime bytes of one recorded systemd probe
// with a pinned newer release, in place and at the unchanged runtime path.
//
// It borrows three protected parents - bin (the host's /usr/local/bin), opt
// (the host's /opt) and units (the host's /etc/systemd/system) - and never
// takes a path from a caller. Before any effect it requires the exact helper
// bytes, the original stage marker, the unchanged unit and the recorded
// previous release bytes, and it refuses an unknown entry, a link, a foreign
// owner or mode, a layout that is not exactly one install's, and a unit that is
// not running now.
//
// The swap is one renameat2(RENAME_EXCHANGE) inside the artifact directory, so
// the runtime path never exists without its bytes and the previous inode is
// retained under this call's own exclusive name, on the same filesystem. The
// unit file, the data directory and every credential are never written.
//
// After the swap it restarts the unit with fixed systemctl invocations,
// verifies is-active and, when systemd and /proc can answer, that the unit's
// MainPID actually executes the new inode. The previous bytes are discarded
// only after confirm reports that the hub verified a new authenticated
// session. A failed restart, an unverifiable inode or a refused confirmation
// restores the previous bytes and verifies the rollback; a rollback that cannot
// be verified reports unknown and leaves the retained bytes in place.
//
// When payload is read it must hold exactly Target.Size bytes with the pin's
// SHA-256 and the release ELF contract; a payload that does not is a refusal
// and nothing is left behind.
func ApplySystemdUpgrade(ctx context.Context, bin, opt, units *os.File, i domain.ProbeUpgradeIntent, helper domain.ProbeBinaryPin,
	payload io.Reader, systemctl ProbeSystemctl, confirm func(context.Context) bool,
) string {
	if imageSnapshotNil(ctx) || bin == nil || opt == nil || units == nil || imageSnapshotNil(payload) ||
		imageSnapshotNil(systemctl) || imageSnapshotNil(confirm) || !i.Valid() || !helper.Valid() {
		return ProbeUpgradeNotStarted
	}
	layout, ok := systemdUpgradeLayoutFor(i)
	if !ok {
		return ProbeUpgradeNotStarted
	}
	for _, parent := range []*os.File{bin, opt, units} {
		if !systemdUpgradeProtectedParent(parent) {
			return ProbeUpgradeNotStarted
		}
	}
	if ctx.Err() != nil {
		return ProbeUpgradeNotStarted
	}

	// Phase 1: refuse unless the host is exactly the recorded install. Nothing
	// in this phase changes a byte.
	if !systemdUpgradeHelperMatches(bin, helper) {
		return ProbeUpgradeNotStarted
	}
	dir, ok := systemdUpgradeOpenArtifact(opt, layout.dirName)
	if !ok {
		return ProbeUpgradeNotStarted
	}
	defer func() { _ = dir.Close() }()
	previous, ok := systemdUpgradeArtifactMatches(dir, layout, i.Previous)
	if !ok {
		return ProbeUpgradeNotStarted
	}
	if !hostActionUnitMatches(units, layout.unitName, layout.unit) {
		return ProbeUpgradeNotStarted
	}
	// The unit must be running the previous bytes now: this replaces a live
	// probe's runtime and never starts an installed but stopped probe.
	if state, code, err := systemctl.Run(ctx, "is-active", layout.unitName); err != nil || code != 0 || state != "active\n" {
		return ProbeUpgradeNotStarted
	}
	if ctx.Err() != nil {
		return ProbeUpgradeNotStarted
	}
	target, staged := systemdUpgradeStage(ctx, dir, layout, i.Target, payload)
	switch staged {
	case systemdUpgradeStaged:
	case systemdUpgradeStageRefused:
		return ProbeUpgradeNotStarted
	default:
		return ProbeUpgradeUnknown
	}

	// Refuse drift during a long transfer. Never exchange an unrecognized inode.
	if !systemdUpgradeHolds(dir, layout.execName, previous) || !systemdUpgradeHolds(dir, layout.backupName, target) || !hostActionUnitMatches(units, layout.unitName, layout.unit) {
		return ProbeUpgradeUnknown
	}
	// Phase 2: every step from here may change the host.
	if err := systemdUpgradeExchange(dir, layout.execName, layout.backupName); err != nil {
		// renameat2 is all-or-nothing, so the runtime path is untouched; only
		// this call's own name has to go again.
		if systemdUpgradeRemove(dir, layout.backupName, target) {
			return ProbeUpgradeNotStarted
		}
		return ProbeUpgradeUnknown
	}
	if !systemdUpgradeSyncDir(dir) ||
		!systemdUpgradeHolds(dir, layout.execName, target) ||
		!systemdUpgradeHolds(dir, layout.backupName, previous) {
		return systemdUpgradeRollbackOutcome(ctx, dir, layout, systemctl, previous, target)
	}
	if !systemdUpgradeRestart(ctx, systemctl, layout, target) {
		return systemdUpgradeRollbackOutcome(ctx, dir, layout, systemctl, previous, target)
	}
	// A restart exit code is not evidence. The previous bytes stay on the host
	// until the hub reports its own new authenticated session.
	if !confirm(ctx) {
		return systemdUpgradeRollbackOutcome(ctx, dir, layout, systemctl, previous, target)
	}
	if !systemdUpgradeRemove(dir, layout.backupName, previous) || !systemdUpgradeSyncDir(dir) {
		return ProbeUpgradeUnknown
	}
	return ProbeUpgradeVerified
}

// systemdUpgradeLayoutFor derives the whole layout from the intent. The
// runtime path and the marker come from the ORIGINAL stage identity, the unit
// bytes from the same identity, and only the pinned bytes change.
func systemdUpgradeLayoutFor(i domain.ProbeUpgradeIntent) (systemdUpgradeLayout, bool) {
	unit := []byte(domain.ProbeSystemdUnit(i.Stage.Identity))
	marker := []byte(i.Stage.Marker())
	_, service, ok := domain.ProbeInstallLayout(i.Stage.Identity)
	if !ok || len(unit) == 0 || len(marker) == 0 {
		return systemdUpgradeLayout{}, false
	}
	dirName := path.Base(i.Stage.Directory())
	execName := i.Stage.Identity.Binary.ReleaseName()
	backupName := execName + systemdUpgradeSuffix
	unitName := service.Reference
	if !singleComponent(dirName) || !singleComponent(execName) || !singleComponent(backupName) || !singleComponent(unitName) ||
		execName == domain.ProbeBinaryStageMarkerName || backupName == domain.ProbeBinaryStageMarkerName ||
		dirName == execName || dirName == backupName {
		return systemdUpgradeLayout{}, false
	}
	sum := sha256.Sum256(marker)
	return systemdUpgradeLayout{
		dirName:      dirName,
		execName:     execName,
		backupName:   backupName,
		unitName:     unitName,
		unit:         unit,
		marker:       marker,
		markerSHA256: hex.EncodeToString(sum[:]),
	}, true
}

// systemdUpgradeProtectedParent accepts only a borrowed protected parent: a
// real directory (never a link), owned by the effective uid, with no group or
// other write bit.
func systemdUpgradeProtectedParent(parent *os.File) bool {
	st, err := fstatFile(parent)
	return err == nil && st.Mode&unix.S_IFMT == unix.S_IFDIR && int(st.Uid) == os.Geteuid() && st.Mode&0o022 == 0
}

// systemdUpgradeHelperMatches requires bin/phoenix-probe-admin to be exactly
// the hub's pinned helper: a single-link regular file owned by the effective
// uid with mode 0755, the pin's size and the pin's SHA-256.
func systemdUpgradeHelperMatches(bin *os.File, helper domain.ProbeBinaryPin) bool {
	_, ok := systemdUpgradePinned(bin, systemdUpgradeHelperName, systemdUpgradeHelperPerm, helper.Size, helper.SHA256)
	return ok
}

// systemdUpgradeOpenArtifact opens opt/name, which must be the install's own
// artifact directory: a real directory, owned by the effective uid, with the
// staging writer's exact 0700 mode, and the object that was classified.
func systemdUpgradeOpenArtifact(opt *os.File, name string) (*os.File, bool) {
	var named unix.Stat_t
	if err := fstatAt(opt, name, &named); err != nil {
		return nil, false
	}
	if named.Mode&unix.S_IFMT != unix.S_IFDIR || int(named.Uid) != os.Geteuid() || named.Mode&0o7777 != localStageDirPerm {
		return nil, false
	}
	dir, err := openAt(opt, name, localStageDirFlags, 0)
	if err != nil {
		return nil, false
	}
	opened, err := fstatFile(dir)
	if err != nil || !sameStat(opened, named) {
		_ = dir.Close()
		return nil, false
	}
	return dir, true
}

// systemdUpgradeArtifactMatches requires the directory to hold exactly the
// original stage marker and the recorded previous release, each a regular
// single-link file owned by the effective uid with its final mode, and no
// other entry. It returns the runtime's inode, which is what a rollback has to
// find back at the runtime name.
func systemdUpgradeArtifactMatches(dir *os.File, layout systemdUpgradeLayout, previous domain.ProbeBinaryPin) (unix.Stat_t, bool) {
	if _, err := dir.Seek(0, io.SeekStart); err != nil {
		return unix.Stat_t{}, false
	}
	names, err := dir.Readdirnames(3)
	if err != nil && !errors.Is(err, io.EOF) {
		return unix.Stat_t{}, false
	}
	if len(names) != 2 {
		return unix.Stat_t{}, false
	}
	for _, name := range names {
		if name != layout.execName && name != domain.ProbeBinaryStageMarkerName {
			return unix.Stat_t{}, false
		}
	}
	if _, ok := systemdUpgradePinned(dir, domain.ProbeBinaryStageMarkerName, localStageMarkPerm, int64(len(layout.marker)), layout.markerSHA256); !ok {
		return unix.Stat_t{}, false
	}
	return systemdUpgradePinned(dir, layout.execName, localStageBinPerm, previous.Size, previous.SHA256)
}

// systemdUpgradePinned opens dir/name without following a link and requires a
// regular single-link file owned by the effective uid with exactly perm, size
// and SHA-256. It returns the inode it verified.
func systemdUpgradePinned(dir *os.File, name string, perm uint32, size int64, sum string) (unix.Stat_t, bool) {
	file, err := openAt(dir, name, localStageReadFlags, 0)
	if err != nil {
		return unix.Stat_t{}, false
	}
	defer func() { _ = file.Close() }()
	st, err := fstatFile(file)
	if err != nil || !regularExact(st, perm, size) || int(st.Uid) != os.Geteuid() {
		return unix.Stat_t{}, false
	}
	hash := sha256.New()
	if n, err := io.Copy(hash, io.LimitReader(file, size+1)); err != nil || n != size {
		return unix.Stat_t{}, false
	}
	if hex.EncodeToString(hash.Sum(nil)) != sum {
		return unix.Stat_t{}, false
	}
	return st, true
}

// systemdUpgradeStage creates this call's exclusive same-directory name,
// streams exactly the target bytes into it, checks size, SHA-256 and the
// release ELF contract, sets the runtime mode, syncs it and reads it back. A
// failure removes the name again, so only a staged target survives.
func systemdUpgradeStage(ctx context.Context, dir *os.File, layout systemdUpgradeLayout, target domain.ProbeBinaryPin, payload io.Reader) (unix.Stat_t, systemdUpgradeStageResult) {
	file, err := openAt(dir, layout.backupName, localStageWriteFlags, localStageCreatePerm)
	if err != nil {
		// An existing name is not this call's: only an operator may decide what
		// a crashed attempt left behind.
		return unix.Stat_t{}, systemdUpgradeStageRefused
	}
	created, statErr := fstatFile(file)
	writeErr := statErr
	if writeErr == nil && !freshRegular(created) {
		writeErr = errLocalStageInternal
	}
	if writeErr == nil {
		writeErr = systemdUpgradeCopy(ctx, file, payload, target.Size)
	}
	if writeErr == nil {
		if st, err := fstatFile(file); err != nil || st.Size != target.Size {
			writeErr = errLocalStageInternal
		} else {
			created = st
		}
	}
	if writeErr == nil {
		writeErr = fchmod(file, localStageBinPerm)
	}
	if writeErr == nil {
		writeErr = withFD(file, func(fd int) error { return unix.Fsync(fd) })
	}
	if closeErr := file.Close(); writeErr == nil {
		writeErr = closeErr
	}
	if writeErr != nil {
		return systemdUpgradeStageFailed(dir, layout.backupName, created)
	}
	st, ok := systemdUpgradePinned(dir, layout.backupName, localStageBinPerm, target.Size, target.SHA256)
	if !ok {
		return systemdUpgradeStageFailed(dir, layout.backupName, created)
	}
	if !systemdUpgradeReleaseELF(ctx, dir, layout.backupName, target) {
		return systemdUpgradeStageFailed(dir, layout.backupName, st)
	}
	return st, systemdUpgradeStaged
}

// systemdUpgradeStageFailed removes the name this call created. A name it
// cannot remove is unresolved: the runtime is untouched, but the layout is no
// longer the one install's layout, and cleanup would refuse it.
func systemdUpgradeStageFailed(dir *os.File, name string, created unix.Stat_t) (unix.Stat_t, systemdUpgradeStageResult) {
	if systemdUpgradeRemove(dir, name, created) {
		return unix.Stat_t{}, systemdUpgradeStageRefused
	}
	return unix.Stat_t{}, systemdUpgradeStageUnresolved
}

// systemdUpgradeReleaseELF re-reads the staged bytes and requires the pinned
// release ELF contract: a static CGO-free Linux binary of the probe command
// for the pin's architecture.
func systemdUpgradeReleaseELF(ctx context.Context, dir *os.File, name string, target domain.ProbeBinaryPin) bool {
	file, err := openAt(dir, name, localStageReadFlags, 0)
	if err != nil {
		return false
	}
	defer func() { _ = file.Close() }()
	return validProbeBinary(ctx, file, target)
}

// systemdUpgradeCopy streams exactly size bytes and then confirms EOF, so a
// short payload, an oversized one and a stalled one are all refusals.
func systemdUpgradeCopy(ctx context.Context, dst *os.File, src io.Reader, size int64) error {
	buf := make([]byte, systemdUpgradeCopyBuf)
	var written int64
	empty := 0
	for written < size {
		if err := ctx.Err(); err != nil {
			return err
		}
		want := size - written
		if want > int64(len(buf)) {
			want = int64(len(buf))
		}
		n, err := src.Read(buf[:want])
		if n < 0 || int64(n) > want {
			return errLocalStageInternal
		}
		if n == 0 && err == nil {
			if empty++; empty >= 100 {
				return io.ErrNoProgress
			}
			continue
		}
		empty = 0
		if n > 0 {
			if werr := systemdUpgradeWriteFull(dst, buf[:n]); werr != nil {
				return werr
			}
			written += int64(n)
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return err
		}
	}
	if written != size {
		return errLocalStageInternal
	}
	var extra [1]byte
	for range 100 {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, err := src.Read(extra[:])
		if n != 0 || (err != nil && !errors.Is(err, io.EOF)) {
			return errLocalStageInternal
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
	}
	return io.ErrNoProgress
}

// systemdUpgradeWriteFull writes all of p or fails.
func systemdUpgradeWriteFull(f *os.File, p []byte) error {
	for len(p) > 0 {
		n, err := f.Write(p)
		if n < 0 || n > len(p) {
			return errLocalStageInternal
		}
		p = p[n:]
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
	}
	return nil
}

// systemdUpgradeExchange atomically swaps two names in one directory with
// renameat2(RENAME_EXCHANGE). Both names are therefore always present and the
// runtime path never exists without its bytes; the previous inode ends up
// under this call's own name on the same filesystem.
func systemdUpgradeExchange(dir *os.File, first, second string) error {
	if !singleComponent(first) || !singleComponent(second) || first == second {
		return errLocalStageInternal
	}
	return withFD(dir, func(fd int) error {
		return unix.Renameat2(fd, first, fd, second, unix.RENAME_EXCHANGE)
	})
}

// systemdUpgradeHolds reports whether dir/name is still the inode want.
func systemdUpgradeHolds(dir *os.File, name string, want unix.Stat_t) bool {
	var named unix.Stat_t
	if err := fstatAt(dir, name, &named); err != nil {
		return false
	}
	return sameStat(named, want)
}

// systemdUpgradeSyncDir persists the directory's names and reports whether it
// could.
func systemdUpgradeSyncDir(dir *os.File) bool {
	return withFD(dir, func(fd int) error { return unix.Fsync(fd) }) == nil
}

// systemdUpgradeRemove deletes this call's own name and nothing else. It
// refuses an entry that is not a single-link regular file owned by the
// effective uid, and it deletes nothing when want names a different inode. A
// zero want means the inode could not be read back and the name is only known
// because this call created it exclusively.
func systemdUpgradeRemove(dir *os.File, name string, want unix.Stat_t) bool {
	if !singleComponent(name) {
		return false
	}
	var named unix.Stat_t
	if err := fstatAt(dir, name, &named); err != nil {
		return errors.Is(err, unix.ENOENT)
	}
	if named.Mode&unix.S_IFMT != unix.S_IFREG || named.Nlink != 1 || int(named.Uid) != os.Geteuid() {
		return false
	}
	if (want.Dev != 0 || want.Ino != 0) && !sameStat(named, want) {
		return false
	}
	return withFD(dir, func(fd int) error { return unix.Unlinkat(fd, name, 0) }) == nil
}

// systemdUpgradeRestart restarts the unit and verifies it reports active with
// want as its running executable. It is the only place the fixed restart,
// is-active and MainPID invocations happen.
func systemdUpgradeRestart(ctx context.Context, systemctl ProbeSystemctl, layout systemdUpgradeLayout, want unix.Stat_t) bool {
	if _, code, err := systemctl.Run(ctx, "restart", layout.unitName); err != nil || code != 0 {
		return false
	}
	deadline := time.Now().Add(systemdUpgradeWait)
	for {
		state, code, err := systemctl.Run(ctx, "is-active", layout.unitName)
		if err == nil && code == 0 && state == "active\n" {
			// Never declare rollback/switch from an active label alone.
			if ok, observed := systemdUpgradeMainPID(ctx, systemctl, layout.unitName, want); observed {
				// A known foreign executable is a mismatch, not startup latency.
				return ok
			}
		}
		if ctx.Err() != nil || !time.Now().Before(deadline) {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(systemdUpgradePoll):
		}
	}
}

// systemdUpgradeMainPID asks systemd for the unit's MainPID and compares that
// process's actual executable inode with want. It answers observed=false when
// systemd reports no usable pid or /proc cannot be read, so a restart is never
// failed on something this helper could not see.
func systemdUpgradeMainPID(ctx context.Context, systemctl ProbeSystemctl, unitName string, want unix.Stat_t) (ok, observed bool) {
	out, code, err := systemctl.Run(ctx, "show", "-p", "MainPID", "--value", unitName)
	if err != nil || code != 0 || len(out) > systemdUpgradeMainPIDMax {
		return false, false
	}
	pid, err := strconv.Atoi(strings.TrimSpace(out))
	if err != nil || pid <= 0 {
		return false, false
	}
	var st unix.Stat_t
	if err := unix.Stat("/proc/"+strconv.Itoa(pid)+"/exe", &st); err != nil {
		return false, false
	}
	return sameStat(st, want), true
}

// systemdUpgradeRollbackOutcome restores the previous bytes and reports what it
// could establish.
func systemdUpgradeRollbackOutcome(ctx context.Context, dir *os.File, layout systemdUpgradeLayout, systemctl ProbeSystemctl, previous, target unix.Stat_t) string {
	if systemdUpgradeRollback(ctx, dir, layout, systemctl, previous, target) {
		return ProbeUpgradeRolledBack
	}
	return ProbeUpgradeUnknown
}

// systemdUpgradeRollback exchanges the previous bytes back to the runtime
// name, restarts the unit onto them and removes this call's own name only once
// the rollback is verified. It ignores the caller's cancelation: the last
// known-good bytes have to come back even when the request has died.
func systemdUpgradeRollback(ctx context.Context, dir *os.File, layout systemdUpgradeLayout, systemctl ProbeSystemctl, previous, target unix.Stat_t) bool {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), systemdUpgradeRollbackBound)
	defer cancel()
	if !systemdUpgradeHolds(dir, layout.execName, target) || !systemdUpgradeHolds(dir, layout.backupName, previous) {
		return false
	}
	if err := systemdUpgradeExchange(dir, layout.execName, layout.backupName); err != nil {
		return false
	}
	if !systemdUpgradeSyncDir(dir) || !systemdUpgradeHolds(dir, layout.execName, previous) {
		return false
	}
	if !systemdUpgradeRestart(rctx, systemctl, layout, previous) {
		return false
	}
	// The target bytes are under this call's own name now; removing that name
	// restores the exact pre-upgrade layout.
	return systemdUpgradeRemove(dir, layout.backupName, target) && systemdUpgradeSyncDir(dir)
}
