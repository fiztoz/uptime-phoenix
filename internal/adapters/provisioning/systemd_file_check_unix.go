//go:build linux || darwin

package provisioning

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path"

	"golang.org/x/sys/unix"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

// InspectSystemdFiles compares only the fixed helper, identity-derived unit,
// artifact and marker beneath borrowed protected parent descriptors. It never
// traverses a link, opens probe data, invokes systemctl, or writes a byte.
func InspectSystemdFiles(ctx context.Context, bin, opt, units *os.File, i domain.ProbeBinaryStageIntent, helperSize int64, helperSum string) (domain.ProbeSystemdFiles, error) {
	return InspectSystemdRevision(ctx, bin, opt, units, i, helperSize, helperSum, i.Identity.Binary.Size, i.Identity.Binary.SHA256)
}

// InspectSystemdRevision retains the original path, marker and unit while comparing verified revision bytes.
func InspectSystemdRevision(ctx context.Context, bin, opt, units *os.File, i domain.ProbeBinaryStageIntent, helperSize int64, helperSum string, runtimeSize int64, runtimeSum string) (domain.ProbeSystemdFiles, error) {
	var f domain.ProbeSystemdFiles
	if !i.Valid() || helperSize < 1 || helperSize > domain.MaxProbeBinarySize || len(helperSum) != 64 {
		return f, domain.ErrProbeSSHInput
	}
	var err error
	if f.Helper, err = checkPinnedFile(ctx, bin, "phoenix-probe-admin", 0o755, helperSize, helperSum); err != nil {
		return f, err
	}
	unit := domain.ProbeSystemdUnit(i.Identity)
	hash := sha256.Sum256([]byte(unit))
	base := path.Base(i.Directory())
	if f.Unit, err = checkPinnedFile(ctx, units, base+".service", hostActionUnitFilePerm, int64(len(unit)), hex.EncodeToString(hash[:])); err != nil {
		return f, err
	}
	dir, st, err := cleanupOpenOwnedDir(opt, base)
	switch {
	case errors.Is(err, domain.ErrProbeBinaryStageWriteConflict):
		f.Runtime, f.Marker = domain.ProbeFileMismatch, domain.ProbeFileMismatch
	case err != nil:
		return f, err
	case dir == nil:
		f.Runtime, f.Marker = domain.ProbeFileMissing, domain.ProbeFileMissing
	default:
		defer func() { _ = dir.Close() }()
		if !dirMode(st, true) {
			f.Runtime, f.Marker = domain.ProbeFileMismatch, domain.ProbeFileMismatch
			break
		}
		p := i.Identity.Binary
		if f.Runtime, err = checkPinnedFile(ctx, dir, p.ReleaseName(), localStageBinPerm, runtimeSize, runtimeSum); err != nil {
			return f, err
		}
		f.Marker, err = checkPinnedFile(ctx, dir, domain.ProbeBinaryStageMarkerName, localStageMarkPerm, int64(len(i.Marker())), i.MarkerSHA256())
	}
	return f, err
}

func checkPinnedFile(ctx context.Context, parent *os.File, name string, mode uint32, size int64, sum string) (string, error) {
	var st unix.Stat_t
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := fstatAt(parent, name, &st); err != nil {
		if errors.Is(err, unix.ENOENT) {
			return domain.ProbeFileMissing, nil
		}
		return "", err
	}
	if !regularExact(st, mode, size) || int(st.Uid) != os.Geteuid() {
		return domain.ProbeFileMismatch, nil
	}
	f, err := openAt(parent, name, localStageReadFlags, 0)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	opened, err := fstatFile(f)
	if err != nil {
		return "", err
	}
	if !sameStat(opened, st) || !regularExact(opened, mode, size) || opened.Uid != st.Uid {
		return "", domain.ErrProbeBinaryStageInspection
	}
	got, err := hashFile(ctx, f, size)
	if err != nil {
		return "", err
	}
	if got != sum {
		return domain.ProbeFileMismatch, nil
	}
	return domain.ProbeFileVerified, nil
}
