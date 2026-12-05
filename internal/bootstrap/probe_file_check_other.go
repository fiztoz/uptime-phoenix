//go:build !linux

package bootstrap

import (
	"context"
	"io"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

func runProbeFileCheck(_ context.Context, in io.ReadCloser, _ io.Writer, stderr io.Writer) int {
	_ = probeBinaryStageHelperCloseInput(in)
	return probeBinaryStageHelperExit(stderr, domain.ErrProbeBinaryStageWriteUnavailable)
}
