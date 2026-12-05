package probe

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

// HubTransport implements the manual engineering connector over pinned TLS.
// It transfers prepared configs and commits replay through trusted callbacks.
type HubTransport struct {
	policy         EndpointPolicy
	receiptTimeout time.Duration
	stateIngest    ports.ProbeStateService
	commands       ports.ProbeCommandDispatcher
	// regionalApplications opts this connector into authenticated regional
	// application reporting. Nil keeps the welcome unnegotiated and refuses
	// every delivery.regional_applied frame.
	regionalApplications ports.RemoteRegionalApplicationRepository
	// deliveryPreparations opts this connector into bounded automatic delivery
	// preparation issuance after committed regional reports. Nil never issues.
	deliveryPreparations         ports.RemoteDeliveryPreparationIssuer
	preparationReconcileInterval time.Duration
	// deliveryCutover is the hub's configured/draining feature negotiation for
	// protected source-gate cutover commands. False (the default) drains: the
	// welcome never opts in while delivery.resume stays dispatchable to peers
	// whose executor is configured.
	deliveryCutover     bool
	cutoverCapabilities ports.OperativeSourceCapabilityRecorder
}

var _ ports.ProbeConnectionTransport = (*HubTransport)(nil)

// NewHubTransport copies the operator destination policy for future connections.
func NewHubTransport(policy EndpointPolicy) *HubTransport {
	policy.AllowedCIDRs = slices.Clone(policy.AllowedCIDRs)
	return &HubTransport{policy: policy, receiptTimeout: ConfigTransferTimeout}
}

// SetStateIngest enables transactional current snapshots. Configure it before Run.
func (t *HubTransport) SetStateIngest(ingest ports.ProbeStateService) { t.stateIngest = ingest }

// SetCommands enables durable command dispatch before Run. Older peers without
// the execution capability retain health/config/replay without command sends.
func (t *HubTransport) SetCommands(commands ports.ProbeCommandDispatcher) { t.commands = commands }

// SetRegionalApplications enables authenticated regional application reporting
// before Run. Without it the hub never enables the welcome opt-in and accepts no
// regional application frames, so admin-only connectors stay unnegotiated.
func (t *HubTransport) SetRegionalApplications(repo ports.RemoteRegionalApplicationRepository) {
	t.regionalApplications = repo
}

// SetDeliveryPreparations enables bounded automatic preparation issuance after
// committed regional reports. Configure it before Run. Nil never issues, and
// issuance additionally requires configured command dispatch, the peer's exact
// compiled prepare capability and negotiated regional reporting.
func (t *HubTransport) SetDeliveryPreparations(issuer ports.RemoteDeliveryPreparationIssuer) {
	t.deliveryPreparations = issuer
}

// SetDeliveryCutover negotiates protected source-gate cutover commands before
// Run. Enabled plus the peer's exact compiled strong capability opts the
// welcome in; disabled stops new quiesce/apply negotiation and drains existing
// barriers without ever blocking delivery.resume.
func (t *HubTransport) SetDeliveryCutover(enabled bool) { t.deliveryCutover = enabled }

// SetCutoverCapabilities records exact accepted-session capability support.
// Configure before Run; absence never attests support.
func (t *HubTransport) SetCutoverCapabilities(repo ports.OperativeSourceCapabilityRecorder) {
	t.cutoverCapabilities = repo
}

func (t *HubTransport) dial(ctx context.Context, endpoint, pin, token string) (*websocket.Conn, error) {
	client, err := NewPinnedHTTPClient(endpoint, pin, t.policy)
	if err != nil {
		return nil, errors.New("invalid probe management endpoint or pin")
	}
	dialCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	conn, response, err := websocket.Dial(dialCtx, endpoint, &websocket.DialOptions{HTTPClient: client, HTTPHeader: http.Header{"Authorization": {"Bearer " + token}}, Subprotocols: []string{"phoenix.probe.v1"}, CompressionMode: websocket.CompressionDisabled})
	if response != nil && response.Body != nil {
		_ = response.Body.Close()
	}
	if err != nil {
		if errors.Is(err, domain.ErrProbeCertificateMismatch) {
			return nil, domain.ErrProbeCertificateMismatch
		}
		if response != nil && response.StatusCode == http.StatusUnauthorized {
			return nil, domain.ErrUnauthorized
		}
		return nil, errors.New("probe management connection failed")
	}
	conn.SetReadLimit(MaxFrameBytes)
	return conn, nil
}

// Enroll offers a credential which the caller has already durably protected.
// A lost result is recovered by Run with that same credential, never by replacing it.
func (t *HubTransport) Enroll(ctx context.Context, m domain.ProbeCredentialMetadata, enrollmentToken, runtimeToken string) error {
	if !domain.ValidProbeCredentialMetadata(m) || !validEnrollmentToken(enrollmentToken) || !validRuntimeToken(runtimeToken) {
		return domain.ErrValidation
	}
	opCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	endpoint := strings.TrimSuffix(m.Endpoint, "/ws/probe/v1") + "/ws/probe/enroll/v1"
	conn, err := t.dial(opCtx, endpoint, m.Fingerprint, enrollmentToken)
	if err != nil {
		return err
	}
	defer func() { _ = conn.CloseNow() }()
	frame, err := encodeFrame("enroll.request", 0, EnrollRequest{HubID: m.HubID, ProbeID: m.ProbeID, EnrollmentID: m.EnrollmentID, ProtocolMin: 1, ProtocolMax: 1, Capabilities: []string{"snapshot.v1"}, CredentialVersion: Decimal(m.CredentialVersion), Token: runtimeToken})
	if err != nil {
		return err
	}
	if err := conn.Write(opCtx, websocket.MessageText, frame); err != nil {
		return errors.New("probe enrollment write failed")
	}
	kind, data, err := conn.Read(opCtx)
	if err != nil || kind != websocket.MessageText {
		return errors.New("probe enrollment receipt unavailable")
	}
	_, result, err := DecodeEnrollResult(data)
	if err != nil || result.HubID != m.HubID || result.ProbeID != m.ProbeID || result.EnrollmentID != m.EnrollmentID || result.CredentialVersion != Decimal(m.CredentialVersion) || result.Status != "applied" || result.TLSFingerprint == nil || *result.TLSFingerprint != m.Fingerprint {
		return errors.New("probe enrollment receipt rejected")
	}
	return nil
}

// Run validates the hello against trusted registration and the current lease,
// then supervises health/config traffic until cancellation or a protocol failure.
func (t *HubTransport) Run(ctx context.Context, input domain.ProbeSessionInput, established func(context.Context, domain.ProbeQueueReport) error, recordApplied func(context.Context, domain.ProbeActiveConfig) error, ingest func(context.Context, domain.ProbeReplayBatch) (*domain.ProbeReplayResult, error)) error {
	return t.RunWithWatchdog(ctx, input, nil, established, recordApplied, ingest)
}

// RunWithWatchdog uses the current runtime's admission gate before independent
// DB-bound callbacks. Nil admission preserves health/config/replay-only operation.
func (t *HubTransport) RunWithWatchdog(ctx context.Context, input domain.ProbeSessionInput, admission ports.ProbeHealthAdmission, established func(context.Context, domain.ProbeQueueReport) error, recordApplied func(context.Context, domain.ProbeActiveConfig) error, ingest func(context.Context, domain.ProbeReplayBatch) (*domain.ProbeReplayResult, error)) error {
	m := input.Connection
	if !domain.ValidProbeCredentialMetadata(m) || !validRuntimeToken(input.Token) || input.Generation <= 0 || input.CommittedSeq < 0 || established == nil || recordApplied == nil || (t.stateIngest != nil || t.commands != nil || t.regionalApplications != nil || t.deliveryPreparations != nil) && !domain.ValidHubID(input.OwnerID) {
		return domain.ErrValidation
	}
	var snapshot ConfigSnapshot
	var err error
	required := []string{"snapshot.v1"}
	var requiredBindings []ResourceBinding
	if len(input.ConfigDocument) > 0 {
		snapshot, err = DecodeConfigSnapshot(input.ConfigDocument)
		if err != nil || snapshot.HubID != m.HubID || snapshot.ProbeID != m.ProbeID {
			return domain.ErrValidation
		}
		required = nil
		for capability := range configCapabilities(snapshot) {
			required = append(required, capability)
		}
		sort.Strings(required)
		for _, assignment := range snapshot.Assignments {
			requiredBindings = append(requiredBindings, assignment.ResourceBindings...)
		}
	}
	pin := input.DialFingerprint
	if pin == "" {
		pin = m.Fingerprint
	}
	if !domain.ValidKeyHash(pin) {
		return domain.ErrValidation
	}
	conn, err := t.dial(ctx, m.Endpoint, pin, input.Token)
	if err != nil {
		if errors.Is(err, domain.ErrUnauthorized) {
			return domain.ErrProbeCredentialRejected
		}
		return err
	}
	defer func() { _ = conn.CloseNow() }()
	handshakeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	kind, hello, err := conn.Read(handshakeCtx)
	if err != nil || kind != websocket.MessageText {
		return errors.New("probe hello unavailable")
	}
	_, advertised, err := DecodeHello(hello)
	if err != nil {
		return errors.New("probe handshake rejected")
	}
	// Reporting is two-sided: the hub enables the welcome opt-in only with a
	// configured report repository and the peer's exact compiled reporting
	// capability. Aggregate paging never substitutes, older peers stay silent.
	regionalReporting := t.regionalApplications != nil && containsCapability(advertised.Capabilities, RegionalApplicationCapability)
	// Cutover is two-sided like reporting: the hub opts the welcome in only when
	// the feature is configured and the peer advertised the exact strong
	// capability, which a build emits only with a real cutover executor.
	deliveryCutover := t.deliveryCutover && containsCapability(advertised.Capabilities, DeliveryCutoverCapability)
	welcome := Welcome{SessionIdentity: SessionIdentity{HubID: m.HubID, ProbeID: m.ProbeID, StreamID: m.StreamID}, SelectedProtocol: 1, ConnectionGeneration: Decimal(input.Generation), CommittedSeq: Decimal(input.CommittedSeq), DesiredConfigRevision: snapshot.Revision, HeartbeatSeconds: HeartbeatSeconds, MaxFrameBytes: MaxFrameBytes, MaxBatchEvents: MaxBatchEvents, MaxBatchBytes: MaxBatchBytes, HubTime: Timestamp(time.Now().UTC()), RegionalApplicationReporting: regionalReporting, DeliveryCutover: deliveryCutover}
	frame, err := encodeFrame("welcome", Decimal(input.Generation), welcome)
	if err != nil {
		return err
	}
	handshake, err := ValidateHandshake(hello, frame, HandshakeExpectation{HubID: m.HubID, ProbeID: m.ProbeID, StreamID: m.StreamID, ConnectionGeneration: Decimal(input.Generation), RequiredCapabilities: required, RequiredResourceBindings: requiredBindings})
	if err != nil {
		if errors.Is(err, ErrCursorAhead) {
			// The source has created fewer sequences than the hub committed: its
			// data directory went back in time (#192). Retrying cannot help
			// until it numbers past the cursor, so say so on every attempt.
			slog.Error("probe stream is behind the hub cursor; the probe data directory was likely restored from an older backup without a stream reset, connection refused",
				"probe_id", m.ProbeID, "stream_id", m.StreamID,
				"hub_committed_seq", input.CommittedSeq, "probe_last_created_seq", int64(advertised.LastCreatedSeq))
		}
		return errors.New("probe handshake rejected")
	}
	regionalEnabled := t.regionalApplications != nil && containsCapability(handshake.Hello.Capabilities, RegionalApplicationCapability) && handshake.Welcome.RegionalApplicationReporting
	if err := conn.Write(handshakeCtx, websocket.MessageText, frame); err != nil {
		return errors.New("hub welcome write failed")
	}
	cancel()
	session, err := NewSession(conn, SessionConfig{Generation: Decimal(input.Generation), PeerRole: "probe"})
	if err != nil {
		return err
	}
	defer func() { _ = session.Close() }()
	runCtx, stop := context.WithCancel(ctx)
	defer stop()
	var senders sync.WaitGroup
	var ready atomic.Bool
	var readinessMu sync.Mutex
	var ingestFailed bool
	var cursor atomic.Int64
	var appliedRevision atomic.Int64
	healthChanged := make(chan struct{}, 1)
	wakeHealth := func() {
		select {
		case healthChanged <- struct{}{}:
		default:
		}
	}
	cursor.Store(input.CommittedSeq)
	senders.Add(1)
	go func() {
		defer senders.Done()
		t.sendHubHealth(runCtx, session, welcome, &ready, &cursor, &appliedRevision, healthChanged)
	}()
	var transferID ConfigTransferIdentity
	var hash string
	appliedDone := make(chan struct{})
	var appliedOnce sync.Once
	if len(input.ConfigDocument) > 0 {
		id, err := uuid.NewRandom()
		if err != nil {
			stop()
			_ = session.Close()
			senders.Wait()
			return errors.New("config transfer identity unavailable")
		}
		transferID = ConfigTransferIdentity{SnapshotID: id.String(), Revision: snapshot.Revision}
		digest := sha256.Sum256(input.ConfigDocument)
		hash = hex.EncodeToString(digest[:])
		senders.Add(1)
		go func() {
			defer senders.Done()
			timeout := t.receiptTimeout
			if timeout <= 0 || timeout > ConfigTransferTimeout {
				timeout = ConfigTransferTimeout
			}
			deadline := time.NewTimer(timeout)
			defer deadline.Stop()
			if err := sendPreparedConfig(runCtx, session, Decimal(input.Generation), transferID, hash, snapshot.EffectiveAt, required, input.ConfigDocument); err != nil {
				_ = session.Close()
				return
			}
			// A successful socket write does not complete durable sync work.
			// Retry the same immutable desired revision after a missing receipt.
			select {
			case <-runCtx.Done():
			case <-appliedDone:
			case <-deadline.C:
				_ = session.Close()
			}
		}()
	}
	receiver := hubStateReceiver{ingest: t.stateIngest, session: domain.ProbeReplaySession{HubID: m.HubID, ProbeID: m.ProbeID, StreamID: m.StreamID, ConnectionGeneration: input.Generation, OwnerID: input.OwnerID}}
	defer receiver.discard()
	selection := &preparationSelection{}
	capabilityRecorded := false
	recordCapability := func(ctx context.Context) error {
		if t.cutoverCapabilities == nil || capabilityRecorded {
			return nil
		}
		if err := t.cutoverCapabilities.SetOperativeSourceCapability(ctx, receiver.session, containsCapability(handshake.Hello.Capabilities, DeliveryCutoverCapability)); err != nil {
			return errors.New("cutover capability storage unavailable")
		}
		capabilityRecorded = true
		return nil
	}
	preparationEnabled := regionalEnabled && t.deliveryPreparations != nil && t.commands != nil && containsCapability(handshake.Hello.Capabilities, DeliveryPreparationCapability)
	if preparationEnabled {
		senders.Add(1)
		go func() {
			defer senders.Done()
			t.reconcileDeliveryPreparations(runCtx, receiver.session, selection, func() { _ = session.Close() })
		}()
	}
	commandCapabilities := domain.ProbeCommandCapabilities{
		AlertAcknowledgement: slices.Contains(handshake.Hello.Capabilities, AcknowledgementCapability),
		CredentialRotation:   slices.Contains(handshake.Hello.Capabilities, CredentialRotationCapability),
		CertificateRotation:  slices.Contains(handshake.Hello.Capabilities, CertificateRotationCapability),
		DeliveryPreparation:  containsCapability(handshake.Hello.Capabilities, DeliveryPreparationCapability),
		// Peer execution support, not current negotiation: the source requires the
		// negotiated welcome opt-in for new quiesce/apply effects, while
		// delivery.resume must remain deliverable through a feature-disable drain
		// whenever the peer's executor is configured.
		DeliveryCutover: containsCapability(handshake.Hello.Capabilities, DeliveryCutoverCapability),
	}
	if t.commands != nil && (commandCapabilities.AlertAcknowledgement || commandCapabilities.CredentialRotation || commandCapabilities.CertificateRotation || commandCapabilities.DeliveryPreparation || commandCapabilities.DeliveryCutover) {
		senders.Add(1)
		go func() {
			defer senders.Done()
			t.sendCommands(runCtx, session, receiver.session, &ready, commandCapabilities)
		}()
	}
	err = session.RunWithHealthAdmission(runCtx, func(frameCtx context.Context, envelope Envelope) error {
		if receiver.transfer != nil && !time.Now().Before(receiver.transfer.deadline) {
			receiver.discard()
		}
		data, err := json.Marshal(envelope)
		if err != nil {
			return errors.New("invalid probe response")
		}
		if strings.HasPrefix(envelope.Type, "state.") {
			return receiver.handle(frameCtx, session, data)
		}
		if envelope.Type == "command.result" {
			if t.commands == nil {
				return errors.New("command result unavailable")
			}
			_, result, err := DecodeCommandResult(data)
			if err != nil {
				return err
			}
			outcome, err := commandOutcome(result)
			if err != nil {
				return err
			}
			commitCtx, cancelCommit := context.WithTimeout(frameCtx, 10*time.Second)
			reconnect, err := t.commands.RecordCommandResult(commitCtx, receiver.session, outcome)
			cancelCommit()
			if err == nil && reconnect {
				return errors.New("credential receipt committed; reconnect required")
			}
			return err
		}
		if envelope.Type == "telemetry.batch" || envelope.Type == "telemetry.gap" {
			if ingest == nil {
				return errors.New("ingest unavailable")
			}
			var batch domain.ProbeReplayBatch
			if envelope.Type == "telemetry.gap" {
				batch, err = decodeReplayGap(data, m.ProbeID)
			} else {
				batch, err = decodeReplayBatch(data, m.ProbeID)
			}
			if err != nil || batch.StreamID != m.StreamID {
				return errors.New("invalid telemetry batch")
			}
			commitCtx, cancelCommit := context.WithTimeout(frameCtx, 10*time.Second)
			result, err := ingest(commitCtx, batch)
			cancelCommit()
			if err != nil {
				readinessMu.Lock()
				ingestFailed = true
				ready.Store(false)
				readinessMu.Unlock()
				wakeHealth()
				if errors.Is(err, domain.ErrReplayRetry) && result != nil && result.StreamID == batch.StreamID && result.CommittedSeq >= batch.FirstSeq-1 && result.CommittedSeq <= batch.LastSeq {
					response, encodeErr := encodeFrame("telemetry.retry", Decimal(input.Generation), TelemetryRetry{StreamID: batch.StreamID, CommittedSeq: Decimal(result.CommittedSeq), RetryAfterMS: 1000})
					if encodeErr != nil {
						return encodeErr
					}
					// Explicitly invite a bounded retry while ingest health remains
					// degraded. Peer health cannot prove these writes recovered.
					return session.SendControl(frameCtx, response)
				}
				return errors.New("telemetry commit unavailable")
			}
			if result == nil || result.StreamID != batch.StreamID || result.CommittedSeq != batch.LastSeq {
				return errors.New("invalid telemetry receipt")
			}
			ack := replayACK(result)
			response, err := encodeFrame("telemetry.ack", Decimal(input.Generation), ack)
			if err != nil {
				return err
			}
			if _, _, err := DecodeTelemetryACK(response); err != nil {
				return errors.New("invalid telemetry receipt")
			}
			if err := recordCapability(frameCtx); err != nil {
				return err
			}
			cursor.Store(max(cursor.Load(), result.CommittedSeq))
			readinessMu.Lock()
			ingestFailed = false
			ready.Store(true)
			readinessMu.Unlock()
			wakeHealth()
			return session.SendControl(frameCtx, response)
		}
		if envelope.Type == "delivery.regional_applied" {
			if !regionalEnabled {
				return errors.New("regional application report unavailable")
			}
			_, report, err := DecodeRegionalApplicationReport(data)
			if err != nil {
				return err
			}
			if report.HubID != m.HubID || report.ProbeID != m.ProbeID || report.StreamID != m.StreamID {
				return errors.New("regional application report identity mismatch")
			}
			applications, err := regionalApplicationFacts(report)
			if err != nil {
				return err
			}
			// The repository independently verifies the committed receipt and the
			// exact retained document under the session's owner/generation lease;
			// queue ordering proves neither. There is no report ACK or cursor.
			commitCtx, cancelCommit := context.WithTimeout(frameCtx, 10*time.Second)
			err = t.regionalApplications.RecordRemoteRegionalApplications(commitCtx, receiver.session, applications)
			cancelCommit()
			if err != nil {
				return errors.New("regional application report storage unavailable")
			}
			if err := recordCapability(frameCtx); err != nil {
				return err
			}
			// Automatic preparation issuance follows only that committed report,
			// and only when command dispatch is configured, the peer advertised
			// the exact compiled prepare capability and regional reporting is
			// negotiated. It records bounded requests from these committed facts
			// and current database session authority; it claims no mode
			// application and no send, suppression or cutover authority.
			if preparationEnabled {
				issueCtx, cancelIssue := context.WithTimeout(frameCtx, 10*time.Second)
				err = t.deliveryPreparations.IssueRemoteDeliveryPreparations(issueCtx, receiver.session, applications)
				cancelIssue()
				if err != nil {
					return errors.New("delivery preparation issuance unavailable")
				}
				selection.retain(applications)
			}
			return nil
		}
		if envelope.Type == "config.applied" {
			_, applied, err := DecodeConfigApplied(data)
			if err != nil || applied.ConfigTransferIdentity != transferID || applied.SHA256 != hash || applied.AssignmentCount != len(snapshot.Assignments) {
				return errors.New("invalid applied receipt")
			}
			if err := recordApplied(frameCtx, domain.ProbeActiveConfig{ProbeConfigTarget: domain.ProbeConfigTarget{HubID: m.HubID, ProbeID: m.ProbeID}, Revision: int64(applied.Revision), SHA256: applied.SHA256, AppliedAt: time.Time(applied.AppliedAt).UTC(), AssignmentCount: applied.AssignmentCount}); err != nil {
				return errors.New("configuration receipt storage unavailable")
			}
			appliedRevision.Store(int64(applied.Revision))
			wakeHealth()
			appliedOnce.Do(func() { close(appliedDone) })
			return nil
		}
		if envelope.Type == "config.rejected" {
			return errors.New("probe rejected prepared configuration")
		}
		return errors.New("unsupported hub session operation")
	}, func(frameCtx context.Context, receipt HealthReceipt) error {
		// This independent worker refreshes authority while replay/config work
		// waits. The callback captures this session's exact connector lease.
		report := probeQueueReport(receipt.Health)
		// The health frame never carries build identity: only the hello of this
		// authenticated, validated session does. Pair it with each accepted
		// contact so the durable evidence is the build that is actually running
		// this connection, not something an HTTP caller or a later frame states.
		report.Running = runningVersionReport(handshake.Hello, input.Generation)
		if err := established(frameCtx, report); err != nil {
			return errors.New("connector authority unavailable")
		}
		// Lease renewal proves connector authority, not durable replay ingestion.
		// Serialize with commit outcomes so a concurrent healthy peer frame cannot
		// overwrite a known local write failure.
		readinessMu.Lock()
		available := ingest != nil && !ingestFailed
		if ready.Swap(available) != available {
			wakeHealth()
		}
		readinessMu.Unlock()
		return nil
	}, admission)
	stop()
	senders.Wait()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return errors.New("probe runtime connection ended")
	}
	return nil
}

func (t *HubTransport) sendHubHealth(ctx context.Context, session *Session, w Welcome, ready *atomic.Bool, cursor *atomic.Int64, appliedRevision *atomic.Int64, changed <-chan struct{}) {
	ticker := time.NewTicker(HeartbeatSeconds * time.Second)
	defer ticker.Stop()
	for {
		available := ready.Load()
		codes := []string{}
		if !available {
			codes = append(codes, "ingest_unavailable")
		}
		h := Health{Role: "hub", Ready: available, DBWritable: available, ConfigRevision: Decimal(appliedRevision.Load()), CommittedSeq: Decimal(cursor.Load()), ClockTime: Timestamp(time.Now().UTC()), Errors: codes}
		frame, err := encodeFrame("health", w.ConnectionGeneration, h)
		if err == nil {
			opCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			err = session.SendControl(opCtx, frame)
			cancel()
		}
		if err != nil {
			_ = session.Close()
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-changed:
		}
	}
}

func sendPreparedConfig(ctx context.Context, session *Session, generation Decimal, id ConfigTransferIdentity, hash string, effective Timestamp, required []string, document []byte) error {
	opCtx, cancel := context.WithTimeout(ctx, ConfigTransferTimeout)
	defer cancel()
	count := (len(document) + MaxConfigChunkBytes - 1) / MaxConfigChunkBytes
	send := func(kind string, payload any) error {
		frame, err := encodeFrame(kind, generation, payload)
		if err != nil {
			return err
		}
		return session.SendControl(opCtx, frame)
	}
	if err := send("config.begin", ConfigBegin{ConfigTransferIdentity: id, ConfigSchemaVersion: 1, TotalBytes: len(document), ChunkCount: count, SHA256: hash, RequiredCapabilities: required, EffectiveAt: effective}); err != nil {
		return err
	}
	for index := 0; index < count; index++ {
		start := index * MaxConfigChunkBytes
		end := min(start+MaxConfigChunkBytes, len(document))
		if err := send("config.chunk", ConfigChunk{ConfigTransferIdentity: id, Index: index, Data: document[start:end]}); err != nil {
			return err
		}
	}
	return send("config.commit", ConfigCommit{ConfigTransferIdentity: id, SHA256: hash})
}

// runningVersionReport is the running-version evidence a validated hello proves
// for this connector generation. The version must be bounded visible ASCII and
// the stream identity a real identifier; anything else is reported as absent so
// the contact store records contact and leaves the evidence columns untouched.
func runningVersionReport(hello Hello, generation int64) domain.ProbeRunningVersion {
	if generation <= 0 || !domain.ValidReportedAgentVersion(hello.AgentVersion) || !domain.ValidHubID(hello.StreamID) {
		return domain.ProbeRunningVersion{}
	}
	return domain.ProbeRunningVersion{AgentVersion: hello.AgentVersion, StreamID: hello.StreamID, Generation: generation}
}

// probeQueueReport carries the queue a probe stated in a validated health frame
// (#157). Probe health validation guarantees non-negative bytes and an oldest
// item exactly when bytes are positive. It does not require that oldest time
// to be a positive UTC microsecond; the contact store stamps last seen anyway
// and leaves the previously stored queue unchanged.
func probeQueueReport(health Health) domain.ProbeQueueReport {
	var report domain.ProbeQueueReport
	if health.QueueBytes != nil {
		report.QueueBytes = *health.QueueBytes
	}
	if health.OldestQueuedAt != nil {
		oldest := time.Time(*health.OldestQueuedAt).UTC()
		report.OldestQueuedAt = &oldest
	}
	return report
}
