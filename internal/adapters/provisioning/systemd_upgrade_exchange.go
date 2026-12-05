package provisioning

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

const (
	// systemdUpgradeStdoutMax bounds every byte the helper may ever write
	// back: one fixed challenge line, one switched line and one terminal
	// state line. Anything else fails the call instead of being kept.
	systemdUpgradeStdoutMax = ProbeBinaryStageChallengeLineSize + 2*MaxProbeSystemdUpgradeLineSize
	// systemdUpgradeConsumeMinBudget is the least remaining per-call budget
	// with which the one-shot journal attempt is consumed. Less refuses
	// not_started instead of spending an attempt that cannot be delivered.
	systemdUpgradeConsumeMinBudget = 60 * time.Second
)

// systemdUpgradeCall owns one Apply call: one authenticated SSH session, the
// fixed duplex exchange of systemd_upgrade_frame.go and every local resource
// of that call. It holds no authority of its own: the caller's consume and
// confirm callbacks are the only journal and session authorities, and each is
// invoked at most once.
//
// Wire order, identical on both ends:
//
//	help -> one canonical challenge line (authority key id, fresh nonce)
//	hub    consume(nonce) once, then sign, then PHXUPG1 frame + PHXGRT2 grant
//	hub  -> exactly Target.Size pinned release bytes, no trailer
//	help -> switched line once the payload arrived and the switch is next
//	help   restart, then ask the hub for the decision
//	hub    confirm() its own new authenticated session, then commit/rollback
//	help -> exactly one terminal state line, then exit
//	hub    real stdin EOF, normal exit 0, joined local resources
type systemdUpgradeCall struct {
	ctx    context.Context
	tctx   context.Context
	intent domain.ProbeUpgradeIntent
	helper domain.ProbeBinaryPin
	signer *Ed25519ProbeStageGrantSigner
	// artifact is the borrowed, already verified local release file. The
	// transport owns and closes it; a call only reads it.
	artifact io.ReadCloser
	consume  func(context.Context, [32]byte) error
	confirm  func(context.Context) error

	conn         net.Conn
	client       *ssh.Client
	session      *ssh.Session
	stdin        io.WriteCloser
	stdout       *systemdUpgradeBoundedReader
	stderr       *stageSendBounded
	stop         func() bool
	cancelJoined chan struct{}

	// trustRejected reports a host-key rejection during the handshake, which
	// executed nothing; the transport may retry it once. attempted reports
	// the one fixed exec request, and stdinStarted the first request byte.
	trustRejected bool
	attempted     bool
	stdinStarted  bool
	eofSent       bool

	waitOnce sync.Once
	waitErr  error
	joinOnce sync.Once
}

// run performs the whole call, joins every local resource and returns exactly
// one of the four fixed outcomes. Before the first stdin byte nothing can have
// been applied, so every failure there is not_started; from the first request
// byte on, every failure without a helper-declared state is unknown.
func (c *systemdUpgradeCall) run(insp *SSHHostInspector) (state string) {
	if c == nil || insp == nil || insp.signer == nil || insp.trust == nil || c.signer == nil || c.signer.PublicKey() == ([32]byte{}) ||
		imageSnapshotNil(c.ctx) || imageSnapshotNil(c.tctx) || imageSnapshotNil(c.artifact) ||
		imageSnapshotNil(c.consume) || imageSnapshotNil(c.confirm) ||
		!c.intent.Valid() || !helperBindable(c.intent, c.helper) {
		return ProbeSystemdUpgradeNotStarted
	}
	frame, err := EncodeProbeSystemdUpgradeFrame(c.intent, c.helper)
	if err != nil {
		return ProbeSystemdUpgradeNotStarted
	}
	state = ProbeSystemdUpgradeNotStarted
	defer func() {
		if joinErr := c.join(); joinErr != nil && state != ProbeSystemdUpgradeNotStarted {
			// A definite failure to join local resources never resolves an
			// effect that may have happened.
			state = ProbeSystemdUpgradeUnknown
			return
		}
		if (state == ProbeSystemdUpgradeVerified || state == ProbeSystemdUpgradeRolledBack) &&
			(c.ctx.Err() != nil || c.tctx.Err() != nil) {
			// Context revocation never acknowledges a definite outcome.
			state = ProbeSystemdUpgradeUnknown
		}
	}()
	if err := c.connect(insp); err != nil {
		return c.outcome("")
	}
	return c.exchange(frame)
}

// connect dials only a numeric permitted address, verifies the pinned host key
// before client authentication and prepares the fixed session streams. A
// cancellation closes the transport first, which also unblocks every read and
// write of the exchange.
func (c *systemdUpgradeCall) connect(insp *SSHHostInspector) error {
	address := c.intent.Stage.Identity.Host.Address
	conn, err := insp.connect(c.tctx, address)
	if err != nil {
		return err
	}
	c.conn = conn
	c.stop = context.AfterFunc(c.tctx, func() {
		defer close(c.cancelJoined)
		_ = conn.Close()
	})
	deadline, _ := c.tctx.Deadline()
	if err := conn.SetDeadline(deadline); err != nil {
		return domain.ErrProbeSSHConnect
	}
	trustRejected := false
	config := &ssh.ClientConfig{
		User:              c.intent.Stage.Identity.Host.User,
		Auth:              []ssh.AuthMethod{ssh.PublicKeys(insp.signer)},
		HostKeyAlgorithms: insp.hostKeyAlgorithms(address),
		HostKeyCallback: func(name string, addr net.Addr, key ssh.PublicKey) error {
			if err := insp.trust(name, addr, key); err != nil {
				trustRejected = true
				return domain.ErrProbeSSHTrust
			}
			return nil
		},
	}
	cc, channels, requests, err := ssh.NewClientConn(conn, address, config)
	if err != nil {
		if trustRejected {
			c.trustRejected = true
			return domain.ErrProbeSSHTrust
		}
		return domain.ErrProbeSSHConnect
	}
	c.client = ssh.NewClient(cc, channels, requests)
	session, err := c.client.NewSession()
	if err != nil {
		return domain.ErrProbeSSHConnect
	}
	c.session = session
	if c.stdin, err = session.StdinPipe(); err != nil {
		return domain.ErrProbeSSHConnect
	}
	stdout, err := session.StdoutPipe()
	if err != nil {
		return domain.ErrProbeSSHConnect
	}
	c.stdout = &systemdUpgradeBoundedReader{r: stdout, max: systemdUpgradeStdoutMax}
	c.stderr = &stageSendBounded{max: systemdUpgradeStderrMax, abort: func() { _ = conn.Close() }}
	session.Stderr = c.stderr
	return nil
}

// exchange runs the fixed duplex protocol once. Only this function writes
// stdin bytes, and it never reads a helper line it does not expect.
func (c *systemdUpgradeCall) exchange(frame []byte) string {
	if err := c.tctx.Err(); err != nil {
		return c.outcome("")
	}
	c.attempted = true
	if err := c.session.Start(SSHProbeSystemdUpgradeCommand); err != nil {
		return c.outcome("")
	}
	// The helper emits its challenge before it reads any request byte, so the
	// one-shot journal attempt is consumed before the first stdin byte.
	challenge, err := c.readChallenge()
	if err != nil {
		return c.outcome("")
	}
	keyID, nonce, err := ParseProbeBinaryStageChallengeLine(challenge)
	if err != nil || subtle.ConstantTimeCompare([]byte(keyID), []byte(domain.ProbeBinaryStageAuthorityKeyID(c.signer.PublicKey()))) != 1 {
		return c.outcome("")
	}
	// Never consume a one-shot journal attempt without time to deliver it.
	if deadline, ok := c.tctx.Deadline(); !ok || time.Until(deadline) < systemdUpgradeConsumeMinBudget {
		return c.outcome("")
	}
	if err := c.consume(c.tctx, nonce); err != nil {
		// Nothing beyond the frame reached the helper, so no effect exists.
		return c.outcome("")
	}
	if err := c.tctx.Err(); err != nil {
		return c.outcome("")
	}
	signature, err := c.signer.SignSystemdUpgradeGrant(c.tctx, c.intent, c.helper, nonce)
	if err != nil {
		return c.outcome("")
	}
	grant, err := EncodeProbeSystemdUpgradeGrantFrame(signature)
	if err != nil {
		return c.outcome("")
	}
	// The frame and the grant are the first request bytes: from here on every
	// failure without a helper-declared state is unknown.
	if err := c.write(frame); err != nil {
		return c.outcome("")
	}
	if err := c.write(grant); err != nil {
		return c.outcome("")
	}
	if err := c.streamPayload(); err != nil {
		return c.outcome("")
	}
	line, err := c.readLine()
	if err != nil {
		return c.outcome("")
	}
	if !IsProbeSystemdUpgradeSwitchedLine(line) {
		// A terminal line before the decision may only refuse or already
		// report the restored previous release. A "verified" claim here would
		// name a session the hub never confirmed.
		declared, perr := ParseProbeSystemdUpgradeStateLine(line)
		switch {
		case perr == nil && declared == ProbeSystemdUpgradeNotStarted:
			return c.finishDeclared(declared)
		case perr == nil && declared == ProbeSystemdUpgradeRolledBack:
			return c.finishDeclared(declared)
		default:
			return c.outcome(ProbeSystemdUpgradeUnknown)
		}
	}
	// The new bytes are live but not kept: the hub's own new authenticated
	// session is the only authority that may commit them.
	commit := c.confirm(c.tctx) == nil
	if err := c.tctx.Err(); err != nil {
		return c.outcome("")
	}
	reply := EncodeProbeSystemdUpgradeRollbackLine()
	if commit {
		reply = EncodeProbeSystemdUpgradeCommitLine()
	}
	if err := c.write(reply); err != nil {
		return c.outcome("")
	}
	line, err = c.readLine()
	if err != nil {
		return c.outcome("")
	}
	declared, perr := ParseProbeSystemdUpgradeStateLine(line)
	if perr != nil || declared == ProbeSystemdUpgradeUnknown {
		return c.outcome(ProbeSystemdUpgradeUnknown)
	}
	if (commit && declared != ProbeSystemdUpgradeVerified) || (!commit && declared != ProbeSystemdUpgradeRolledBack) {
		// A contradictory report is never resolved to a definite state.
		return c.outcome(ProbeSystemdUpgradeUnknown)
	}
	return c.finishDeclared(declared)
}

func (c *systemdUpgradeCall) finishDeclared(declared string) string {
	// The helper exits after its state line; only real EOF and a normal exit
	// status 0 make the receipt usable.
	if err := c.tctx.Err(); err != nil {
		return ProbeSystemdUpgradeUnknown
	}
	if err := c.stdin.Close(); err != nil && !errors.Is(err, io.EOF) {
		return ProbeSystemdUpgradeUnknown
	}
	c.eofSent = true
	var extra [1]byte
	if n, err := c.stdout.Read(extra[:]); n != 0 || err != io.EOF {
		return ProbeSystemdUpgradeUnknown
	}
	if err := c.wait(); err != nil {
		return ProbeSystemdUpgradeUnknown
	}
	if c.stderrExceeded() {
		return ProbeSystemdUpgradeUnknown
	}
	return c.outcome(declared)
}

// write sends exactly p and crosses the first-stdin-byte boundary before the
// attempt, so a partial write is never mistaken for "nothing was sent".
func (c *systemdUpgradeCall) write(p []byte) error {
	if len(p) == 0 {
		return errProbeSystemdUpgradeProtocol
	}
	if err := c.tctx.Err(); err != nil {
		return err
	}
	c.stdinStarted = true
	return stageSendWriteAll(c.stdin, p)
}

// readChallenge reads the one fixed challenge line. Its length is fixed, so it
// is read exactly rather than scanned for a terminator.
func (c *systemdUpgradeCall) readChallenge() ([]byte, error) {
	if err := c.tctx.Err(); err != nil {
		return nil, err
	}
	line := make([]byte, ProbeBinaryStageChallengeLineSize)
	if _, err := io.ReadFull(c.stdout, line); err != nil {
		return nil, errProbeSystemdUpgradeProtocol
	}
	if line[len(line)-1] != '\n' {
		return nil, errProbeSystemdUpgradeProtocol
	}
	if err := c.tctx.Err(); err != nil {
		return nil, err
	}
	return line, nil
}

// readLine reads one bounded protocol line after the challenge.
func (c *systemdUpgradeCall) readLine() ([]byte, error) {
	if err := c.tctx.Err(); err != nil {
		return nil, err
	}
	line, err := ReadProbeSystemdUpgradeLine(c.stdout)
	if err != nil {
		return nil, err
	}
	if err := c.tctx.Err(); err != nil {
		return nil, err
	}
	return line, nil
}

// streamPayload sends exactly the pinned target bytes and requires a real EOF
// from the owned local file before the helper may report progress.
func (c *systemdUpgradeCall) streamPayload() error {
	if imageSnapshotNil(c.artifact) || !c.intent.Target.Valid() {
		return errProbeSystemdUpgradeProtocol
	}
	hash := sha256.New()
	buf := make([]byte, systemdUpgradeCopyBuf)
	var written int64
	empty := 0
	confirmed := false
	for written < c.intent.Target.Size {
		if err := c.tctx.Err(); err != nil {
			return err
		}
		want := c.intent.Target.Size - written
		if want > int64(len(buf)) {
			want = int64(len(buf))
		}
		n, readErr := c.artifact.Read(buf[:want])
		if n < 0 || int64(n) > want {
			return errProbeSystemdUpgradeProtocol
		}
		if n == 0 && readErr == nil {
			if empty++; empty >= stageSendMaxEmpty {
				return errProbeSystemdUpgradeProtocol
			}
			continue
		}
		empty = 0
		if n > 0 {
			if err := c.write(buf[:n]); err != nil {
				return err
			}
			_, _ = hash.Write(buf[:n])
			written += int64(n)
		}
		if readErr != nil {
			if stageSendTerminal(readErr, io.EOF) {
				confirmed = true
				break
			}
			return errProbeSystemdUpgradeProtocol
		}
	}
	if written != c.intent.Target.Size {
		return errProbeSystemdUpgradeProtocol
	}
	var extra [1]byte
	for attempts := 0; !confirmed && attempts < stageSendMaxEmpty; attempts++ {
		if err := c.tctx.Err(); err != nil {
			return err
		}
		n, readErr := c.artifact.Read(extra[:])
		if n < 0 || n > len(extra) {
			return errProbeSystemdUpgradeProtocol
		}
		if n > 0 {
			return errProbeSystemdUpgradeProtocol
		}
		if readErr == nil {
			continue
		}
		if stageSendTerminal(readErr, io.EOF) {
			confirmed = true
			break
		}
		return errProbeSystemdUpgradeProtocol
	}
	if !confirmed {
		return errProbeSystemdUpgradeProtocol
	}
	if hex.EncodeToString(hash.Sum(nil)) != c.intent.Target.SHA256 {
		return errProbeSystemdUpgradeProtocol
	}
	return nil
}

// wait runs the SSH library Wait exactly once.
func (c *systemdUpgradeCall) wait() error {
	if c.session == nil {
		return domain.ErrProbeSSHConnect
	}
	c.waitOnce.Do(func() { c.waitErr = c.session.Wait() })
	return c.waitErr
}

// stderrExceeded reports helper stderr above the fixed bound.
func (c *systemdUpgradeCall) stderrExceeded() bool {
	return c.stderr != nil && c.stderr.exceeded()
}

// outcome collapses one failure to the one truthful state: a helper-declared
// state wins, then "nothing was sent yet" is not_started, and everything else
// is unknown.
func (c *systemdUpgradeCall) outcome(declared string) string {
	switch declared {
	case ProbeSystemdUpgradeVerified, ProbeSystemdUpgradeRolledBack, ProbeSystemdUpgradeNotStarted, ProbeSystemdUpgradeUnknown:
		return declared
	}
	if !c.stdinStarted {
		return ProbeSystemdUpgradeNotStarted
	}
	return ProbeSystemdUpgradeUnknown
}

// join closes and joins every local transport resource exactly once. On
// failure the transport is closed before any normal stdin EOF, so cleanup
// cannot send another request byte; SSH disconnect may still close remote
// stdin and that uncertainty is preserved, never resolved.
func (c *systemdUpgradeCall) join() error {
	var closeErr error
	c.joinOnce.Do(func() {
		if !c.eofSent && c.conn != nil {
			_ = c.conn.Close()
		}
		if c.session != nil {
			_ = c.session.Close()
		}
		if c.client != nil {
			_ = c.client.Close()
		}
		if c.conn != nil {
			_ = c.conn.Close()
		}
		if !c.eofSent && c.stdin != nil {
			_ = c.stdin.Close()
		}
		if c.session != nil {
			if err := c.wait(); err != nil && !c.eofSent {
				closeErr = errors.Join(closeErr, err)
			}
		}
		if c.client != nil {
			_ = c.client.Wait()
		}
		if c.stop != nil && !c.stop() && c.cancelJoined != nil {
			<-c.cancelJoined
		}
	})
	if closeErr != nil && !c.eofSent {
		return closeErr
	}
	return nil
}

// systemdUpgradeBoundedReader fails instead of buffering more than max bytes
// of helper output, so a helper that writes more than the fixed protocol lines
// cannot exhaust local memory.
type systemdUpgradeBoundedReader struct {
	r   io.Reader
	max int
	n   int
}

func (b *systemdUpgradeBoundedReader) Read(p []byte) (int, error) {
	if b == nil || b.r == nil {
		return 0, errProbeSystemdUpgradeProtocol
	}
	if b.n >= b.max {
		return 0, errProbeSystemdUpgradeProtocol
	}
	if len(p) > b.max-b.n {
		p = p[:b.max-b.n]
	}
	if len(p) == 0 {
		return 0, nil
	}
	n, err := b.r.Read(p)
	if n < 0 || n > len(p) {
		return 0, errProbeSystemdUpgradeProtocol
	}
	b.n += n
	return n, err
}
