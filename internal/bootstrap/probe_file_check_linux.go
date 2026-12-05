//go:build linux

package bootstrap

import (
	"context"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/provisioning"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

func runProbeFileCheck(ctx context.Context, in io.ReadCloser, out, stderr io.Writer) int {
	if probeBinaryStageHelperNil(ctx) || probeBinaryStageHelperNil(in) || probeBinaryStageHelperNil(out) || probeBinaryStageHelperNil(stderr) || os.Geteuid() != 0 {
		_ = probeBinaryStageHelperCloseInput(in)
		return probeBinaryStageHelperExit(stderr, domain.ErrProbeBinaryStageWriteUnavailable)
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	owned, err := inheritedProbeBinaryStageInput(ctx, in)
	if err != nil {
		return probeBinaryStageHelperExit(stderr, err)
	}
	guard, err := newProbeBinaryStageHelperInput(ctx, owned)
	if err != nil {
		return probeBinaryStageHelperRefuse(owned, stderr, err)
	}
	defer func() { _ = guard.Close() }()
	raw, err := io.ReadAll(io.LimitReader(guard, provisioning.MaxProbeFileCheckFrame+1))
	if err != nil {
		return probeBinaryStageHelperExit(stderr, domain.ErrProbeBinaryStageWriteInput)
	}
	intent, size, sum, err := provisioning.DecodeSystemdCheckFrame(raw)
	if err != nil {
		return probeBinaryStageHelperExit(stderr, domain.ErrProbeBinaryStageWriteInput)
	}
	var report domain.ProbeSystemdFiles
	err = withProbeHostParent(func(bin *os.File) error {
		return withProbeHostParent(func(opt *os.File) error {
			return withProbeHostParent(func(unit *os.File) error {
				var e error
				report, e = provisioning.InspectSystemdFiles(ctx, bin, opt, unit, intent, size, sum)
				return e
			}, "etc", "systemd", "system")
		}, "opt")
	}, "usr", "local", "bin")
	if err != nil || ctx.Err() != nil || !report.Valid() {
		return probeBinaryStageHelperExit(stderr, domain.ErrProbeBinaryStageWriteUnavailable)
	}
	if _, err := fmt.Fprintf(out, "PHXCHK1 %s %s %s %s\n", report.Helper, report.Runtime, report.Marker, report.Unit); err != nil {
		return probeBinaryStageHelperExit(stderr, domain.ErrProbeArtifactStorage)
	}
	return 0
}
