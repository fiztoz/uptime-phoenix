package bootstrap

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/provisioning"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

// Local, framed tests for the authorized systemd upgrade helper. They drive
// runAuthorizedProbeSystemdUpgradeHelper through its injected seams (authority
// loader, host-key loader, entropy, applier) plus stdin/stdout fakes, so every
// assertion is about the exact PHXUPG1/PHXGRT2 wire contract and the fixed
// outcome line. Keys, nonces and grants are generated in-test: no key material
// is printed and nothing touches the network, root or a real /etc. These are
// protocol tests, not evidence of a host effect; the real-effect lifecycle lives
// outside this file.

const (
	supgPreviousVersion = "1.2.3"
	supgTargetVersion   = "1.3.0"
	supgTargetSize      = 4096
)

// supgPayload is the pinned target byte count the harness streams. The bytes are
// fixture data only: they are never executed and never written to disk.
func supgPayload() []byte { return bytes.Repeat([]byte{0x42}, supgTargetSize) }

// supgIntent derives one valid root systemd upgrade intent from the shared
// helper intent. Stage stays the ORIGINAL install receipt.
func supgIntent(t *testing.T) domain.ProbeUpgradeIntent {
	t.Helper()
	stage := authzRootIntent()
	sum := sha256.Sum256(supgPayload())
	intent := domain.ProbeUpgradeIntent{
		Stage: stage,
		Previous: domain.ProbeBinaryPin{
			Version:      supgPreviousVersion,
			Architecture: "amd64",
			SHA256:       strings.Repeat("a", 64),
			Size:         17,
		},
		Target: domain.ProbeBinaryPin{
			Version:      supgTargetVersion,
			Architecture: "amd64",
			SHA256:       hex.EncodeToString(sum[:]),
			Size:         supgTargetSize,
		},
		UpgradeID:          "55555555-5555-4555-8555-555555555555",
		OwnerID:            "22222222-2222-4222-8222-222222222222",
		ProbeID:            "66666666-6666-4666-8666-666666666666",
		StreamID:           "77777777-7777-4777-8777-777777777777",
		RequestedBy:        1,
		BaselineGeneration: 3,
	}
	if !intent.Valid() || intent.Stage.Identity.Host.User != "root" || intent.Previous.SHA256 == intent.Target.SHA256 {
		t.Fatal("fixture upgrade intent is invalid")
	}
	return intent
}

// supgHelperPin is the helper build the frame names. Only the architecture is
// bound by helperBindable; every other pin field is a fixed fixture value so a
// grant for another build can never verify.
func supgHelperPin(arch string) domain.ProbeBinaryPin {
	return domain.ProbeBinaryPin{Version: supgTargetVersion, Architecture: arch, SHA256: strings.Repeat("c", 64), Size: 8192}
}

// supgFrame frames one complete PHXUPG1 request through the production codec.
func supgFrame(t *testing.T, intent domain.ProbeUpgradeIntent, helper domain.ProbeBinaryPin) []byte {
	t.Helper()
	frame, err := provisioning.EncodeProbeSystemdUpgradeFrame(intent, helper)
	if err != nil || len(frame) == 0 {
		t.Fatal("encode upgrade frame", err)
	}
	return frame
}

// supgSignGrant signs exactly the documented helper-bound grant message and
// checks the test signature locally before it is framed.
func supgSignGrant(t *testing.T, k authzKeys, intent domain.ProbeUpgradeIntent, helper domain.ProbeBinaryPin, nonce [32]byte) [64]byte {
	t.Helper()
	message := provisioning.ProbeSystemdUpgradeGrantMessage(intent, helper, nonce)
	if len(message) == 0 {
		t.Fatal("helper-bound grant message is empty for a valid intent")
	}
	signature := authzSignRaw(k, message)
	if !ed25519.Verify(ed25519.PublicKey(k.pub[:]), message, signature[:]) {
		t.Fatal("fixture grant does not verify under its own key")
	}
	return signature
}

// supgGrantFrame frames a signature through the production grant codec.
func supgGrantFrame(t *testing.T, signature [64]byte) []byte {
	t.Helper()
	frame, err := provisioning.EncodeProbeSystemdUpgradeGrantFrame(signature)
	if err != nil || len(frame) != provisioning.ProbeSystemdUpgradeGrantFrameSize {
		t.Fatal("encode grant frame", err)
	}
	return frame
}

// supgStdin is the helper's stdin: it counts consumed bytes, reads and closes.
type supgStdin struct {
	r        io.Reader
	reads    atomic.Int32
	consumed atomic.Int64
	closes   atomic.Int32
}

func (s *supgStdin) Read(p []byte) (int, error) {
	s.reads.Add(1)
	n, err := s.r.Read(p)
	if n > 0 {
		s.consumed.Add(int64(n))
	}
	return n, err
}

func (s *supgStdin) Close() error {
	s.closes.Add(1)
	return nil
}

// supgOut is the helper's stdout. Every write attempt is recorded and script may
// shape the result of one attempt, so a lost terminal acknowledgement can be
// reproduced without a real host.
type supgOut struct {
	mu       sync.Mutex
	buf      bytes.Buffer
	attempts [][]byte
	script   func(call int, p []byte) (int, error)
}

func (o *supgOut) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.attempts = append(o.attempts, append([]byte(nil), p...))
	if o.script == nil {
		o.buf.Write(p)
		return len(p), nil
	}
	n, err := o.script(len(o.attempts), p)
	if n > 0 && n <= len(p) {
		o.buf.Write(p[:n])
	}
	return n, err
}

func (o *supgOut) Bytes() []byte {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]byte(nil), o.buf.Bytes()...)
}

func (o *supgOut) Len() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.buf.Len()
}

func (o *supgOut) attemptsCopy() [][]byte {
	o.mu.Lock()
	defer o.mu.Unlock()
	out := make([][]byte, len(o.attempts))
	for i := range o.attempts {
		out[i] = append([]byte(nil), o.attempts[i]...)
	}
	return out
}

// supgArgs is the full injected seam set, so nil-refusal cases can break one
// field without touching the others.
type supgArgs struct {
	ctx      context.Context
	input    io.ReadCloser
	out      io.Writer
	stderr   io.Writer
	loadKey  func(context.Context) ([32]byte, error)
	hostKeys func(context.Context) ([]string, error)
	entropy  io.Reader
	apply    systemdUpgradeApply
}

func (a supgArgs) run(args []string) int {
	return runAuthorizedProbeSystemdUpgradeHelper(a.ctx, args, a.input, a.out, a.stderr, a.loadKey, a.hostKeys, a.entropy, a.apply)
}

// supgApplyCall records one applier invocation: the decoded intent and helper
// pin, the exact payload it read, and what its single confirm returned.
type supgApplyCall struct {
	intent      domain.ProbeUpgradeIntent
	helper      domain.ProbeBinaryPin
	payload     []byte
	payloadErr  error
	confirmUsed bool
	committed   bool
	stdout      []byte
	ctxErr      error
	hasDeadline bool
	deadlineIn  time.Duration
}

// supgHarness is one helper process: the injected seams plus the sender's ends
// of its stdin and stdout. Defaults are a trusted authority key, a host-key list
// that holds the intent's key (not first), 64 bytes of fixed entropy, an
// applier that reads the pinned payload and asks for the decision, and a stream
// holding frame, grant, payload and the commit reply.
type supgHarness struct {
	t      *testing.T
	keys   authzKeys
	nonce  [32]byte
	intent domain.ProbeUpgradeIntent
	helper domain.ProbeBinaryPin

	frame   []byte
	grant   []byte
	payload []byte
	reply   []byte

	stdin  *supgStdin
	out    *supgOut
	stderr bytes.Buffer

	keyCalls     atomic.Int32
	hostKeyCalls atomic.Int32

	keyFn      func(context.Context) ([32]byte, error)
	hostKeysFn func(context.Context) ([]string, error)
	entropy    io.Reader
	applyFn    systemdUpgradeApply

	mu      sync.Mutex
	applies []supgApplyCall
}

// supgOtherFingerprint is a canonical SSH host-key fingerprint that no fixture
// intent pins.
func supgOtherFingerprint() string { return "SHA256:" + strings.Repeat("B", 43) }

func newSupgHarness(t *testing.T) *supgHarness {
	t.Helper()
	h := &supgHarness{t: t, keys: authzNewKeys(t, "systemd-upgrade-trusted"), intent: supgIntent(t), out: &supgOut{}}
	h.helper = supgHelperPin("amd64")
	h.nonce = authzNonce("upgrade-challenge")
	h.payload = supgPayload()
	h.frame = supgFrame(t, h.intent, h.helper)
	h.grant = supgGrantFrame(t, supgSignGrant(t, h.keys, h.intent, h.helper, h.nonce))
	h.reply = provisioning.EncodeProbeSystemdUpgradeCommitLine()
	h.keyFn = func(context.Context) ([32]byte, error) { return h.keys.pub, nil }
	h.hostKeysFn = func(context.Context) ([]string, error) {
		return []string{supgOtherFingerprint(), h.intent.Stage.Identity.HostKeyFingerprint}, nil
	}
	// The helper turns the first 32 entropy bytes into its challenge nonce, so
	// the fixture signs exactly that nonce and nothing else.
	trailing := authzNonce("upgrade-entropy-trailing")
	h.entropy = bytes.NewReader(append(append([]byte(nil), h.nonce[:]...), trailing[:]...))
	h.applyFn = h.defaultApply
	h.setStream(bytes.Join([][]byte{h.frame, h.grant, h.payload, h.reply}, nil))
	return h
}

// defaultApply behaves like the production applier: read exactly the pinned
// payload, then ask the hub once for the decision and report that outcome.
func (h *supgHarness) defaultApply(ctx context.Context, intent domain.ProbeUpgradeIntent, helper domain.ProbeBinaryPin,
	payload io.Reader, confirm func(context.Context) bool,
) string {
	got, readErr := io.ReadAll(payload)
	index := h.startApplyCall(ctx, intent, helper, got, readErr)
	commit := confirm(ctx)
	h.finishApplyCall(index, commit)
	if readErr != nil || !bytes.Equal(got, h.payload) {
		return provisioning.ProbeSystemdUpgradeUnknown
	}
	if commit {
		return provisioning.ProbeSystemdUpgradeVerified
	}
	return provisioning.ProbeSystemdUpgradeRolledBack
}

// startApplyCall snapshots the call before confirm runs, so an assertion can
// prove the hub was asked only after the whole payload arrived and before any
// terminal line existed. It returns the index updated by finishApplyCall.
func (h *supgHarness) startApplyCall(ctx context.Context, intent domain.ProbeUpgradeIntent, helper domain.ProbeBinaryPin, payload []byte, readErr error) int {
	call := supgApplyCall{
		intent:     intent,
		helper:     helper,
		payload:    append([]byte(nil), payload...),
		payloadErr: readErr,
		stdout:     h.out.Bytes(),
		ctxErr:     ctx.Err(),
	}
	if deadline, ok := ctx.Deadline(); ok {
		call.hasDeadline, call.deadlineIn = true, time.Until(deadline)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.applies = append(h.applies, call)
	return len(h.applies) - 1
}

// finishApplyCall records the single decision the applier observed.
func (h *supgHarness) finishApplyCall(index int, commit bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if index < 0 || index >= len(h.applies) {
		return
	}
	h.applies[index].confirmUsed = true
	h.applies[index].committed = commit
}

func (h *supgHarness) applyCalls() []supgApplyCall {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]supgApplyCall(nil), h.applies...)
}

func (h *supgHarness) setStream(b []byte) { h.stdin = &supgStdin{r: bytes.NewReader(b)} }

func (h *supgHarness) streamLen() int {
	return len(h.frame) + len(h.grant) + len(h.payload) + len(h.reply)
}

func (h *supgHarness) challengeLine() []byte {
	return provisioning.EncodeProbeBinaryStageChallengeLine(h.keys.id, h.nonce)
}

func (h *supgHarness) args() supgArgs {
	return supgArgs{
		ctx:    context.Background(),
		input:  h.stdin,
		out:    h.out,
		stderr: &h.stderr,
		loadKey: func(c context.Context) ([32]byte, error) {
			h.keyCalls.Add(1)
			return h.keyFn(c)
		},
		hostKeys: func(c context.Context) ([]string, error) {
			h.hostKeyCalls.Add(1)
			return h.hostKeysFn(c)
		},
		entropy: h.entropy,
		apply:   h.applyFn,
	}
}

func (h *supgHarness) run(ctx context.Context, args []string) int {
	a := h.args()
	a.ctx = ctx
	return a.run(args)
}

// wantNoLeak checks that stderr is at most one line and carries no key,
// fingerprint, nonce or path material.
func (h *supgHarness) wantNoLeak() {
	h.t.Helper()
	got := h.stderr.String()
	if strings.Count(got, "\n") > 1 {
		h.t.Fatalf("stderr is more than one line: %q", got)
	}
	for _, leak := range []string{
		h.keys.id,
		hex.EncodeToString(h.keys.priv),
		hex.EncodeToString(h.keys.pub[:]),
		hex.EncodeToString(h.nonce[:]),
		h.intent.Stage.Identity.HostKeyFingerprint,
		"PHXUPG1", "PHXGRT2", "/usr/local/bin", "/etc/systemd",
	} {
		if strings.Contains(got, leak) {
			h.t.Fatalf("stderr leaked fixture material: %q", leak)
		}
	}
}

// wantRefusedPreChallenge asserts the refusal contract before any challenge:
// exit 1, one exact sanitized stderr line, no stdout, owned input closed once
// and never read, and the applier never run.
func (h *supgHarness) wantRefusedPreChallenge(code int, want error) {
	h.t.Helper()
	if code != 1 {
		h.t.Fatalf("exit code %d, want 1 (stderr %q)", code, h.stderr.String())
	}
	if h.out.Len() != 0 {
		h.t.Fatalf("stdout %q emitted before refusal", h.out.Bytes())
	}
	if got := h.stderr.String(); got != want.Error()+"\n" {
		h.t.Fatalf("stderr %q, want %q", got, want.Error()+"\n")
	}
	h.wantNoLeak()
	if h.stdin.closes.Load() != 1 || h.stdin.reads.Load() != 0 {
		h.t.Fatalf("input closes=%d reads=%d, want 1/0", h.stdin.closes.Load(), h.stdin.reads.Load())
	}
	if n := len(h.applyCalls()); n != 0 {
		h.t.Fatalf("applier ran %d times for a pre-challenge refusal", n)
	}
}

// wantDeclared asserts one fixed terminal outcome line: exit 0, silent stderr,
// stdout holding exactly the challenge and that line as two writes, and the
// applier never run. This is the only helper-declared refusal or outcome the hub
// may persist as definite without a confirmed switch.
func (h *supgHarness) wantDeclared(state string) {
	h.t.Helper()
	line := provisioning.EncodeProbeSystemdUpgradeStateLine(state)
	if line == nil {
		h.t.Fatalf("%q is not a fixed outcome state", state)
	}
	if code := h.run(h.args().ctx, nil); code != 0 || h.stderr.Len() != 0 {
		h.t.Fatalf("code=%d stderr=%q, want exit 0 with silent stderr", code, h.stderr.String())
	}
	want := append(h.challengeLine(), line...)
	if got := h.out.Bytes(); !bytes.Equal(got, want) {
		h.t.Fatalf("stdout %q, want the challenge then %q", got, line)
	}
	if got := h.out.attemptsCopy(); len(got) != 2 || !bytes.Equal(got[0], h.challengeLine()) || !bytes.Equal(got[1], line) {
		h.t.Fatalf("stdout must be exactly the challenge write then the outcome write (got %d)", len(got))
	}
	if n := len(h.applyCalls()); n != 0 {
		h.t.Fatalf("applier ran %d times for a helper-declared refusal", n)
	}
}

// wantSwitched verifies the full success contract: the challenge, the switched
// line, the hub's own commit or rollback reply read back, the matching terminal
// line and a real exit 0.
func (h *supgHarness) wantSwitched(committed bool) {
	h.t.Helper()
	state, reply := provisioning.ProbeSystemdUpgradeVerified, provisioning.EncodeProbeSystemdUpgradeCommitLine()
	if !committed {
		state, reply = provisioning.ProbeSystemdUpgradeRolledBack, provisioning.EncodeProbeSystemdUpgradeRollbackLine()
	}
	h.reply = reply
	h.setStream(bytes.Join([][]byte{h.frame, h.grant, h.payload, h.reply}, nil))
	if code := h.run(h.args().ctx, nil); code != 0 || h.stderr.Len() != 0 {
		h.t.Fatalf("code=%d stderr=%q, want exit 0 with silent stderr", code, h.stderr.String())
	}
	calls := h.applyCalls()
	if len(calls) != 1 {
		h.t.Fatalf("applier ran %d times, want exactly once", len(calls))
	}
	call := calls[0]
	if call.intent != h.intent {
		h.t.Fatal("applier intent differs from the framed intent")
	}
	if call.helper != h.helper {
		h.t.Fatal("applier helper pin differs from the framed helper pin")
	}
	if call.payloadErr != nil || !bytes.Equal(call.payload, h.payload) {
		h.t.Fatalf("applier read %d payload bytes (err %v), want the exact pinned payload", len(call.payload), call.payloadErr)
	}
	if !call.confirmUsed || call.committed != committed {
		h.t.Fatalf("confirm used=%v committed=%v, want true/%v", call.confirmUsed, call.committed, committed)
	}
	if !bytes.Equal(call.stdout, h.challengeLine()) {
		h.t.Fatal("confirm ran before the challenge was the only stdout")
	}
	if call.ctxErr != nil || !call.hasDeadline || call.deadlineIn <= 0 || call.deadlineIn > probeSystemdUpgradeHelperTimeout {
		h.t.Fatalf("apply ctx must be live with a bounded deadline: err=%v deadline=%v in %v", call.ctxErr, call.hasDeadline, call.deadlineIn)
	}
	want := bytes.Join([][]byte{
		h.challengeLine(),
		provisioning.EncodeProbeSystemdUpgradeSwitchedLine(),
		provisioning.EncodeProbeSystemdUpgradeStateLine(state),
	}, nil)
	if got := h.out.Bytes(); !bytes.Equal(got, want) {
		h.t.Fatal("stdout is not exactly the challenge, the switched line and the outcome line")
	}
	if got := len(h.out.attemptsCopy()); got != 3 {
		h.t.Fatalf("stdout writes=%d, want exactly three", got)
	}
	if h.stdin.consumed.Load() != int64(h.streamLen()) || h.stdin.closes.Load() != 1 {
		h.t.Fatalf("stdin consumed=%d want=%d closes=%d", h.stdin.consumed.Load(), h.streamLen(), h.stdin.closes.Load())
	}
}

func TestRunAuthorizedProbeSystemdUpgradeHelperUsageDoesNotEchoArguments(t *testing.T) {
	for _, args := range [][]string{{"--help"}, {"--path"}, {"--path=/etc/systemd/system/secret"}, {"sensitive-argument-canary"}, {""}} {
		h := newSupgHarness(t)
		if code := h.run(h.args().ctx, args); code != 2 {
			t.Fatalf("code=%d, want 2 (stderr %q)", code, h.stderr.String())
		}
		if got := h.stderr.String(); got != probeSystemdUpgradeAuthorizedUsage {
			t.Fatalf("stderr is not the fixed usage text: %q", got)
		}
		if h.out.Len() != 0 {
			t.Fatal("usage path wrote stdout")
		}
		for _, arg := range args {
			if arg != "" && strings.Contains(h.stderr.String(), arg) {
				t.Fatal("usage text echoed a rejected argument")
			}
		}
		if h.stdin.closes.Load() != 1 || h.stdin.reads.Load() != 0 {
			t.Fatalf("input closes=%d reads=%d, want 1/0", h.stdin.closes.Load(), h.stdin.reads.Load())
		}
		if h.keyCalls.Load() != 0 || h.hostKeyCalls.Load() != 0 || len(h.applyCalls()) != 0 {
			t.Fatal("usage path consulted the authority, host keys or the applier")
		}
	}
}

func TestRunAuthorizedProbeSystemdUpgradeHelperRefusesNilDependencies(t *testing.T) {
	for name, mutate := range map[string]func(*supgArgs){
		"nil context":   func(a *supgArgs) { a.ctx = nil },
		"nil input":     func(a *supgArgs) { a.input = nil },
		"nil stdout":    func(a *supgArgs) { a.out = nil },
		"nil stderr":    func(a *supgArgs) { a.stderr = nil },
		"nil authority": func(a *supgArgs) { a.loadKey = nil },
		"nil host keys": func(a *supgArgs) { a.hostKeys = nil },
		"nil entropy":   func(a *supgArgs) { a.entropy = nil },
		"nil applier":   func(a *supgArgs) { a.apply = nil },
	} {
		t.Run(name, func(t *testing.T) {
			h := newSupgHarness(t)
			a := h.args()
			mutate(&a)
			if code := a.run(nil); code != 1 {
				t.Fatalf("code=%d, want 1", code)
			}
			if a.stderr != nil {
				if got := h.stderr.String(); got != domain.ErrProbeBinaryStageWriteInput.Error()+"\n" {
					t.Fatalf("stderr %q, want the fixed input sentinel", got)
				}
			}
			if h.out.Len() != 0 {
				t.Fatal("nil dependency emitted stdout")
			}
			if a.input != nil && (h.stdin.closes.Load() != 1 || h.stdin.reads.Load() != 0) {
				t.Fatalf("input closes=%d reads=%d, want 1/0", h.stdin.closes.Load(), h.stdin.reads.Load())
			}
			if len(h.applyCalls()) != 0 {
				t.Fatal("nil dependency reached the applier")
			}
		})
	}
}

func TestRunAuthorizedProbeSystemdUpgradeHelperRefusesBeforeChallenge(t *testing.T) {
	for name, tc := range map[string]struct {
		mutate func(*supgHarness)
		want   error
	}{
		"authority unavailable": {mutate: func(h *supgHarness) {
			h.keyFn = func(context.Context) ([32]byte, error) { return [32]byte{}, domain.ErrProbeArtifactStorage }
		}, want: domain.ErrProbeArtifactStorage},
		"authority zero key": {mutate: func(h *supgHarness) {
			h.keyFn = func(context.Context) ([32]byte, error) { return [32]byte{}, nil }
		}, want: domain.ErrProbeBinaryStageWriteUnavailable},
		"host keys unavailable": {mutate: func(h *supgHarness) {
			h.hostKeysFn = func(context.Context) ([]string, error) { return nil, domain.ErrProbeArtifactStorage }
		}, want: domain.ErrProbeArtifactStorage},
		"host keys empty": {mutate: func(h *supgHarness) {
			h.hostKeysFn = func(context.Context) ([]string, error) { return nil, nil }
		}, want: domain.ErrProbeBinaryStageWriteUnavailable},
		"entropy short": {mutate: func(h *supgHarness) {
			h.entropy = bytes.NewReader([]byte{1, 2, 3})
		}, want: domain.ErrProbeBinaryStageWriteUnavailable},
		"entropy zero nonce": {mutate: func(h *supgHarness) {
			h.entropy = bytes.NewReader(make([]byte, 64))
		}, want: domain.ErrProbeBinaryStageWriteUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			h := newSupgHarness(t)
			tc.mutate(h)
			h.wantRefusedPreChallenge(h.run(h.args().ctx, nil), tc.want)
		})
	}
	t.Run("canceled context", func(t *testing.T) {
		h := newSupgHarness(t)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		h.wantRefusedPreChallenge(h.run(ctx, nil), context.Canceled)
		if h.keyCalls.Load() != 0 || h.hostKeyCalls.Load() != 0 {
			t.Fatal("a canceled helper consulted the authority or host keys")
		}
	})
}

func TestRunAuthorizedProbeSystemdUpgradeHelperVerifiesGrantedSwitch(t *testing.T) {
	h := newSupgHarness(t)
	wantChallenge := h.challengeLine()
	h.wantSwitched(true)
	first := h.out.attemptsCopy()[0]
	if !bytes.Equal(first, wantChallenge) {
		t.Fatal("the first stdout write is not the canonical challenge line")
	}
	if keyID, nonce, err := provisioning.ParseProbeBinaryStageChallengeLine(first); err != nil ||
		keyID != h.keys.id || nonce != h.nonce {
		t.Fatalf("challenge does not name the trusted authority and its fresh nonce (err %v)", err)
	}
	if h.keyCalls.Load() != 1 || h.hostKeyCalls.Load() != 1 {
		t.Fatalf("authority loads=%d host-key loads=%d, want one each", h.keyCalls.Load(), h.hostKeyCalls.Load())
	}
}

func TestRunAuthorizedProbeSystemdUpgradeHelperRollsBackWithoutConfirmation(t *testing.T) {
	h := newSupgHarness(t)
	h.wantSwitched(false)
}

// TestRunAuthorizedProbeSystemdUpgradeHelperRefusesWrongOrStaleGrants covers a
// wrong authority key, a grant for a previous attempt's nonce (an expired
// grant), a grant bound to an older helper build, a tampered signature, a grant
// for another intent, a frame naming a foreign host key and a frame whose helper
// pin cannot apply the release. Every case must declare not_started and must
// never apply.
func TestRunAuthorizedProbeSystemdUpgradeHelperRefusesWrongOrStaleGrants(t *testing.T) {
	otherKey := authzNewKeys(t, "systemd-upgrade-foreign")
	otherIntent := supgIntent(t)
	otherIntent.BaselineGeneration++
	if !otherIntent.Valid() {
		t.Fatal("variant intent is invalid")
	}
	oldHelper := supgHelperPin("amd64")
	oldHelper.Size = 4096

	for name, build := range map[string]func(h *supgHarness){
		"wrong authority key": func(h *supgHarness) {
			h.grant = supgGrantFrame(t, supgSignGrant(t, otherKey, h.intent, h.helper, h.nonce))
		},
		"expired grant nonce": func(h *supgHarness) {
			h.grant = supgGrantFrame(t, supgSignGrant(t, h.keys, h.intent, h.helper, authzNonce("previous-attempt")))
		},
		"old helper build": func(h *supgHarness) {
			// The frame names the previous helper build while the grant was
			// signed for the build this host now runs.
			h.frame = supgFrame(t, h.intent, oldHelper)
			h.grant = supgGrantFrame(t, supgSignGrant(t, h.keys, h.intent, h.helper, h.nonce))
		},
		"tampered signature": func(h *supgHarness) {
			h.grant[len(h.grant)-1] ^= 0xff
		},
		"grant for another intent": func(h *supgHarness) {
			h.grant = supgGrantFrame(t, supgSignGrant(t, h.keys, otherIntent, h.helper, h.nonce))
		},
		"foreign host key": func(h *supgHarness) {
			h.hostKeysFn = func(context.Context) ([]string, error) { return []string{supgOtherFingerprint()}, nil }
		},
		"old helper architecture": func(h *supgHarness) {
			// The codec refuses to build such a frame, so the wire bytes are
			// rewritten in place: the canonical JSON field has the same length.
			frame := bytes.Replace(h.frame, []byte(`"helper_architecture":"amd64"`), []byte(`"helper_architecture":"arm64"`), 1)
			if bytes.Equal(frame, h.frame) {
				t.Fatal("fixture frame has no helper_architecture field to rewrite")
			}
			h.frame = frame
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newSupgHarness(t)
			build(h)
			h.setStream(bytes.Join([][]byte{h.frame, h.grant, h.payload}, nil))
			h.wantDeclared(provisioning.ProbeSystemdUpgradeNotStarted)
			if h.stdin.consumed.Load() == 0 {
				t.Fatal("the helper never read the framed request")
			}
			if h.stdin.closes.Load() != 1 {
				t.Fatalf("stdin closed %d times, want 1", h.stdin.closes.Load())
			}
		})
	}
}

// TestRunAuthorizedProbeSystemdUpgradeHelperDeclaresOnlyFixedOutcomes proves an
// applier cannot invent a state: anything outside the four fixed values becomes
// the terminal unknown line, including a "verified" claim the hub never saw.
func TestRunAuthorizedProbeSystemdUpgradeHelperDeclaresOnlyFixedOutcomes(t *testing.T) {
	for _, invented := range []string{"verified_lost_ack", "systemd_upgrade_verified", "", "rolledBack"} {
		t.Run("invented "+invented, func(t *testing.T) {
			h := newSupgHarness(t)
			h.applyFn = func(context.Context, domain.ProbeUpgradeIntent, domain.ProbeBinaryPin, io.Reader, func(context.Context) bool) string {
				return invented
			}
			h.wantDeclared(provisioning.ProbeSystemdUpgradeUnknown)
		})
	}
}

// TestRunAuthorizedProbeSystemdUpgradeHelperLostTerminalAcknowledgement covers a
// helper that applied the switch but could not deliver the outcome line: the hub
// observes no terminal line and a nonzero exit, so the attempt stays unknown.
func TestRunAuthorizedProbeSystemdUpgradeHelperLostTerminalAcknowledgement(t *testing.T) {
	h := newSupgHarness(t)
	h.out.script = func(call int, p []byte) (int, error) {
		if call == 3 {
			return 0, io.ErrShortWrite
		}
		return len(p), nil
	}
	if code := h.run(h.args().ctx, nil); code != 1 {
		t.Fatalf("code=%d, want exit 1 without a terminal line", code)
	}
	if got := h.stderr.String(); got != domain.ErrProbeBinaryStageWriteUnknown.Error()+"\n" {
		t.Fatalf("stderr %q, want the fixed unknown sentinel", got)
	}
	h.wantNoLeak()
	want := append(h.challengeLine(), provisioning.EncodeProbeSystemdUpgradeSwitchedLine()...)
	if got := h.out.Bytes(); !bytes.Equal(got, want) {
		t.Fatal("stdout must stop at the switched line when the outcome line is lost")
	}
	if calls := h.applyCalls(); len(calls) != 1 || !calls[0].confirmUsed {
		t.Fatal("the switch must have reached the confirmation exchange")
	}
}

// TestRunAuthorizedProbeSystemdUpgradeHelperTruncatedPayload proves a short
// pinned payload is declared unknown rather than verified or rolled back, and
// that the switched line was already on the wire when that happened.
func TestRunAuthorizedProbeSystemdUpgradeHelperTruncatedPayload(t *testing.T) {
	h := newSupgHarness(t)
	h.setStream(bytes.Join([][]byte{h.frame, h.grant, h.payload[:len(h.payload)/2]}, nil))
	if code := h.run(h.args().ctx, nil); code != 0 || h.stderr.Len() != 0 {
		t.Fatalf("code=%d stderr=%q, want exit 0 with silent stderr", code, h.stderr.String())
	}
	want := bytes.Join([][]byte{
		h.challengeLine(),
		provisioning.EncodeProbeSystemdUpgradeSwitchedLine(),
		provisioning.EncodeProbeSystemdUpgradeStateLine(provisioning.ProbeSystemdUpgradeUnknown),
	}, nil)
	if got := h.out.Bytes(); !bytes.Equal(got, want) {
		t.Fatalf("stdout %q, want the challenge, the switched line and the unknown line", got)
	}
	calls := h.applyCalls()
	if len(calls) != 1 {
		t.Fatalf("applier ran %d times, want exactly once", len(calls))
	}
	if bytes.Equal(calls[0].payload, h.payload) {
		t.Fatal("fixture stream delivered the whole payload despite the truncation")
	}
}
