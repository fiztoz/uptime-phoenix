package ports

import (
	"context"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

// ProbeSystemdFileInspector uses only the stored install's pinned SSH host,
// deployment key identity, and artifact names. It may not modify the host.
type ProbeSystemdFileInspector interface {
	CheckSystemdFiles(ctx context.Context, intent domain.ProbeBinaryStageIntent, helper domain.ProbeBinaryPin, key []byte) (domain.ProbeSystemdFiles, error)
}

// ProbeManagedInstallLocator resolves an already recorded probe_init identity
// to a single install. Ambiguous associations must never choose a host.
type ProbeManagedInstallLocator interface {
	FindProbeInstall(ctx context.Context, probeID string) (string, error)
}
