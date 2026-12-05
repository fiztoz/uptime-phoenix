//go:build !linux

package provisioning

import (
	"context"
	"io"
	"os"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

// ApplySystemdUpgrade is unavailable on this platform: the in-place swap needs
// a Linux descriptor-anchored renameat2(RENAME_EXCHANGE), which has no portable
// equivalent. Nothing is touched, so the definite outcome is not_started.
// Keep the value equal to ProbeUpgradeNotStarted.
func ApplySystemdUpgrade(context.Context, *os.File, *os.File, *os.File, domain.ProbeUpgradeIntent, domain.ProbeBinaryPin,
	io.Reader, ProbeSystemctl, func(context.Context) bool,
) string {
	return "not_started"
}
