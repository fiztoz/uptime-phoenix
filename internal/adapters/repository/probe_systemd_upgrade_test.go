package repository_test

import (
	"bytes"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

// The upgrade journal is exercised through the real production fixtures: an
// install driven to resources_ready by the install journal, an activation driven
// to active by the activation journal, and a live enrolled probe whose
// connection, stream, session and reported build come from the connector store.
const (
	m8UpgHubID         = probeRegistryID2
	m8UpgEnrollmentID  = "55555555-5555-4555-8555-555555555555"
	m8UpgRuntimeOwner  = "66666666-6666-4666-8666-666666666666"
	m8UpgProbeKey      = "upgrade-edge"
	m8UpgForeignStream = "77777777-7777-4777-8777-777777777777"
)

// m8UpgradeID is one canonical operation id per attempted upgrade.
func m8UpgradeID(n int) string {
	return fmt.Sprintf("f00d%04d-f00d-4f00-8f00-%012x", n, n)
}

// m8UpgradeNonce is a non-zero one-use helper challenge.
func m8UpgradeNonce(seed byte) [32]byte {
	var nonce [32]byte
	for i := range nonce {
		nonce[i] = seed + byte(i)
	}
	return nonce
}

// m8UpgradePin is a canonical newer release pin.
func m8UpgradePin(version string, size int64, sha byte) domain.ProbeBinaryPin {
	return domain.ProbeBinaryPin{Version: version, Architecture: "amd64", SHA256: strings.Repeat(string(sha), 64), Size: size}
}

// m8UpgEnv is one isolated engine fixture with a managed, live systemd probe.
type m8UpgEnv struct {
	*m8ActEnv
	store       *repository.ProbeUpgradeStore
	connections *repository.ProbeConnectorStore
	install     string
	probeID     string
	streamID    string
	fingerprint string
	previous    domain.ProbeBinaryPin
	target      domain.ProbeBinaryPin
	stage       domain.ProbeBinaryStageIntent
	lease       domain.ProbeConnectorLease
}

func newM8UpgEnv(t *testing.T, engine string) *m8UpgEnv {
	t.Helper()
	e := &m8UpgEnv{m8ActEnv: newM8ActEnv(t, engine), install: m8InstallOp1}
	e.store = repository.NewProbeUpgradeStore(e.f.db)
	e.connections = repository.NewProbeConnectorStore(e.f.db)
	identity := m8ActIdentity(e.install)
	// The install journal reaches resources_ready with the artifact directory
	// applied, which is the only staging receipt an upgrade may derive from.
	e.installReady(e.install)
	e.create(e.install, m8InstallOwnerA)
	e.begin(e.install, m8InstallOwnerA)
	if a := e.advance(e.install, len(m8ActKinds)); a.State != domain.ProbeActivationActive {
		t.Fatalf("fixture activation must be active: %+v", a)
	}
	facts := m8ActFacts(e.install)
	e.probeID, e.streamID = facts.ProbeID, facts.StreamID
	e.fingerprint = identity.Install.ClientKeyFingerprint
	e.previous = identity.Install.Binary
	e.target = m8UpgradePin("1.3.0", 200, 'd')
	e.stage = domain.ProbeBinaryStageIntent{Identity: identity.Install, OwnerID: m8InstallOwnerA, AttemptID: m8ActInstallAttempt(e.install, 2)}
	e.f.remote(t, e.probeID, m8UpgProbeKey)
	now := time.Now().UTC()
	if _, err := repository.NewProbeInstallationStore(e.f.db).Initialize(t.Context(), domain.ProbeInstallation{
		HubID: m8UpgHubID, KeyHash: strings.Repeat("e", 64), ProtocolFloor: 1, AuthorityEpoch: 1,
		CreatedAt: now, UpdatedAt: now,
	}, nil); err != nil {
		t.Fatalf("initialize hub installation: %v", err)
	}
	e.lease = e.dial(e.previous.Version)
	return e
}

// connection is the enrollment identity the probe was issued for.
func (e *m8UpgEnv) connection() domain.ProbeConnection {
	return domain.ProbeConnection{
		ProbeCredentialMetadata: domain.ProbeCredentialMetadata{
			HubID: m8UpgHubID, ProbeID: e.probeID, StreamID: e.streamID, EnrollmentID: m8UpgEnrollmentID,
			CredentialVersion: 1, Endpoint: "wss://edge.example/ws/probe/v1", Fingerprint: strings.Repeat("a", 64),
		},
		ProtectedCredential: bytes.Repeat([]byte{7}, 40),
		State:               "prepared",
		PreparedAt:          time.Now().UTC(),
	}
}

// dial prepares and activates the enrollment connection, takes the first
// connector generation and reports the build that session is running.
func (e *m8UpgEnv) dial(version string) domain.ProbeConnectorLease {
	e.t.Helper()
	if _, err := e.connections.PrepareConnection(e.t.Context(), e.connection()); err != nil {
		e.t.Fatalf("prepare connection: %v", err)
	}
	if err := e.connections.ActivateConnection(e.t.Context(), e.probeID, m8UpgEnrollmentID, 1, time.Now().UTC()); err != nil {
		e.t.Fatalf("activate connection: %v", err)
	}
	return e.acquire(version)
}

// acquire takes a newer connector generation and reports its build.
func (e *m8UpgEnv) acquire(version string) domain.ProbeConnectorLease {
	e.t.Helper()
	lease, err := e.connections.AcquireConnector(e.t.Context(), e.probeID, m8UpgRuntimeOwner)
	if err != nil {
		e.t.Fatalf("acquire connector: %v", err)
	}
	if err := e.connections.SetConnectorConnected(e.t.Context(), lease, true); err != nil {
		e.t.Fatalf("connect generation %d: %v", lease.Generation, err)
	}
	e.lease = lease
	e.report(version)
	return lease
}

// reconnect models the upgrade restart: the previous session is released, a
// newer generation connects and reports the build it actually runs.
func (e *m8UpgEnv) reconnect(version string) {
	e.t.Helper()
	if err := e.connections.ReleaseConnector(e.t.Context(), e.lease); err != nil {
		e.t.Fatalf("release generation %d: %v", e.lease.Generation, err)
	}
	e.acquire(version)
}

// report refreshes the running-version evidence of the live session. Contact
// never moves backward, so the fixture rewinds it before every frame.
func (e *m8UpgEnv) report(version string) {
	e.t.Helper()
	if _, err := e.f.db.ExecContext(e.t.Context(), "UPDATE probe_sessions SET last_contact_at = ? WHERE probe_id = ?", time.Now().Add(-time.Minute).Unix(), e.probeID); err != nil {
		e.t.Fatalf("rewind contact: %v", err)
	}
	running := domain.ProbeRunningVersion{AgentVersion: version, StreamID: e.streamID, Generation: e.lease.Generation}
	if err := e.connections.RecordConnectorContact(e.t.Context(), e.lease, domain.ProbeQueueReport{Running: running}); err != nil {
		e.t.Fatalf("report build %s on generation %d: %v", version, e.lease.Generation, err)
	}
}

// request is one admin-confirmed upgrade request over the original install.
func (e *m8UpgEnv) request(n int, target domain.ProbeBinaryPin) domain.ProbeUpgradeStart {
	return domain.ProbeUpgradeStart{
		UpgradeID: m8UpgradeID(n), OwnerID: m8InstallOwnerA, ProbeID: e.probeID,
		ClientFingerprint: e.fingerprint, RequestedBy: m8InstallActor, Target: target,
	}
}

// start admits one upgrade through the production journal.
func (e *m8UpgEnv) start(n int) (*domain.ProbeUpgradeOperation, bool) {
	e.t.Helper()
	op, fresh, err := e.store.Start(e.t.Context(), e.request(n, e.target))
	if err != nil {
		e.t.Fatalf("start upgrade %d: %v", n, err)
	}
	if op == nil {
		e.t.Fatalf("start upgrade %d returned no receipt", n)
	}
	return op, fresh
}

// state reads the raw durable state of one upgrade row.
func (e *m8UpgEnv) state(n int) string {
	e.t.Helper()
	var state string
	if err := e.f.db.NewRaw("SELECT state FROM probe_systemd_upgrades WHERE upgrade_id = ?", m8UpgradeID(n)).Scan(e.t.Context(), &state); err != nil {
		e.t.Fatalf("read state %d: %v", n, err)
	}
	return state
}

// rows asserts the durable row count of the upgrade journal.
func (e *m8UpgEnv) rows(want int) {
	e.t.Helper()
	count, err := e.f.db.NewSelect().Table("probe_systemd_upgrades").Count(e.t.Context())
	if err != nil {
		e.t.Fatalf("count upgrades: %v", err)
	}
	if int(count) != want {
		e.t.Fatalf("upgrade rows = %d, want %d", count, want)
	}
}

// expire rewinds one upgrade's deadline into the past without touching its
// state, so the next journal call has to reconcile a cold grant.
func (e *m8UpgEnv) expire(n int) {
	e.t.Helper()
	if _, err := e.f.db.ExecContext(e.t.Context(), "UPDATE probe_systemd_upgrades SET deadline_us = ? WHERE upgrade_id = ?", time.Now().Add(-time.Hour).UnixMicro(), m8UpgradeID(n)); err != nil {
		e.t.Fatalf("expire upgrade %d: %v", n, err)
	}
}

// pin resolves the effective runtime pin through the original install.
func (e *m8UpgEnv) pin() (domain.ProbeBinaryPin, error) {
	return e.store.EffectiveRuntimePin(e.t.Context(), e.stage)
}

// pinOK asserts the effective runtime pin is the given release.
func (e *m8UpgEnv) pinOK(version string) {
	e.t.Helper()
	pin, err := e.pin()
	if err != nil {
		e.t.Fatalf("effective runtime pin: %v", err)
	}
	if pin.Version != version || pin.Architecture != "amd64" || !pin.Valid() {
		e.t.Fatalf("effective runtime pin = %+v, want release %s", pin, version)
	}
}

// upgradeTarget installs a new previous/target pair for a repeat upgrade, the
// way a verified upgrade becomes the next baseline.
func (e *m8UpgEnv) upgradeTarget(version string, size int64, sha byte) {
	e.previous, e.target = e.target, m8UpgradePin(version, size, sha)
}

func m8UpgCheckOp(t *testing.T, op *domain.ProbeUpgradeOperation, n int, previous, target domain.ProbeBinaryPin) {
	t.Helper()
	if !op.Intent.Valid() {
		t.Fatalf("stored intent is not valid: %+v", op.Intent)
	}
	if op.Intent.UpgradeID != m8UpgradeID(n) || op.Intent.OwnerID != m8InstallOwnerA ||
		op.Intent.RequestedBy != m8InstallActor || op.Intent.Previous != previous || op.Intent.Target != target {
		t.Fatalf("upgrade %d intent: %+v", n, op.Intent)
	}
	if op.Deadline.Location() != time.UTC || op.Deadline.Nanosecond()%1000 != 0 {
		t.Fatalf("upgrade %d deadline is not a UTC microsecond value: %v", n, op.Deadline)
	}
}

// TestProbeSystemdUpgradeStore proves the manual systemd upgrade journal on both
// engines through the production install, activation and connector fixtures:
// admission only over a live enrolled generation, immutable retries, one-use
// consumption, a newer connected generation on the target build, the verified
// receipt and its effective pin, repeat upgrades, cleanup exclusion, and the
// honest expiry semantics of a queued grant versus an issued one.
// MariaDB subtests require TEST_MARIADB_DSN; a skip establishes nothing about
// InnoDB and the real-engine gate must execute and count it.
func TestProbeSystemdUpgradeStore(t *testing.T) {
	for _, engine := range []string{"sqlite", "mariadb"} {
		t.Run(engine, func(t *testing.T) {
			t.Run("StartFences", func(t *testing.T) { testUpgradeStartFences(t, newM8UpgEnv(t, engine)) })
			t.Run("VerifiedLifecycle", func(t *testing.T) { testUpgradeLifecycle(t, newM8UpgEnv(t, engine)) })
			t.Run("CleanupExclusion", func(t *testing.T) { testUpgradeCleanupExclusion(t, newM8UpgEnv(t, engine)) })
			t.Run("ConcurrentAdmission", func(t *testing.T) {
				e := newM8UpgEnv(t, engine)
				start := make(chan struct{})
				type result struct {
					op    *domain.ProbeUpgradeOperation
					fresh bool
					err   error
				}
				done := make(chan result, 2)
				for j := 1; j <= 2; j++ {
					r := e.request(j, e.target)
					go func() { <-start; op, fresh, err := e.store.Start(t.Context(), r); done <- result{op, fresh, err} }()
				}
				close(start)
				var winner *domain.ProbeUpgradeOperation
				for j := 0; j < 2; j++ {
					r := <-done
					if r.err == nil {
						if winner != nil || !r.fresh {
							t.Fatal("two successful admissions")
						}
						winner = r.op
					}
				}
				if winner == nil {
					t.Fatal("no writer admitted")
				}
				e.rows(1)
				grant := make(chan error, 2)
				ready := make(chan struct{})
				for seed := byte(1); seed <= 2; seed++ {
					n := m8UpgradeNonce(seed)
					go func() { <-ready; grant <- e.store.Consume(t.Context(), winner.Intent, n) }()
				}
				close(ready)
				one, two := <-grant, <-grant
				if (one == nil) == (two == nil) {
					t.Fatal("expected exactly one committed grant")
				}
			})
			t.Run("Expiry", func(t *testing.T) { testUpgradeExpiry(t, newM8UpgEnv(t, engine)) })
			t.Run("LongInstalledProbe", func(t *testing.T) { testUpgradeLongInstalled(t, newM8UpgEnv(t, engine)) })
			t.Run("UnfinishedInstall", func(t *testing.T) { testUpgradeUnfinishedInstall(t, newM8UpgEnv(t, engine)) })
		})
	}
}

// testUpgradeStartFences proves admission needs the original staging receipt,
// the deployment public identity, the unique active enrollment, a live
// connected generation on the previous build, and that a retry is never a second
// admission.
func testUpgradeStartFences(t *testing.T, e *m8UpgEnv) {
	t.Helper()
	ctx := t.Context()

	// Nothing verified yet: the pin is still the installed release.
	e.pinOK(e.previous.Version)

	// A replacement must be a strictly newer release of the same architecture:
	// the installed build and a downgrade are not upgrades.
	for name, target := range map[string]domain.ProbeBinaryPin{
		"installed release": e.previous,
		"downgrade":         m8UpgradePin("1.0.0", 90, 'c'),
	} {
		if _, _, err := e.store.Start(ctx, e.request(5, target)); !errors.Is(err, ports.ErrConflict) {
			t.Fatalf("%s target must conflict, got %v", name, err)
		}
	}
	e.rows(0)

	op, fresh := e.start(1)
	if !fresh {
		t.Fatal("first admission was not fresh")
	}
	if op.State != "queued" || op.Intent.BaselineGeneration != e.lease.Generation ||
		op.Intent.ProbeID != e.probeID || op.Intent.StreamID != e.streamID ||
		op.Intent.Stage.Identity != e.stage.Identity || op.Intent.Stage.OwnerID != m8InstallOwnerA {
		t.Fatalf("queued admission: %+v", op)
	}
	if !op.Deadline.After(time.Now().UTC()) {
		t.Fatalf("queued deadline is not in the future: %v", op.Deadline)
	}
	m8UpgCheckOp(t, op, 1, e.previous, e.target)
	e.rows(1)

	// An exact retry is the same immutable receipt, never a new admission and
	// never a rewritten deadline or target.
	retry, retryFresh, err := e.store.Start(ctx, e.request(1, e.target))
	if err != nil || retryFresh || !reflect.DeepEqual(op, retry) {
		t.Fatalf("exact retry: fresh=%v op=%+v err=%v, want %+v", retryFresh, retry, err, op)
	}
	e.rows(1)

	// A different target under the same operation id is not a retry.
	if _, _, err := e.store.Start(ctx, e.request(1, m8UpgradePin("1.3.1", 200, 'd'))); !errors.Is(err, ports.ErrConflict) {
		t.Fatalf("retargeted retry must conflict, got %v", err)
	}
	// A second operation while one is queued is not admitted: the original
	// install row carries at most one live upgrade.
	if _, _, err := e.store.Start(ctx, e.request(2, e.target)); !errors.Is(err, ports.ErrConflict) {
		t.Fatalf("competing admission must conflict, got %v", err)
	}
	// The target must belong to the deployment the install was admitted for.
	foreign := e.request(3, e.target)
	foreign.ClientFingerprint = m8InstallFingerprint('f')
	if _, _, err := e.store.Start(ctx, foreign); !errors.Is(err, ports.ErrConflict) {
		t.Fatalf("foreign deployment key must conflict, got %v", err)
	}
	// The target must be the installed architecture.
	otherArch := e.request(4, domain.ProbeBinaryPin{Version: "1.3.0", Architecture: "arm64", SHA256: strings.Repeat("d", 64), Size: 200})
	if _, _, err := e.store.Start(ctx, otherArch); !errors.Is(err, ports.ErrConflict) {
		t.Fatalf("architecture change must conflict, got %v", err)
	}
	e.rows(1)
	if state := e.state(1); state != "queued" {
		t.Fatalf("refused admissions changed the queued upgrade: %s", state)
	}

	// Observe is a read of the same receipt.
	observed, err := e.store.Observe(ctx, e.probeID, m8UpgradeID(1))
	if err != nil || !reflect.DeepEqual(op, observed) {
		t.Fatalf("observe: %+v err=%v", observed, err)
	}
	// An unknown probe or operation is not found, never invented.
	if _, err := e.store.Observe(ctx, e.probeID, m8UpgradeID(9)); !errors.Is(err, ports.ErrNotFound) {
		t.Fatalf("observe unknown upgrade: %v", err)
	}

	// The grant is only ever signed from a live session: a disconnected probe
	// cannot be authorized at all.
	if err := e.connections.SetConnectorConnected(ctx, e.lease, false); err != nil {
		t.Fatalf("disconnect: %v", err)
	}
	if err := e.store.Consume(ctx, op.Intent, m8UpgradeNonce(1)); !errors.Is(err, ports.ErrConflict) {
		t.Fatalf("consume without a live session must conflict, got %v", err)
	}
	if state := e.state(1); state != "queued" {
		t.Fatalf("refused consume changed the upgrade: %s", state)
	}
	if err := e.connections.SetConnectorConnected(ctx, e.lease, true); err != nil {
		t.Fatalf("reconnect: %v", err)
	}
}

// testUpgradeLifecycle drives one full upgrade plus a repeat upgrade and the
// cleanup exclusion that follows a verified receipt.
func testUpgradeLifecycle(t *testing.T, e *m8UpgEnv) {
	t.Helper()
	ctx := t.Context()

	op, fresh := e.start(1)
	if !fresh {
		t.Fatal("first admission was not fresh")
	}
	if op.Intent.Previous != e.previous || op.Intent.BaselineGeneration != e.lease.Generation {
		t.Fatalf("admission did not bind the live session and installed build: %+v", op)
	}

	// Consume is irreversible: one challenge, one issued grant.
	if err := e.store.Consume(ctx, op.Intent, m8UpgradeNonce(1)); err != nil {
		t.Fatalf("consume: %v", err)
	}
	if state := e.state(1); state != "issued" {
		t.Fatalf("consume did not issue the grant: %s", state)
	}
	if err := e.store.Consume(ctx, op.Intent, m8UpgradeNonce(2)); !errors.Is(err, ports.ErrConflict) {
		t.Fatalf("a consumed grant must not be issued twice, got %v", err)
	}
	if state := e.state(1); state != "issued" {
		t.Fatalf("refused second consume changed the grant: %s", state)
	}

	// A same-generation roll into the target build proves the probe is running
	// the new binary, but not that it restarted: the generation fence refuses.
	e.report(e.target.Version)
	if err := e.store.Confirm(ctx, op.Intent); !errors.Is(err, ports.ErrConflict) {
		t.Fatalf("same-generation confirm must conflict, got %v", err)
	}
	// A grant bound to another stream is not this probe's authority.
	foreignStream := op.Intent
	foreignStream.StreamID = m8UpgForeignStream
	if err := e.store.Confirm(ctx, foreignStream); !errors.Is(err, ports.ErrConflict) {
		t.Fatalf("foreign stream confirm must conflict, got %v", err)
	}
	// A newer generation that is still on the previous build is not evidence of
	// a completed upgrade.
	e.reconnect(e.previous.Version)
	if err := e.store.Confirm(ctx, op.Intent); !errors.Is(err, ports.ErrConflict) {
		t.Fatalf("confirm on the previous build must conflict, got %v", err)
	}
	if state := e.state(1); state != "issued" {
		t.Fatalf("refused confirms changed the grant: %s", state)
	}

	// The upgraded probe restarted into a newer generation on the target build.
	e.report(e.target.Version)
	if err := e.store.Confirm(ctx, op.Intent); err != nil {
		t.Fatalf("confirm: %v", err)
	}
	if state := e.state(1); state != "confirming" {
		t.Fatalf("confirm did not move to confirming: %s", state)
	}
	// Verification is only reachable from the joined acknowledgement.
	if err := e.store.Finish(ctx, op.Intent, "verified"); err != nil {
		t.Fatalf("finish verified: %v", err)
	}
	if state := e.state(1); state != "verified" {
		t.Fatalf("finish did not record the verified revision: %s", state)
	}
	verified, err := e.store.Observe(ctx, e.probeID, m8UpgradeID(1))
	if err != nil || verified.State != "verified" || verified.Intent.Target != e.target {
		t.Fatalf("verified receipt: %+v err=%v", verified, err)
	}

	// The verified revision is the effective runtime pin, and it survives the
	// loss of the live session because it is stored evidence.
	e.pinOK(e.target.Version)

	// A repeat upgrade starts from the verified revision, not the install.
	e.upgradeTarget("1.4.0", 300, 'e')
	next, fresh := e.start(10)
	if !fresh || next.Intent.Previous != m8UpgradePin("1.3.0", 200, 'd') {
		t.Fatalf("repeat upgrade did not derive from the verified revision: %+v fresh=%v", next, fresh)
	}
	if next.Intent.BaselineGeneration != e.lease.Generation {
		t.Fatalf("repeat upgrade baseline = %d, want the live generation %d", next.Intent.BaselineGeneration, e.lease.Generation)
	}
	m8UpgCheckOp(t, next, 10, m8UpgradePin("1.3.0", 200, 'd'), e.target)
	if err := e.store.Consume(ctx, next.Intent, m8UpgradeNonce(10)); err != nil {
		t.Fatalf("consume repeat upgrade: %v", err)
	}
	e.reconnect(e.target.Version)
	if err := e.store.Confirm(ctx, next.Intent); err != nil {
		t.Fatalf("confirm repeat upgrade: %v", err)
	}
	if err := e.store.Finish(ctx, next.Intent, "verified"); err != nil {
		t.Fatalf("finish repeat upgrade: %v", err)
	}
	e.pinOK(e.target.Version)
	e.rows(2)
}

// testUpgradeCleanupExclusion proves the upgrade journal and the cleanup journal
// exclude each other: no cleanup may be admitted next to a live upgrade, and no
// upgrade may start over an install that already has one.
func testUpgradeCleanupExclusion(t *testing.T, e *m8UpgEnv) {
	t.Helper()
	ctx := t.Context()
	cleanups := repository.NewProbeInstallCleanupStore(e.f.db)

	op, fresh := e.start(1)
	if !fresh {
		t.Fatal("first admission was not fresh")
	}
	// A queued upgrade keeps the install busy.
	if c, created, err := cleanups.CreateCleanup(ctx, m8CleanIdentity(e.install, 1), m8InstallOwnerA); created || c != nil || !errors.Is(err, ports.ErrConflict) {
		t.Fatalf("cleanup beside a queued upgrade: created=%v c=%+v err=%v", created, c, err)
	}
	// An issued grant is still busy.
	if err := e.store.Consume(ctx, op.Intent, m8UpgradeNonce(1)); err != nil {
		t.Fatalf("consume: %v", err)
	}
	if c, created, err := cleanups.CreateCleanup(ctx, m8CleanIdentity(e.install, 1), m8InstallOwnerA); created || c != nil || !errors.Is(err, ports.ErrConflict) {
		t.Fatalf("cleanup beside an issued grant: created=%v c=%+v err=%v", created, c, err)
	}
	// Abandoning the grant records that nothing was started and releases the
	// install for other work.
	if err := e.store.Finish(ctx, op.Intent, "not_started"); err != nil {
		t.Fatalf("finish not_started: %v", err)
	}
	if state := e.state(1); state != "not_started" {
		t.Fatalf("abandoned grant state = %s", state)
	}
	cleanup, created, err := cleanups.CreateCleanup(ctx, m8CleanIdentity(e.install, 1), m8InstallOwnerA)
	if err != nil || !created || cleanup == nil {
		t.Fatalf("cleanup after the upgrade was abandoned: created=%v c=%+v err=%v", created, cleanup, err)
	}
	// With a cleanup on the original install an upgrade can no longer be
	// admitted, even though the probe is still live and enrolled.
	if _, _, err := e.store.Start(ctx, e.request(2, e.target)); !errors.Is(err, ports.ErrConflict) {
		t.Fatalf("upgrade over a cleaning install must conflict, got %v", err)
	}
	e.rows(1)
}

// testUpgradeExpiry proves honest cold expiry: a queued grant becomes
// not_started and releases exclusivity, while an issued grant becomes unknown
// and stays exclusive forever because its outcome can no longer be known.
func testUpgradeExpiry(t *testing.T, e *m8UpgEnv) {
	t.Helper()
	ctx := t.Context()

	op, fresh := e.start(1)
	if !fresh {
		t.Fatal("first admission was not fresh")
	}
	e.expire(1)
	// The expired queued grant can no longer be consumed...
	if err := e.store.Consume(ctx, op.Intent, m8UpgradeNonce(1)); !errors.Is(err, ports.ErrConflict) {
		t.Fatalf("consume of an expired queued grant must conflict, got %v", err)
	}
	// ...and its retry reads the reconciled state rather than a fresh admission.
	expired, expiredFresh, err := e.store.Start(ctx, e.request(1, e.target))
	if err != nil || expiredFresh || expired.State != "not_started" {
		t.Fatalf("retry of an expired grant: state=%+v fresh=%v err=%v", expired, expiredFresh, err)
	}
	// Nothing was dispatched: a new attempt is admitted because not_started is
	// not a pending effect.
	second, fresh := e.start(2)
	if !fresh || second.State != "queued" {
		t.Fatalf("new attempt after a queued expiry: %+v fresh=%v", second, fresh)
	}

	// An issued grant that expires is unknown: the signed challenge may have
	// reached the helper, so no later reader may claim either version.
	if err := e.store.Consume(ctx, second.Intent, m8UpgradeNonce(2)); err != nil {
		t.Fatalf("consume: %v", err)
	}
	e.expire(2)
	if _, err := e.store.Observe(ctx, e.probeID, m8UpgradeID(2)); err != nil {
		t.Fatalf("observe expired issued grant: %v", err)
	}
	if state := e.state(2); state != "unknown" {
		t.Fatalf("expired issued grant state = %s, want unknown", state)
	}
	if err := e.store.Consume(ctx, second.Intent, m8UpgradeNonce(3)); !errors.Is(err, ports.ErrConflict) {
		t.Fatalf("consume of an unknown grant must conflict, got %v", err)
	}
	if err := e.store.Confirm(ctx, second.Intent); !errors.Is(err, ports.ErrConflict) {
		t.Fatalf("confirm of an unknown grant must conflict, got %v", err)
	}
	if err := e.store.Finish(ctx, second.Intent, "not_started"); !errors.Is(err, ports.ErrConflict) {
		t.Fatalf("an unknown grant must not be finished as not started, got %v", err)
	}
	// Uncertainty remains exclusive: another upgrade cannot overwrite it.
	if _, _, err := e.store.Start(ctx, e.request(3, e.target)); !errors.Is(err, ports.ErrConflict) {
		t.Fatalf("upgrade over an unknown grant must conflict, got %v", err)
	}
	// Nor may the runtime pin be resolved while an effect is uncertain.
	if _, err := e.pin(); !errors.Is(err, ports.ErrConflict) {
		t.Fatalf("pin while an effect is uncertain: %v", err)
	}
	if state := e.state(2); state != "unknown" {
		t.Fatalf("refusals changed the unknown grant: %s", state)
	}
	e.rows(2)
}

// testUpgradeLongInstalled upgrades a probe whose install deadline passed long
// ago. The file check in front of every upgrade observes the install, and that
// observation records the old deadline on the finished install. The upgrade
// must still be admitted and run to its verified end.
func testUpgradeLongInstalled(t *testing.T, e *m8UpgEnv) {
	t.Helper()
	ctx := t.Context()
	m8ActExpire(t, e.f, e.install)
	m8InstallExpire(t, e.f, e.install)

	journal := repository.NewProbeInstallJournalStore(e.f.db)
	observed, err := journal.ObserveInstall(ctx, e.install)
	if err != nil {
		t.Fatalf("observe the install as the file check does: %v", err)
	}
	if observed.State != domain.ProbeInstallInterrupted || observed.ErrorCode != "deadline_expired" {
		t.Fatalf("observed install = %s/%s, want the expired state this test is about", observed.State, observed.ErrorCode)
	}

	op, fresh := e.start(1)
	if !fresh || op.State != "queued" {
		t.Fatalf("upgrade of a long-installed probe: fresh=%v op=%+v", fresh, op)
	}
	if err := e.store.Consume(ctx, op.Intent, m8UpgradeNonce(1)); err != nil {
		t.Fatalf("consume: %v", err)
	}
	e.reconnect(e.target.Version)
	if err := e.store.Confirm(ctx, op.Intent); err != nil {
		t.Fatalf("confirm: %v", err)
	}
	if err := e.store.Finish(ctx, op.Intent, "verified"); err != nil {
		t.Fatalf("finish: %v", err)
	}
	e.pinOK(e.target.Version)
}

// testUpgradeUnfinishedInstall proves that only the passed deadline is
// forgiven. An install interrupted for any other reason, or one with a step
// whose outcome is unknown, is not a base for an upgrade.
func testUpgradeUnfinishedInstall(t *testing.T, e *m8UpgEnv) {
	t.Helper()
	ctx := t.Context()
	refused := func(what string) {
		t.Helper()
		if _, _, err := e.store.Start(ctx, e.request(1, e.target)); !errors.Is(err, ports.ErrConflict) {
			t.Fatalf("%s must conflict, got %v", what, err)
		}
		e.rows(0)
	}
	if _, err := e.f.db.ExecContext(ctx, "UPDATE probe_install_operations SET state = 'interrupted', error_code = 'owner_interrupted' WHERE operation_id = ?", e.install); err != nil {
		t.Fatal(err)
	}
	refused("an owner-interrupted install")

	m8ActExpire(t, e.f, e.install)
	m8InstallExpire(t, e.f, e.install)
	if _, err := e.f.db.ExecContext(ctx, "UPDATE probe_install_operations SET error_code = 'deadline_expired', updated_at = deadline_at WHERE operation_id = ?", e.install); err != nil {
		t.Fatal(err)
	}
	if _, err := e.f.db.ExecContext(ctx, "UPDATE probe_install_resources SET state = 'unknown', error_code = 'deadline_expired', finished_at = (SELECT deadline_at FROM probe_install_operations WHERE operation_id = ?) WHERE operation_id = ? AND kind = 'service'", e.install, e.install); err != nil {
		t.Fatal(err)
	}
	refused("an expired install with an unknown step")
}
