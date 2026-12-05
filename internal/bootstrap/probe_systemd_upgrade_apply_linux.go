//go:build linux

package bootstrap

import (
	"context"
	"io"
	"os"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/provisioning"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

// applyHostProbeSystemdUpgrade opens the three protected fixed parents the
// recorded systemd layout borrows - the host's /usr/local/bin, /opt and
// /etc/systemd/system - and applies one verified upgrade beneath them. No path
// comes from the caller; the applier derives every name from the intent.
func applyHostProbeSystemdUpgrade(ctx context.Context, intent domain.ProbeUpgradeIntent, helper domain.ProbeBinaryPin,
	payload io.Reader, confirm func(context.Context) bool,
) string {
	if probeBinaryStageAuthorityPrecheck(ctx) != nil || probeBinaryStageHelperNil(payload) || probeBinaryStageHelperNil(confirm) {
		return provisioning.ProbeSystemdUpgradeNotStarted
	}
	if !intent.Valid() || !helper.Valid() {
		return provisioning.ProbeSystemdUpgradeNotStarted
	}
	systemctl, err := newHostProbeSystemctl()
	if err != nil || systemctl == nil {
		return provisioning.ProbeSystemdUpgradeNotStarted
	}
	bin, err := openHostProbeSystemdUpgradeParent("usr", "local", "bin")
	if err != nil {
		return provisioning.ProbeSystemdUpgradeNotStarted
	}
	defer func() { _ = bin.Close() }()
	opt, err := openHostProbeSystemdUpgradeParent("opt")
	if err != nil {
		return provisioning.ProbeSystemdUpgradeNotStarted
	}
	defer func() { _ = opt.Close() }()
	units, err := openHostProbeSystemdUpgradeParent("etc", "systemd", "system")
	if err != nil {
		return provisioning.ProbeSystemdUpgradeNotStarted
	}
	defer func() { _ = units.Close() }()
	return provisioning.ApplySystemdUpgrade(ctx, bin, opt, units, intent, helper, payload, systemctl, confirm)
}

// openHostProbeSystemdUpgradeParent opens one protected literal directory chain
// with the same no-follow, root-owned, non-group/world-writable walk the other
// host verbs use.
func openHostProbeSystemdUpgradeParent(names ...string) (*os.File, error) {
	fd, err := openProtectedProbeBinaryStageDir(names...)
	if err != nil {
		return nil, err
	}
	parent := os.NewFile(uintptr(fd), "probe-systemd-upgrade-parent")
	if parent == nil {
		_ = probeBinaryStageAuthorityClose(fd, nil)
		return nil, domain.ErrProbeBinaryStageWriteUnavailable
	}
	return parent, nil
}
