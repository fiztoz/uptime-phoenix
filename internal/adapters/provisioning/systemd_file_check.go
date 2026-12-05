package provisioning

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"strings"

	"golang.org/x/crypto/ssh"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/probe"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

// SSHProbeCheckFilesCommand is an exact forced-command selector, not a shell template.
const SSHProbeCheckFilesCommand = "/usr/local/bin/phoenix-probe-admin check-systemd-files"

// MaxProbeFileCheckFrame bounds the complete input before any files are inspected.
const MaxProbeFileCheckFrame = ProbeBinaryStagePrefixSize + MaxProbeBinaryStageHeaderSize + 40

func encodeCheckFrame(intent domain.ProbeBinaryStageIntent, pin domain.ProbeBinaryPin) ([]byte, error) {
	b, err := EncodeProbeBinaryStageHeader(intent)
	if err != nil || !pin.Valid() {
		return nil, domain.ErrProbeSSHInput
	}
	sum, err := hex.DecodeString(pin.SHA256)
	if err != nil {
		return nil, domain.ErrProbeSSHInput
	}
	return append(binary.BigEndian.AppendUint64(b, uint64(pin.Size)), sum...), nil
}

// DecodeSystemdCheckFrame accepts exactly one bounded header and fixed helper
// size+digest. There is no path, shell argument or action selector in the tail.
func DecodeSystemdCheckFrame(b []byte) (domain.ProbeBinaryStageIntent, int64, string, error) {
	var zero domain.ProbeBinaryStageIntent
	if len(b) <= 40 || len(b) > MaxProbeFileCheckFrame {
		return zero, 0, "", domain.ErrProbeSSHInput
	}
	h := len(b) - 40
	i, err := DecodeProbeBinaryStageHeader(b[:h])
	size := binary.BigEndian.Uint64(b[h : h+8])
	if err != nil || !i.Valid() || size == 0 || size > uint64(domain.MaxProbeBinarySize) {
		return zero, 0, "", domain.ErrProbeSSHInput
	}
	return i, int64(size), hex.EncodeToString(b[h+8:]), nil
}

// SSHSystemdFileInspector performs only the fixed check-files exchange under
// the same endpoint policy and host-key pin as installation.
type SSHSystemdFileInspector struct{ Policy probe.EndpointPolicy }

// CheckSystemdFiles verifies the deployment key before connecting. Unknown
// commands (older helper), transport errors and malformed responses fail closed.
func (s SSHSystemdFileInspector) CheckSystemdFiles(ctx context.Context, i domain.ProbeBinaryStageIntent, helper domain.ProbeBinaryPin, key []byte) (domain.ProbeSystemdFiles, error) {
	return s.CheckSystemdRevision(ctx, i, helper, i.Identity.Binary, key)
}

// CheckSystemdRevision compares a newer verified pin at the original immutable filename.
func (s SSHSystemdFileInspector) CheckSystemdRevision(ctx context.Context, i domain.ProbeBinaryStageIntent, helper, runtime domain.ProbeBinaryPin, key []byte) (domain.ProbeSystemdFiles, error) {
	var zero domain.ProbeSystemdFiles
	frame, err := encodeCheckFrame(i, helper)
	if err != nil {
		return zero, err
	}
	if runtime != i.Identity.Binary {
		if !runtime.Valid() || runtime.Architecture != i.Identity.Binary.Architecture {
			return zero, domain.ErrProbeSSHInput
		}
		sum, _ := hex.DecodeString(runtime.SHA256)
		frame = append(binary.BigEndian.AppendUint64(frame, uint64(runtime.Size)), sum...)
	}
	host, err := NewSSHHostInspector(ctx, key, SSHHostTrust{Fingerprint: i.Identity.HostKeyFingerprint}, s.Policy)
	if err != nil {
		return zero, err
	}
	if ssh.FingerprintSHA256(host.signer.PublicKey()) != i.Identity.ClientKeyFingerprint {
		return zero, domain.ErrProbeSSHInput
	}
	check := func() (string, error) {
		return host.runFixedCommandInput(ctx, i.Identity.Host, SSHProbeCheckFilesCommand, bytes.NewReader(frame))
	}
	reply, err := check()
	if errors.Is(err, domain.ErrProbeSSHTrust) && host.learnHostKeyAlgorithms(ctx, i.Identity.Host.Address) {
		reply, err = check()
	}
	if err != nil {
		return zero, domain.ErrProbeBinaryStageInspection
	}
	p := strings.Split(strings.TrimSuffix(reply, "\n"), " ")
	if len(p) != 5 || p[0] != "PHXCHK1" || !strings.HasSuffix(reply, "\n") {
		return zero, domain.ErrProbeBinaryStageInspection
	}
	f := domain.ProbeSystemdFiles{Helper: p[1], Runtime: p[2], Marker: p[3], Unit: p[4]}
	if !f.Valid() {
		return zero, domain.ErrProbeBinaryStageInspection
	}
	return f, nil
}
