//go:build !linux

package bootstrap

import (
	"context"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"io"
)

func runProbeFileCheck(_ context.Context, in io.ReadCloser, _ io.Writer, stderr io.Writer) int {
	_ = probeBinaryStageHelperCloseInput(in)
	return probeBinaryStageHelperExit(stderr, domain.ErrProbeBinaryStageWriteUnavailable)
}
