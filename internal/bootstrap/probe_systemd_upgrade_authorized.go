package bootstrap

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"io"
	"slices"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/provisioning"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

// probeSystemdUpgradeHelperTimeout bounds one whole upgrade helper call: the
// frame and grant exchange, the pinned payload, the switch, the restart, the
// decision exchange and any rollback. It is cooperative local budgeting, never
// a remote termination guarantee.
const probeSystemdUpgradeHelperTimeout = 10 * time.Minute

// probeSystemdUpgradeAuthorizedUsage is the only text emitted for a non-empty
// argument list. It is exit 2, stdout stays empty, and arguments are never
// echoed.
const probeSystemdUpgradeAuthorizedUsage = "Usage: phoenix-probe-admin systemd-upgrade-authorized\nNo flags, paths, or arguments. Linux uid 0 only; trusted key " + ProbeBinaryStageAuthorityKeyPath + "; fixed root-owned /usr/local/bin, /opt and /etc/systemd/system parents.\nEmits one challenge line, then replaces one recorded systemd probe's pinned runtime binary only under a verified one-shot grant.\nThis is NOT installation, enrollment, host cleanup, or continuous host authority.\n"

// systemdUpgradeApply performs one verified upgrade beneath the host's fixed
// protected parents and reports exactly one fixed outcome. confirm asks the hub
// for the commit/rollback decision over the same stream after the restart.
type systemdUpgradeApply func(ctx context.Context, intent domain.ProbeUpgradeIntent, helper domain.ProbeBinaryPin,
	payload io.Reader, confirm func(context.Context) bool) string

// RunAuthorizedProbeSystemdUpgradeHelper replaces the runtime binary of one
// recorded systemd probe with a pinned newer release, in place.
//
// Before reading stdin it loads the trusted authority key, the host's own sshd
// host keys and a fresh process nonce, and emits one canonical challenge line.
// Stdin is then the PHXUPG1 frame, one PHXGRT2 grant frame, exactly the pinned
// target bytes, and finally the fixed commit/rollback reply. The frame's intent
// must name one of this host's own sshd host keys and its helper pin must be
// the helper this host runs; the grant must verify under the trusted authority
// for exactly this process's nonce and this frame. Only then does any host
// state change, and only the fixed outcome line is ever reported.
//
// The nonce makes a grant usable by at most this one process. A verified grant
// shows that the authority signed this exact attempt once; it is not
// continuous authority, installation, enrollment or proof of remote
// termination, and the apply implementation owns every host-side check.
func RunAuthorizedProbeSystemdUpgradeHelper(ctx context.Context, args []string, input io.ReadCloser, out, stderr io.Writer) int {
	return runAuthorizedProbeSystemdUpgradeHelper(ctx, args, input, out, stderr,
		loadHostProbeBinaryStageAuthority, loadHostProbeBinaryStageHostKeys, rand.Reader, applyHostProbeSystemdUpgrade)
}

// runAuthorizedProbeSystemdUpgradeHelper injects key loading, host-key loading,
// entropy and the applier so refusal paths are testable without a filesystem or
// a real unit.
func runAuthorizedProbeSystemdUpgradeHelper(ctx context.Context, args []string, input io.ReadCloser, out, stderr io.Writer,
	loadKey func(context.Context) ([32]byte, error), hostKeys func(context.Context) ([]string, error), entropy io.Reader, apply systemdUpgradeApply,
) int {
	if len(args) != 0 {
		if err := probeBinaryStageHelperCloseInput(input); err != nil {
			return probeBinaryStageHelperExit(stderr, err)
		}
		if !probeBinaryStageHelperNil(stderr) {
			_, _ = io.WriteString(stderr, probeSystemdUpgradeAuthorizedUsage)
		}
		return 2
	}
	if probeBinaryStageHelperNil(ctx) || probeBinaryStageHelperNil(input) || probeBinaryStageHelperNil(out) || probeBinaryStageHelperNil(stderr) ||
		probeBinaryStageHelperNil(loadKey) || probeBinaryStageHelperNil(hostKeys) || probeBinaryStageHelperNil(entropy) || probeBinaryStageHelperNil(apply) {
		return probeBinaryStageHelperRefuse(input, stderr, domain.ErrProbeBinaryStageWriteInput)
	}
	if err := ctx.Err(); err != nil {
		return probeBinaryStageHelperRefuse(input, stderr, probeBinaryStageHelperContextError(err))
	}
	// Every local prerequisite is checked before the challenge, so the hub
	// never consumes a one-shot journal attempt for a helper that cannot apply.
	key, err := loadKey(ctx)
	if err != nil || key == ([32]byte{}) {
		return probeBinaryStageHelperRefuse(input, stderr, probeBinaryStageHostAcquireError(err))
	}
	fingerprints, err := hostKeys(ctx)
	if err != nil || len(fingerprints) == 0 {
		return probeBinaryStageHelperRefuse(input, stderr, probeBinaryStageHostAcquireError(err))
	}
	fingerprints = slices.Clone(fingerprints)
	var nonce [32]byte
	if n, err := io.ReadFull(entropy, nonce[:]); err != nil || n != len(nonce) || nonce == ([32]byte{}) {
		return probeBinaryStageHelperRefuse(input, stderr, domain.ErrProbeBinaryStageWriteUnavailable)
	}
	challenge := provisioning.EncodeProbeBinaryStageChallengeLine(domain.ProbeBinaryStageAuthorityKeyID(key), nonce)
	if challenge == nil {
		return probeBinaryStageHelperRefuse(input, stderr, domain.ErrProbeBinaryStageWriteUnavailable)
	}
	ownedInput, err := inheritedProbeBinaryStageInput(ctx, input)
	if err != nil {
		return probeBinaryStageHelperExit(stderr, err)
	}
	opCtx, cancel := context.WithTimeout(ctx, probeSystemdUpgradeHelperTimeout)
	defer cancel()
	// The frame and the grant keep the standard head budget: a stalled sender
	// cannot hold the helper open before it has authorized anything.
	headCtx, headCancel := context.WithTimeout(opCtx, probeBinaryStageHelperTimeout)
	defer headCancel()
	guard, err := newProbeBinaryStageHelperInput(opCtx, ownedInput)
	if err != nil {
		return probeBinaryStageHelperRefuse(ownedInput, stderr, err)
	}
	defer func() { _ = guard.Close() }()
	// A canceled helper must never emit a challenge: the hub would consume its
	// one-shot attempt for nothing.
	if err := ctx.Err(); err != nil {
		return probeBinaryStageHelperBeforeReceive(guard, stderr, probeBinaryStageHelperContextError(err))
	}
	if err := writeProbeBinaryStageHelperReceipt(out, challenge); err != nil {
		return probeBinaryStageHelperBeforeReceive(guard, stderr, domain.ErrProbeBinaryStageWriteUnavailable)
	}
	stopHead := context.AfterFunc(headCtx, guard.closeRaw)
	intent, helper, err := readProbeSystemdUpgradeRequest(headCtx, guard, key, nonce, fingerprints)
	stopHead()
	if err != nil {
		// Nothing was applied: every pre-apply refusal is a definite refusal.
		return probeSystemdUpgradeDeclare(guard, out, stderr, provisioning.ProbeSystemdUpgradeNotStarted)
	}
	payload := &systemdUpgradePayloadReader{r: guard, remaining: intent.Target.Size}
	confirm := func(applyCtx context.Context) bool {
		if probeBinaryStageHelperNil(applyCtx) || applyCtx.Err() != nil || ctx.Err() != nil || opCtx.Err() != nil {
			return false
		}
		// The switch is next: the hub verifies its own new authenticated
		// session only after this line and only then answers.
		if err := writeProbeBinaryStageHelperReceipt(out, provisioning.EncodeProbeSystemdUpgradeSwitchedLine()); err != nil {
			return false
		}
		line, err := provisioning.ReadProbeSystemdUpgradeLine(guard)
		if err != nil {
			return false
		}
		commit, err := provisioning.ParseProbeSystemdUpgradeReplyLine(line)
		if err != nil {
			return false
		}
		return commit
	}
	state := apply(opCtx, intent, helper, payload, confirm)
	// A refusal before the payload was consumed must not leave the hub blocked
	// on its own write, so the remaining pinned bytes are drained first: they
	// are exactly Target.Size and can never reach the decision line.
	systemdUpgradeDrainPayload(opCtx, payload)
	return probeSystemdUpgradeDeclare(guard, out, stderr, systemdUpgradeDeclaredState(state))
}

// probeSystemdUpgradeDeclare writes the single terminal outcome line and
// returns 0 only when it was written as one bounded line. The hub treats any
// other exit as unknown.
func probeSystemdUpgradeDeclare(guard *probeBinaryStageHelperInput, out, stderr io.Writer, state string) int {
	line := provisioning.EncodeProbeSystemdUpgradeStateLine(state)
	if line == nil {
		return probeBinaryStageHelperExit(stderr, domain.ErrProbeBinaryStageWriteUnknown)
	}
	if err := writeProbeBinaryStageHelperReceipt(out, line); err != nil {
		return probeBinaryStageHelperExit(stderr, domain.ErrProbeBinaryStageWriteUnknown)
	}
	if guard != nil {
		if err := guard.Close(); err != nil {
			return probeBinaryStageHelperExit(stderr, domain.ErrProbeBinaryStageWriteUnknown)
		}
	}
	return 0
}

// systemdUpgradeDeclaredState keeps only the four fixed outcomes; anything an
// applier invents is reported as unknown.
func systemdUpgradeDeclaredState(state string) string {
	switch state {
	case provisioning.ProbeSystemdUpgradeVerified:
		return provisioning.ProbeSystemdUpgradeVerified
	case provisioning.ProbeSystemdUpgradeRolledBack:
		return provisioning.ProbeSystemdUpgradeRolledBack
	case provisioning.ProbeSystemdUpgradeNotStarted:
		return provisioning.ProbeSystemdUpgradeNotStarted
	default:
		return provisioning.ProbeSystemdUpgradeUnknown
	}
}

// readProbeSystemdUpgradeRequest reads the one upgrade frame, binds it to this
// host and verifies the grant for this process's nonce. No payload byte is
// consumed before the grant verifies.
func readProbeSystemdUpgradeRequest(ctx context.Context, r io.Reader, key, nonce [32]byte, fingerprints []string,
) (domain.ProbeUpgradeIntent, domain.ProbeBinaryPin, error) {
	var zero domain.ProbeUpgradeIntent
	var zeroPin domain.ProbeBinaryPin
	frame, err := readProbeSystemdUpgradeFrame(ctx, r)
	if err != nil {
		return zero, zeroPin, err
	}
	intent, helper, err := provisioning.DecodeProbeSystemdUpgradeFrame(frame)
	if err != nil {
		return zero, zeroPin, domain.ErrProbeBinaryStageWriteInput
	}
	if intent.Stage.Identity.HostKeyFingerprint == "" || !slices.Contains(fingerprints, intent.Stage.Identity.HostKeyFingerprint) {
		return zero, zeroPin, domain.ErrProbeBinaryStageWriteUnauthorized
	}
	if err := verifyProbeSystemdUpgradeGrant(ctx, r, key, nonce, intent, helper); err != nil {
		return zero, zeroPin, err
	}
	return intent, helper, nil
}

// readProbeSystemdUpgradeFrame reads exactly one self-delimiting PHXUPG1 frame:
// fixed magic, bounded stage header, bounded upgrade JSON and nothing else.
func readProbeSystemdUpgradeFrame(ctx context.Context, r io.Reader) ([]byte, error) {
	if probeBinaryStageHelperNil(ctx) || probeBinaryStageHelperNil(r) {
		return nil, domain.ErrProbeBinaryStageWriteInput
	}
	st := probeBinaryStageHeaderRead{ctx: ctx, r: r}
	prefix := make([]byte, provisioning.ProbeSystemdUpgradePrefixSize)
	if err := st.exact(prefix); err != nil {
		return nil, err
	}
	frame := append(make([]byte, 0, provisioning.ProbeSystemdUpgradePrefixSize+2*4+
		provisioning.ProbeBinaryStagePrefixSize+provisioning.MaxProbeBinaryStageHeaderSize+provisioning.MaxProbeSystemdUpgradeJSONSize), prefix...)
	var lengths [4]byte
	if err := st.exact(lengths[:]); err != nil {
		return nil, err
	}
	stageLen := int(binary.BigEndian.Uint32(lengths[:]))
	if stageLen < provisioning.ProbeBinaryStagePrefixSize || stageLen > provisioning.ProbeBinaryStagePrefixSize+provisioning.MaxProbeBinaryStageHeaderSize {
		return nil, domain.ErrProbeBinaryStageWriteInput
	}
	frame = append(frame, lengths[:]...)
	stage := make([]byte, stageLen)
	if err := st.exact(stage); err != nil {
		return nil, err
	}
	frame = append(frame, stage...)
	if err := st.exact(lengths[:]); err != nil {
		return nil, err
	}
	jsonLen := int(binary.BigEndian.Uint32(lengths[:]))
	if jsonLen <= 0 || jsonLen > provisioning.MaxProbeSystemdUpgradeJSONSize {
		return nil, domain.ErrProbeBinaryStageWriteInput
	}
	frame = append(frame, lengths[:]...)
	body := make([]byte, jsonLen)
	if err := st.exact(body); err != nil {
		return nil, err
	}
	return append(frame, body...), nil
}

// verifyProbeSystemdUpgradeGrant reads exactly one grant frame and verifies its
// signature over this process's nonce, the decoded intent and the helper pin
// the frame named. Only the fixed message is ever accepted.
func verifyProbeSystemdUpgradeGrant(ctx context.Context, r io.Reader, key, nonce [32]byte,
	intent domain.ProbeUpgradeIntent, helper domain.ProbeBinaryPin,
) error {
	if probeBinaryStageHelperNil(ctx) || probeBinaryStageHelperNil(r) || key == ([32]byte{}) || nonce == ([32]byte{}) {
		return domain.ErrProbeBinaryStageWriteInput
	}
	frame := make([]byte, provisioning.ProbeSystemdUpgradeGrantFrameSize)
	st := probeBinaryStageHeaderRead{ctx: ctx, r: r}
	if err := st.exact(frame); err != nil {
		return err
	}
	signature, err := provisioning.DecodeProbeSystemdUpgradeGrantFrame(frame)
	if err != nil {
		return domain.ErrProbeBinaryStageWriteUnauthorized
	}
	message := provisioning.ProbeSystemdUpgradeGrantMessage(intent, helper, nonce)
	if len(message) == 0 || !ed25519.Verify(ed25519.PublicKey(key[:]), message, signature[:]) {
		return domain.ErrProbeBinaryStageWriteUnauthorized
	}
	if err := ctx.Err(); err != nil {
		return probeBinaryStageHelperContextError(err)
	}
	return nil
}

// systemdUpgradePayloadReader yields exactly the pinned byte count and then a
// real EOF, without reading the decision line that follows it.
type systemdUpgradePayloadReader struct {
	r         io.Reader
	remaining int64
}

func (p *systemdUpgradePayloadReader) Read(b []byte) (int, error) {
	if p == nil || probeBinaryStageHelperNil(p.r) || p.remaining < 0 {
		return 0, domain.ErrProbeArtifactStorage
	}
	if p.remaining == 0 {
		return 0, io.EOF
	}
	if int64(len(b)) > p.remaining {
		b = b[:p.remaining]
	}
	if len(b) == 0 {
		return 0, nil
	}
	n, err := p.r.Read(b)
	if n < 0 || int64(n) > p.remaining {
		return 0, domain.ErrProbeArtifactStorage
	}
	p.remaining -= int64(n)
	return n, err
}

// systemdUpgradeDrainPayload discards any pinned bytes the applier refused to
// read, so the hub's own write completes before the terminal line. It never
// reads beyond the payload contract.
func systemdUpgradeDrainPayload(ctx context.Context, p *systemdUpgradePayloadReader) {
	if p == nil || probeBinaryStageHelperNil(ctx) {
		return
	}
	buf := make([]byte, 32*1024)
	empty := 0
	for p.remaining > 0 {
		if ctx.Err() != nil {
			return
		}
		want := int64(len(buf))
		if want > p.remaining {
			want = p.remaining
		}
		n, err := p.Read(buf[:want])
		if n > 0 {
			empty = 0
		} else if err == nil {
			if empty++; empty >= probeBinaryStageHelperMaxEmptyReads {
				return
			}
		}
		if err != nil {
			return
		}
	}
}
