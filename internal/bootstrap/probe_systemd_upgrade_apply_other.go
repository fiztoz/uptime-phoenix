//go:build !linux

package bootstrap

import (
	"context"
	"io"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/provisioning"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

// applyHostProbeSystemdUpgrade never touches host state on unsupported
// platforms: the in-place swap needs a Linux descriptor-anchored
// renameat2(RENAME_EXCHANGE) and has no portable equivalent.
func applyHostProbeSystemdUpgrade(context.Context, domain.ProbeUpgradeIntent, domain.ProbeBinaryPin,
	io.Reader, func(context.Context) bool,
) string {
	return provisioning.ProbeSystemdUpgradeNotStarted
}
