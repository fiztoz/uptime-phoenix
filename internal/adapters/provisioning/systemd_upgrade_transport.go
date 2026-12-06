package provisioning

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/probe"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

const (
	// systemdUpgradeTimeout bounds one whole upgrade call: streaming the pinned
	// release, the helper's switch, the restart and the final outcome line. It
	// is cooperative local budgeting, never a remote termination guarantee.
	systemdUpgradeTimeout = 5 * time.Minute
	// systemdUpgradeStderrMax bounds helper stderr. The helper emits fixed
	// sentinels only, so excess output fails the call instead of being kept.
	systemdUpgradeStderrMax = 4096
	// systemdUpgradeCopyBuf is the fixed payload copy size.
	systemdUpgradeCopyBuf = 32 * 1024
	// maxProbeDeploymentKeySize mirrors the existing deployment-key bound.
	maxProbeDeploymentKeySize = 64 * 1024
	// systemdUpgradeELFMagic is the leading ELF identification of a Linux
	// release binary. The helper is Linux only; a non-ELF target is refused
	// before any consume request.
	systemdUpgradeELFMagic = "\x7fELF"
)

// SSHSystemdUpgradeTransport is the fixed SSH transport for one manual systemd
// upgrade. It holds only immutable per-instance configuration: the local
// directory holding the pinned target release, the endpoint policy, the
// injected authority signer and the helper pin. No caller command, argument,
// path, shell fragment, environment, PTY, subsystem, forwarding, sudo,
// password, agent, fallback or remote installation exists.
//
// The pinned SSH host key authenticates the endpoint only. The operator must
// already trust the installed helper, its ancestors, root's shell/startup
// configuration and the restricted SSH account, and must have installed the
// same authority public key on the host.
type SSHSystemdUpgradeTransport struct {
	dir    string
	policy probe.EndpointPolicy
	signer *Ed25519ProbeStageGrantSigner
	helper domain.ProbeBinaryPin
}

var _ ports.ProbeUpgradeTransport = (*SSHSystemdUpgradeTransport)(nil)

// NewSSHSystemdUpgradeTransport validates the fixed local artifact directory,
// the endpoint policy and the injected signer and helper pins. It performs no
// filesystem, network or journal access and starts no work.
func NewSSHSystemdUpgradeTransport(dir string, policy probe.EndpointPolicy, signer *Ed25519ProbeStageGrantSigner, helper domain.ProbeBinaryPin) (*SSHSystemdUpgradeTransport, error) {
	if len(dir) == 0 || len(dir) > 4096 || strings.ContainsRune(dir, 0) || !filepath.IsAbs(dir) || filepath.Clean(dir) != dir {
		return nil, domain.ErrValidation
	}
	if signer == nil || signer.PublicKey() == ([32]byte{}) || !helper.Valid() {
		return nil, domain.ErrValidation
	}
	cloned := probe.EndpointPolicy{AllowedCIDRs: append(policy.AllowedCIDRs[:0:0], policy.AllowedCIDRs...)}
	for _, prefix := range cloned.AllowedCIDRs {
		if !prefix.IsValid() || prefix.Addr().Is4In6() || prefix != prefix.Masked() {
			return nil, domain.ErrValidation
		}
	}
	return &SSHSystemdUpgradeTransport{dir: dir, policy: cloned, signer: signer, helper: helper}, nil
}

// DeploymentFingerprint parses the ephemeral deployment key and returns its
// canonical SHA256 public fingerprint. It contacts nothing and retains nothing.
func (t *SSHSystemdUpgradeTransport) DeploymentFingerprint(ctx context.Context, key []byte) (string, error) {
	if imageSnapshotNil(ctx) || len(key) == 0 || len(key) > maxProbeDeploymentKeySize {
		return "", domain.ErrProbeSSHInput
	}
	if err := ctx.Err(); err != nil {
		return "", systemdUpgradeBareContext(err)
	}
	signer, err := ssh.ParsePrivateKey(key)
	if err != nil || imageSnapshotNil(signer) || signer.PublicKey() == nil {
		return "", domain.ErrProbeSSHInput
	}
	return ssh.FingerprintSHA256(signer.PublicKey()), nil
}

// Apply runs one manual upgrade over one authenticated SSH session and returns
// exactly one of verified, rolled_back, not_started or unknown.
//
// Before any network I/O it requires a live non-nil context, a valid intent, a
// valid helper pin for the target architecture, the injected signer and a
// non-nil consume/confirm callback. It then verifies the locally staged release
// file: regular file, exact pinned size, exact pinned SHA256 and Linux ELF
// identification. Only after that does it connect, verify the pinned host key,
// bind the parsed client key to the intent's client fingerprint and read the
// helper's fresh nonzero challenge.
//
// consume is called at most once, after the challenge and before the first
// stdin byte, so a refusal leaves not_started truthful. Every failure after the
// first stdin byte, including cancellation, timeout, a lost acknowledgement, a
// contradictory report or a join failure, returns unknown: it is never resolved
// to not_started locally.
func (t *SSHSystemdUpgradeTransport) Apply(ctx context.Context, intent domain.ProbeUpgradeIntent, key []byte, consume func(context.Context, [32]byte) error, confirm func(context.Context) error) string {
	if t == nil || t.signer == nil || imageSnapshotNil(ctx) || imageSnapshotNil(consume) || imageSnapshotNil(confirm) ||
		len(key) == 0 || len(key) > maxProbeDeploymentKeySize || !intent.Valid() || !helperBindable(intent, t.helper) {
		return ProbeSystemdUpgradeNotStarted
	}
	if err := ctx.Err(); err != nil {
		return ProbeSystemdUpgradeNotStarted
	}
	tctx, cancel := context.WithTimeout(ctx, systemdUpgradeTimeout)
	defer cancel()
	// The pinned local bytes are verified before the helper is even contacted.
	artifact, err := t.openStagedTarget(tctx, intent.Target)
	if err != nil {
		return ProbeSystemdUpgradeNotStarted
	}
	defer func() { _ = artifact.Close() }()
	inspector, err := NewSSHHostInspector(tctx, key, SSHHostTrust{Fingerprint: intent.Stage.Identity.HostKeyFingerprint}, t.policy)
	if err != nil {
		return ProbeSystemdUpgradeNotStarted
	}
	if subtle.ConstantTimeCompare([]byte(ssh.FingerprintSHA256(inspector.signer.PublicKey())), []byte(intent.Stage.Identity.ClientKeyFingerprint)) != 1 {
		return ProbeSystemdUpgradeNotStarted
	}
	address := intent.Stage.Identity.Host.Address
	call := &systemdUpgradeCall{
		ctx:          ctx,
		tctx:         tctx,
		intent:       intent,
		helper:       t.helper,
		signer:       t.signer,
		artifact:     artifact,
		consume:      consume,
		confirm:      confirm,
		cancelJoined: make(chan struct{}),
	}
	state := call.run(inspector)
	// Only a pre-execution host-key rejection retries: nothing reached the host
	// and no request byte was written, so no effect is possible.
	if state == ProbeSystemdUpgradeNotStarted && call.trustRejected && !call.attempted && inspector.learnHostKeyAlgorithms(ctx, address) {
		retry := &systemdUpgradeCall{
			ctx:          ctx,
			tctx:         tctx,
			intent:       intent,
			helper:       t.helper,
			signer:       t.signer,
			artifact:     artifact,
			consume:      consume,
			confirm:      confirm,
			cancelJoined: make(chan struct{}),
		}
		state = retry.run(inspector)
	}
	return state
}

// openStagedTarget opens and fully verifies the one pinned local release file.
// The directory is configuration; the file name is derived from the pin. It is
// verified twice (before consume and while streaming), which detects mutation
// but is not an atomic snapshot or an ownership proof.
func (t *SSHSystemdUpgradeTransport) openStagedTarget(ctx context.Context, pin domain.ProbeBinaryPin) (*os.File, error) {
	name := pin.ReleaseName()
	if !pin.Valid() || name == "" || filepath.Base(name) != name {
		return nil, domain.ErrProbeArtifactInput
	}
	path := filepath.Join(t.dir, name)
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() != pin.Size {
		return nil, domain.ErrProbeArtifactSize
	}
	file, err := OpenProbeBinarySource(ctx, path)
	if err != nil {
		return nil, domain.ErrProbeArtifactStorage
	}
	opened, err := file.Stat()
	if err != nil || !os.SameFile(info, opened) || !opened.Mode().IsRegular() || opened.Size() != pin.Size {
		_ = file.Close()
		return nil, domain.ErrProbeArtifactStorage
	}
	if !validProbeBinary(ctx, file, pin) {
		_ = file.Close()
		return nil, domain.ErrProbeArtifactMetadata
	}
	if err := verifyProbeSystemdUpgradeArtifact(file, pin); err != nil {
		_ = file.Close()
		return nil, err
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		_ = file.Close()
		return nil, domain.ErrProbeArtifactStorage
	}
	return file, nil
}

// verifyProbeSystemdUpgradeArtifact checks the exact size, the exact SHA256 and
// the Linux ELF identification of one already-open release file.
func verifyProbeSystemdUpgradeArtifact(file *os.File, pin domain.ProbeBinaryPin) error {
	if file == nil || !pin.Valid() {
		return domain.ErrProbeArtifactInput
	}
	hash := sha256.New()
	buf := make([]byte, systemdUpgradeCopyBuf)
	magic := make([]byte, 0, len(systemdUpgradeELFMagic))
	var total int64
	empty := 0
	for {
		n, err := file.Read(buf)
		if n < 0 || n > len(buf) {
			return domain.ErrProbeArtifactStorage
		}
		if n > 0 {
			empty = 0
			total += int64(n)
			if total > pin.Size {
				return domain.ErrProbeArtifactSize
			}
			if len(magic) < len(systemdUpgradeELFMagic) {
				need := len(systemdUpgradeELFMagic) - len(magic)
				if need > n {
					need = n
				}
				magic = append(magic, buf[:need]...)
			}
			_, _ = hash.Write(buf[:n])
		} else if err == nil {
			empty++
			if empty >= stageSendMaxEmpty {
				return domain.ErrProbeArtifactStorage
			}
		}
		if err == nil {
			continue
		}
		if errors.Is(err, io.EOF) {
			break
		}
		return domain.ErrProbeArtifactStorage
	}
	if total != pin.Size {
		return domain.ErrProbeArtifactSize
	}
	if string(magic) != systemdUpgradeELFMagic {
		return domain.ErrProbeArtifactMetadata
	}
	if hex.EncodeToString(hash.Sum(nil)) != pin.SHA256 {
		return domain.ErrProbeArtifactDigest
	}
	return nil
}

// systemdUpgradeBareContext keeps only the two standard context sentinels.
func systemdUpgradeBareContext(err error) error {
	switch {
	case errors.Is(err, context.Canceled):
		return context.Canceled
	case errors.Is(err, context.DeadlineExceeded):
		return context.DeadlineExceeded
	default:
		return domain.ErrProbeSSHInput
	}
}
