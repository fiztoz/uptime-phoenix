package bootstrap

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/auth"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/checker"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/logger"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/notifier"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/probe"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

const probeAdminUsage = `Usage: phoenix-probe-admin <register|enroll|assign|prepare|watchdog|alert-channels|status|ack|command-status|rotate-credential|rotation-status|rotate-certificate|certificate-rotation-status|prepare-reset|activate-reset|reset-status|inspect-host|verify-artifact|verify-image> [options]
inspect-host --help: optional read-only SSH preflight, dispatched before hub environment/database loading.
verify-artifact --help: offline pinned binary verification, also independent of hub environment/database.
verify-image --help: offline digest-bound Docker image metadata, no registry/daemon or hub startup.
Other commands use hub DB_ENGINE, DB_DSN, PROBE_SECRET_KEY_FILE and optional PROBE_ENDPOINT_POLICY_FILE.
register --probe-id UUID --stream-id UUID --key SLUG --name NAME [--location LOCATION] --endpoint wss://HOST/ws/probe/v1 --fingerprint SHA256
enroll --probe-id UUID --token-file PATH
assign --monitor-id ID --expected-revision N --probes UUID[,local] [--bindings-file PATH]
prepare --probe-id UUID --expected-revision N --file PATH
watchdog --probe-id UUID --expected-revision N --enabled=true|false [--notifications ID,ID] [--lost-after-seconds 90] [--recover-after-seconds 30] [--resend-interval 0]
alert-channels --probe-id UUID --expected-revision N --notifications ID,ID [--hide-target ID,ID]
status --probe-id UUID
ack --probe-id UUID --command-id UUID --source-alert-id UUID --assignment-generation N --actor NAME [--note-file PATH] [--ttl 24h]
command-status --probe-id UUID --command-id UUID
rotate-credential --probe-id UUID --rotation-id UUID --credential-version N
rotation-status --probe-id UUID --rotation-id UUID
rotate-certificate --probe-id UUID --rotation-id UUID --certificate-version N [--valid-for-days 365]
certificate-rotation-status --probe-id UUID --rotation-id UUID
prepare-reset --probe-id UUID --reset-id UUID --previous-stream-id UUID --stream-id UUID
activate-reset --probe-id UUID --reset-id UUID --receipt-file PATH
reset-status --probe-id UUID --reset-id UUID
Stop the source before reset. Save prepare-reset output privately as the immutable plan; run probe reset-stream --plan-file on the stopped source, then activate-reset with its receipt. Only authenticated new-stream health changes awaiting_peer to complete.
Certificate rotation creates the key only at the probe; the old pin remains current until an activation receipt confirms promotion.
Credential rotation retries reuse the rotation ID and version. The ten-minute overlap never extends on retry; active requires a durable source receipt.
Token and complete snapshot files must be private regular files. Commands print metadata only.
Registration persists the recoverable protected runtime credential before enrollment.
register reenrolls a restored identity: a disabled registration with the same key, name and location is re-enabled before its credential is prepared.
Watchdog replaces saved settings; expected-revision is the settings revision reported by status, initially zero. Saving is not an applied-config receipt.
--lost-after-seconds counts from the last healthy application-health frame, not disconnect. Frames arrive every 15s; idle evaluation is every 5s. Default 90s typically means 75-95s after a network cut, with later detection possible under load. Use a value comfortably above 20s.
Alert-channels replaces the probe's own list for down, recovery, reminder, certificate and capacity alerts of every monitor on that probe that has a channel. --notifications is required; an empty value returns the probe to each monitor's channels. --hide-target omits the monitor target for those channels. expected-revision is the list revision reported by status, initially zero.
ACK retries must reuse the command ID and all original options. Pending means remote alerts may continue until the probe confirms. ACK targets only the named incident, including after reassignment.
Run compatible hub workers with PROBES_ENABLED=true after enrollment. Workers synchronize supported configurations and replay retained telemetry.
Fleet UI remains a later milestone.
Bindings file is a JSON array of probe_id, binding_key and kind; omission preserves retained bindings, [] clears them. Remote Docker assignments require a binding. Verify keys against the operator-owned probe resource file; live hello inventory is checked before activation.
`

// probeAdminCommands are the RunProbeAdmin subcommands that use the hub config.
var probeAdminCommands = []string{"register", "enroll", "assign", "prepare", "watchdog", "alert-channels", "status", "ack", "command-status", "rotate-credential", "rotation-status", "rotate-certificate", "certificate-rotation-status", "prepare-reset", "activate-reset", "reset-status"}

// ProbeAdminNeedsConfig reports whether RunProbeAdmin will use its Config for
// args. Help, no arguments and unknown commands only print usage, so the caller
// can skip LoadConfig (and its JWT_SECRET requirement) for them.
func ProbeAdminNeedsConfig(args []string) bool {
	return len(args) > 0 && slices.Contains(probeAdminCommands, args[0])
}

// RunProbeAdmin is the explicit local-operator composition root for the M2
// engineering flow. It exposes no HTTP endpoint and never prints configuration
// plaintext or credentials. Database access is the operator's authority.
func RunProbeAdmin(ctx context.Context, cfg Config, args []string, out, stderr io.Writer) int {
	if len(args) == 1 && (args[0] == "help" || args[0] == "--help") {
		_, _ = io.WriteString(out, probeAdminUsage)
		return 0
	}
	if !ProbeAdminNeedsConfig(args) {
		_, _ = io.WriteString(stderr, probeAdminUsage)
		return 2
	}
	var probeID, streamID, key, name, location, endpoint, pin, tokenFile, documentFile, members, channelIDs, hiddenTargetIDs string
	var monitorID, revision int64
	var bindingsFile string
	var enabled bool
	var lostSeconds, recoverSeconds, resendMinutes int64
	var commandID, sourceAlertID, actor, noteFile string
	var assignmentGeneration, credentialVersion, certificateVersion int64
	var certificateDays int
	var resetID, previousStreamID, receiptFile string
	var rotationID string
	var commandTTL time.Duration
	f := flag.NewFlagSet("phoenix-probe-admin", flag.ContinueOnError)
	f.SetOutput(io.Discard)
	f.StringVar(&resetID, "reset-id", "", "immutable reset UUID, retained for retries")
	f.StringVar(&previousStreamID, "previous-stream-id", "", "expected currently bound stream UUID")
	f.StringVar(&receiptFile, "receipt-file", "", "private source reset receipt")
	f.StringVar(&probeID, "probe-id", "", "trusted local probe ID")
	f.StringVar(&streamID, "stream-id", "", "trusted local stream ID")
	f.StringVar(&key, "key", "", "stable registration slug")
	f.StringVar(&name, "name", "", "display name")
	f.StringVar(&location, "location", "", "display location")
	f.StringVar(&channelIDs, "notifications", "", "complete watchdog or alert channel set")
	f.StringVar(&hiddenTargetIDs, "hide-target", "", "alert channels that omit the monitor target")
	f.BoolVar(&enabled, "enabled", false, "enable connection watchdog")
	watchdogDefaults := domain.DefaultProbeWatchdogSettings() // shared with the settings API
	f.Int64Var(&lostSeconds, "lost-after-seconds", int64(watchdogDefaults.LostAfterSeconds), "seconds since the last healthy application-health frame, not disconnect (at least 30)")
	f.Int64Var(&recoverSeconds, "recover-after-seconds", int64(watchdogDefaults.RecoverAfterSeconds), "stable recovery interval")
	f.Int64Var(&resendMinutes, "resend-interval", int64(watchdogDefaults.ResendInterval), "reminder interval in minutes")
	f.StringVar(&endpoint, "endpoint", "", "pinned runtime endpoint")
	f.StringVar(&pin, "fingerprint", "", "verified local certificate fingerprint")
	f.StringVar(&tokenFile, "token-file", "", "private enrollment token file")
	f.StringVar(&documentFile, "file", "", "private complete snapshot file")
	f.StringVar(&members, "probes", "", "complete desired assignment set")
	f.StringVar(&bindingsFile, "bindings-file", "", "private assignment resource references")
	f.Int64Var(&monitorID, "monitor-id", 0, "hub monitor ID")
	f.Int64Var(&revision, "expected-revision", 0, "current revision")
	f.StringVar(&commandID, "command-id", "", "immutable command UUID, retained for retries")
	f.StringVar(&sourceAlertID, "source-alert-id", "", "original source incident UUID")
	f.StringVar(&actor, "actor", "", "operator display name")
	f.StringVar(&noteFile, "note-file", "", "optional private ACK note file")
	f.Int64Var(&assignmentGeneration, "assignment-generation", 0, "original incident assignment generation")
	f.StringVar(&rotationID, "rotation-id", "", "immutable rotation UUID, retained for retries")
	f.Int64Var(&credentialVersion, "credential-version", 0, "new monotonically increasing credential version")
	f.Int64Var(&certificateVersion, "certificate-version", 0, "new monotonically increasing certificate version")
	f.IntVar(&certificateDays, "valid-for-days", 365, "source certificate validity days, 1 through 3650")
	f.DurationVar(&commandTTL, "ttl", 24*time.Hour, "ACK validity duration, at most 168h")
	if f.Parse(args[1:]) != nil || f.NArg() != 0 || cfg.ProbeSecretKeyFile == "" || revision < 0 {
		_, _ = io.WriteString(stderr, probeAdminUsage)
		return 2
	}
	if args[0] != "assign" && (!domain.ValidHubID(probeID) || probeID == domain.LocalProbeID) {
		_, _ = io.WriteString(stderr, "A canonical remote probe ID is required\n")
		return 2
	}
	fail := func(message string) int { _, _ = fmt.Fprintln(stderr, message); return 1 }
	protector, err := auth.NewProbeConfigProtectorFromFile(ctx, cfg.ProbeSecretKeyFile)
	if err != nil {
		return fail("Hub protection key is unavailable")
	}
	policy, err := probe.LoadEndpointPolicy(cfg.ProbeEndpointPolicyFile)
	if err != nil {
		return fail("Probe endpoint policy is invalid")
	}
	db, err := openDB(cfg, logger.New("error"))
	if err != nil {
		return fail("Hub database is unavailable")
	}
	defer func() { _ = db.Close() }()
	if repository.RunMigrationsWithPolicy(db.DB, cfg.DBEngine, migrationLockPolicy(cfg)) != nil {
		return fail("Hub migrations failed")
	}
	repos := wireRepositories(cfg.DBEngine, db)
	installation, err := services.NewProbeInstallationService(repos.probeInstallation).InitializeOrVerify(ctx, protector, cfg.ProbeHubID)
	if err != nil {
		return fail("Hub installation verification failed")
	}
	owner, err := uuid.NewRandom()
	if err != nil {
		return fail("Connector owner unavailable")
	}
	connections := repository.NewProbeConnectorStore(db)
	configs := services.NewProbeConfigService(repos.probeConfig, probe.ConfigInspector{}, protector)
	connector, err := services.NewProbeConnectorService(connections, connections, connections, protector, configs, probe.NewHubTransport(policy), installation.HubID, owner.String(), func(f int, h time.Duration) time.Duration { return probe.ReconnectDelay(f, h, rand.Float64()) })
	if err != nil {
		return fail("Connector initialization failed")
	}
	if slices.Contains([]string{"prepare-reset", "activate-reset", "reset-status"}, args[0]) {
		return runProbeAdminReset(ctx, repository.NewProbeStreamResetStore(db, protector, protector, probe.StreamResetCodec{}), args[0], installation.HubID, probeID, resetID, previousStreamID, streamID, receiptFile, out, stderr)
	}
	registry := repository.NewProbeRegistryStore(db)
	type assignmentView struct {
		ProbeID          string                  `json:"probe_id"`
		Generation       probe.Decimal           `json:"generation"`
		ResourceBindings []probe.ResourceBinding `json:"resource_bindings"`
	}
	result := struct {
		HubID               string                             `json:"hub_id"`
		ProbeID             string                             `json:"probe_id,omitempty"`
		State               string                             `json:"state"`
		Revision            probe.Decimal                      `json:"revision,omitempty"`
		Assignments         []assignmentView                   `json:"assignments,omitempty"`
		AppliedRevision     *probe.Decimal                     `json:"applied_revision,omitempty"`
		SyncPending         *bool                              `json:"sync_pending,omitempty"`
		Watchdog            *probeAdminWatchdogView            `json:"watchdog,omitempty"`
		AlertChannels       *probeAdminAlertChannelsView       `json:"alert_channels,omitempty"`
		Command             *probeAdminCommandView             `json:"command,omitempty"`
		Rotation            *probeAdminRotationView            `json:"rotation,omitempty"`
		CertificateRotation *probeAdminCertificateRotationView `json:"certificate_rotation,omitempty"`
	}{HubID: installation.HubID, ProbeID: probeID}
	switch args[0] {
	case "rotate-certificate", "certificate-rotation-status":
		if !domain.ValidHubID(rotationID) {
			return fail("A canonical rotation ID is required; retain it for retries")
		}
		commands := repository.NewProbeCommandStore(db, protector, probe.AcknowledgementCodec{}, protector, probe.CredentialCommandCodec{}, probe.CertificateCommandCodec{})
		var rotation *domain.ProbeCertificateRotation
		if args[0] == "rotate-certificate" {
			service, initErr := services.NewProbeCertificateRotationService(commands, connections, protector, probe.CertificateCommandCodec{})
			if initErr != nil {
				return fail("Certificate rotation service unavailable")
			}
			rotation, err = service.Issue(ctx, domain.ProbeCertificateRotationIssue{HubID: installation.HubID, ProbeID: probeID, RotationID: rotationID, CertificateVersion: certificateVersion, ValidForDays: certificateDays})
		} else {
			rotation, err = commands.GetCertificateRotation(ctx, installation.HubID, probeID, rotationID)
		}
		if err != nil {
			return fail("Certificate rotation unavailable or conflicting; verify the original ID, version, validity and current connection")
		}
		result.State, result.CertificateRotation = rotation.State, probeAdminCertificateRotation(rotation)
	case "rotate-credential", "rotation-status":
		if !domain.ValidHubID(rotationID) {
			return fail("A canonical rotation ID is required; retain it for retries")
		}
		commands := repository.NewProbeCommandStore(db, protector, probe.AcknowledgementCodec{}, protector, probe.CredentialCommandCodec{}, probe.CertificateCommandCodec{})
		var rotation *domain.ProbeCredentialRotation
		if args[0] == "rotate-credential" {
			service, initErr := services.NewProbeCredentialRotationService(commands, connections, protector, protector, probe.CredentialCommandCodec{})
			if initErr != nil {
				return fail("Credential rotation service unavailable")
			}
			rotation, err = service.Issue(ctx, domain.ProbeCredentialRotationIssue{HubID: installation.HubID, ProbeID: probeID, RotationID: rotationID, CredentialVersion: credentialVersion})
		} else {
			rotation, err = commands.GetCredentialRotation(ctx, installation.HubID, probeID, rotationID)
		}
		if err != nil {
			return fail("Rotation unavailable or conflicting; verify the original ID, version and current connection")
		}
		result.State, result.Rotation = rotation.State, probeAdminRotation(rotation)
	case "ack", "command-status":
		if !domain.ValidHubID(commandID) {
			return fail("A canonical command ID is required; retain it for retries")
		}
		commands := repository.NewProbeCommandStore(db, protector, probe.AcknowledgementCodec{}, protector, probe.CredentialCommandCodec{}, probe.CertificateCommandCodec{})
		var command *domain.ProbeCommand
		if args[0] == "ack" {
			var note *string
			if noteFile != "" {
				content, readErr := readPrivateProbeInput(noteFile, 4096)
				if readErr != nil {
					return fail("ACK note file must be private and bounded")
				}
				value := string(content)
				clear(content)
				note = &value
			}
			service, initErr := services.NewProbeCommandService(commands, connections, protector, probe.AcknowledgementCodec{}, probe.CredentialCommandCodec{}, probe.CertificateCommandCodec{})
			if initErr != nil {
				return fail("Command service unavailable")
			}
			command, err = service.IssueAcknowledgement(ctx, domain.ProbeAcknowledgementIssue{CommandID: commandID, HubID: installation.HubID, ProbeID: probeID, SourceAlertID: sourceAlertID, AssignmentGeneration: assignmentGeneration, ActorDisplayName: actor, Note: note, Lifetime: commandTTL})
		} else {
			command, err = commands.GetCommand(ctx, installation.HubID, probeID, commandID)
		}
		if err != nil {
			return fail("Command unavailable or conflicting; verify the original incident, generation and unchanged retry options")
		}
		result.State, result.Command = command.Status, probeAdminCommand(command)
	case "register":
		// Validate the network trust tuple before creating even a registration.
		if _, err := probe.NewPinnedHTTPClient(endpoint, pin, policy); err != nil || !domain.ValidHubID(streamID) {
			return fail("Invalid endpoint, pin or stream ID")
		}
		if _, err := probeAdminRegistration(ctx, registry, probeID, key, name, location); err != nil {
			return fail(err.Error())
		}
		c, err := connector.Prepare(ctx, probeID, streamID, endpoint, pin)
		if err != nil {
			return fail("Credential preparation failed; existing identity was retained")
		}
		result.State = c.State
	case "enroll":
		token, err := readPrivateProbeInput(tokenFile, 256)
		if err != nil {
			return fail("Enrollment token file must be private and bounded")
		}
		defer clear(token)
		if connector.Enroll(ctx, probeID, strings.TrimSpace(string(token))) != nil {
			return fail("Enrollment failed; retain prepared credentials and retry runtime connection before issuing another token")
		}
		result.State = "enrollment_applied"
	case "assign":
		if monitorID <= 0 || members == "" {
			return fail("Monitor ID and complete probe assignment set are required")
		}
		current, err := repos.probeAssignments.GetByMonitorID(ctx, monitorID)
		if err != nil {
			return fail("Monitor assignment state is unavailable")
		}
		desiredMembers := strings.Split(members, ",")
		bindings, err := readProbeAssignmentBindings(ctx, bindingsFile)
		if err != nil {
			return fail("Assignment binding file must be a private bounded JSON array of probe_id, binding_key and kind")
		}
		if refusal := probeAdminAssignGate(ctx, repos.hubWorkerReadiness, cfg, desiredMembers); refusal != "" {
			return fail(refusal)
		}
		set, err := repository.NewProbeAssignmentStore(db).ReplaceWithBindings(ctx, monitorID, revision, desiredMembers, current.HealthPolicy, current.AlertDelivery, bindings)
		if err != nil {
			return fail("Assignment replacement failed; check the current revision and enabled registrations")
		}
		result.State, result.Revision = "assigned", probe.Decimal(set.Revision)
		for _, member := range set.Assignments {
			view := assignmentView{ProbeID: member.ProbeID, Generation: probe.Decimal(member.Generation), ResourceBindings: []probe.ResourceBinding{}}
			if member.ResourceBinding != nil {
				view.ResourceBindings = append(view.ResourceBindings, probe.ResourceBinding(*member.ResourceBinding))
			}
			result.Assignments = append(result.Assignments, view)
		}
	case "prepare":
		if _, err := connections.GetConnection(ctx, probeID); err != nil {
			return fail("Prepare registration credentials before configuration")
		}
		document, err := readPrivateProbeInput(documentFile, domain.MaxProbeConfigBytes)
		if err != nil {
			return fail("Snapshot file must be private and bounded")
		}
		defer clear(document)
		target := domain.ProbeConfigTarget{HubID: installation.HubID, ProbeID: probeID}
		resolved, err := probe.NewHubConfigDecoder(checker.Get, notifier.Get).DecodeEdge(ctx, document, target)
		if err != nil {
			return fail("Snapshot is invalid or requires unsupported edge features")
		}
		for _, a := range resolved.Assignments {
			set, err := repos.probeAssignments.GetByMonitorID(ctx, a.Monitor.ID)
			if err != nil {
				return fail("Snapshot assignment is not registered in the hub")
			}
			matches := false
			for _, member := range set.Assignments {
				if member.ProbeID == probeID && member.Generation == a.Generation {
					matches = true
				}
			}
			if !matches {
				return fail("Snapshot generation differs from the hub assignment")
			}
		}
		metadata, err := configs.Prepare(ctx, target, document, revision)
		if err != nil {
			return fail("Snapshot preparation failed; check expected revision and immutable revision bytes")
		}
		result.State, result.Revision = "prepared", probe.Decimal(metadata.Revision)
	case "watchdog":
		explicitEnabled := false
		f.Visit(func(option *flag.Flag) { explicitEnabled = explicitEnabled || option.Name == "enabled" })
		settings, err := probeAdminWatchdogSettings(enabled, lostSeconds, recoverSeconds, resendMinutes, channelIDs)
		if err != nil || !explicitEnabled {
			return fail("Complete watchdog settings require explicit --enabled=true|false, at least 30 lost seconds, bounded positive seconds and unique notification IDs")
		}
		saved, err := repository.NewProbeWatchdogSettingsStore(db).Replace(ctx, probeID, revision, settings)
		if err != nil {
			return fail("Watchdog settings failed; check current settings revision, enabled registration and notification IDs")
		}
		result.State, result.Watchdog = "watchdog_saved", probeAdminWatchdog(saved)
	case "alert-channels":
		explicitChannels := false
		f.Visit(func(option *flag.Flag) { explicitChannels = explicitChannels || option.Name == "notifications" })
		channels, err := probeAdminAlertChannelList(channelIDs, hiddenTargetIDs)
		if err != nil || !explicitChannels {
			return fail("A complete alert channel list requires explicit --notifications with unique notification IDs; --hide-target may only name IDs from that list")
		}
		saved, err := repository.NewProbeAlertChannelStore(db).Replace(ctx, probeID, revision, channels)
		if err != nil {
			return fail("Alert channels failed; check current list revision, enabled registration and notification IDs")
		}
		result.State, result.AlertChannels = "alert_channels_saved", probeAdminAlertChannels(saved)
	case "status":
		c, err := connections.GetConnection(ctx, probeID)
		if err != nil {
			return fail("Probe connection is not registered")
		}
		result.State = c.State
		latest, readErr := configs.LatestRevision(ctx, probeID)
		result.Revision, err = probe.Decimal(latest), readErr
		if err != nil {
			return fail("Prepared configuration is unavailable")
		}
		appliedRevision := probe.Decimal(0)
		active, err := repository.NewProbeActivationStore(db, probe.LocalConfigEncoder{}).GetActive(ctx, probeID)
		if err == nil {
			appliedRevision = probe.Decimal(active.Revision)
		} else if !errors.Is(err, ports.ErrNotFound) {
			return fail("Applied configuration receipt is unavailable")
		}
		pending := result.Revision > appliedRevision
		result.AppliedRevision, result.SyncPending = &appliedRevision, &pending
		settings, err := repository.NewProbeWatchdogSettingsStore(db).Get(ctx, probeID)
		if err != nil {
			return fail("Watchdog settings are unavailable")
		}
		result.Watchdog = probeAdminWatchdog(settings)
		channels, err := repository.NewProbeAlertChannelStore(db).Get(ctx, probeID)
		if err != nil {
			return fail("Alert channels are unavailable")
		}
		result.AlertChannels = probeAdminAlertChannels(channels)
	}
	if json.NewEncoder(out).Encode(result) != nil {
		return fail("Result output failed")
	}
	return 0
}

// probeAdminRegistration resolves the registration for one explicit operator
// `register`: create it when absent, refuse any identity mismatch, and adopt a
// restored disabled identity by re-enabling it. Backup import creates remote
// identities disabled pending reenrollment, so this is the documented
// reenrollment entry point — it runs before the runtime credential is prepared.
// probeAdminAssignGate applies the T34 fleet gate to the operator CLI's assign
// path and returns the refusal to show the operator, or "" when the write may
// proceed.
//
// The CLI is gated for the same reason the admin API is: `assign` hands live work
// to a remote probe immediately, and an explicit administrative tool is exactly
// what an operator reaches for mid-rollout. Leaving it open would make the
// guarantee something the API enforces but the fleet does not. Restore stays
// exempt — that is disaster recovery, and it creates identities disabled pending
// reenrollment rather than assigning live work.
//
// Worker identities go into the CLI message on purpose. This is an operator
// console pointed at their own infrastructure, and naming the stragglers is the
// actionable part; the same detail is kept out of the HTTP response body.
func probeAdminAssignGate(ctx context.Context, readiness ports.HubWorkerReadiness, cfg Config, members []string) string {
	err := services.NewFleetActivationGate(readiness, fleetLeaseLookback(cfg)).
		EnsureRemoteActivationAllowed(ctx, members)
	switch {
	case err == nil:
		return ""
	case errors.Is(err, services.ErrFleetNotAssignmentAware):
		return "Remote activation refused: " + err.Error() + ". Finish the hub worker rollout, then retry."
	default:
		return "Remote activation refused: hub worker readiness could not be verified."
	}
}

func probeAdminRegistration(ctx context.Context, registry ports.ProbeRegistryRepository, probeID, key, name, location string) (*domain.Probe, error) {
	p, err := registry.GetByID(ctx, probeID)
	if errors.Is(err, ports.ErrNotFound) {
		p = &domain.Probe{ID: probeID, Key: key, Name: name, Location: location, Kind: domain.ProbeKindRemote, Enabled: true}
		err = registry.Create(ctx, p)
	}
	if err != nil {
		return nil, errProbeRegistrationConflict
	}
	if p.Key != key || p.Name != name || p.Location != location {
		return nil, errProbeRegistrationConflict
	}
	if !p.Enabled {
		p.Enabled = true
		if err := registry.Update(ctx, p, p.Revision); err != nil {
			return nil, errProbeReenableFailed
		}
	}
	return p, nil
}

var (
	errProbeRegistrationConflict = errors.New("registration conflict or invalid registration")
	errProbeReenableFailed       = errors.New("restored registration could not be re-enabled")
)

type probeAdminWatchdogView struct {
	Revision            probe.Decimal `json:"revision"`
	Enabled             bool          `json:"enabled"`
	LostAfterSeconds    int32         `json:"lost_after_seconds"`
	RecoverAfterSeconds int32         `json:"recover_after_seconds"`
	ResendInterval      int32         `json:"resend_interval"`
	NotificationIDs     []int64       `json:"notification_ids"`
}

func probeAdminWatchdog(s domain.ProbeWatchdogSettings) *probeAdminWatchdogView {
	return &probeAdminWatchdogView{Revision: probe.Decimal(s.Revision), Enabled: s.Enabled, LostAfterSeconds: s.LostAfterSeconds, RecoverAfterSeconds: s.RecoverAfterSeconds, ResendInterval: s.ResendInterval, NotificationIDs: append([]int64{}, s.NotificationIDs...)}
}

func probeAdminWatchdogSettings(enabled bool, lost, recoverAfter, resend int64, channels string) (domain.ProbeWatchdogSettings, error) {
	var s domain.ProbeWatchdogSettings
	if lost < 1 || lost > 1<<31-1 || recoverAfter < 1 || recoverAfter > 1<<31-1 || resend < 0 || resend > 1<<31-1 {
		return s, domain.ErrValidation
	}
	s = domain.ProbeWatchdogSettings{Enabled: enabled, LostAfterSeconds: int32(lost), RecoverAfterSeconds: int32(recoverAfter), ResendInterval: int32(resend), NotificationIDs: []int64{}}
	ids, err := probeAdminNotificationIDs(channels)
	if err != nil {
		return s, err
	}
	s.NotificationIDs = ids
	return s, domain.ValidateProbeWatchdogInput(s)
}

// probeAdminNotificationIDs parses a comma-separated ID list. Empty means none.
func probeAdminNotificationIDs(list string) ([]int64, error) {
	ids := []int64{}
	if list == "" {
		return ids, nil
	}
	for text := range strings.SplitSeq(list, ",") {
		id, err := strconv.ParseInt(text, 10, 64)
		if err != nil || strconv.FormatInt(id, 10) != text {
			return nil, domain.ErrValidation
		}
		ids = append(ids, id)
	}
	return ids, nil
}

type probeAdminAlertChannelView struct {
	NotificationID int64 `json:"notification_id"`
	IncludeTarget  bool  `json:"include_target"`
}

type probeAdminAlertChannelsView struct {
	Revision probe.Decimal                `json:"revision"`
	Channels []probeAdminAlertChannelView `json:"channels"`
}

func probeAdminAlertChannels(s domain.ProbeAlertChannels) *probeAdminAlertChannelsView {
	view := &probeAdminAlertChannelsView{Revision: probe.Decimal(s.Revision), Channels: make([]probeAdminAlertChannelView, 0, len(s.Channels))}
	for _, channel := range s.Channels {
		view.Channels = append(view.Channels, probeAdminAlertChannelView(channel))
	}
	return view
}

func probeAdminAlertChannelList(notifications, hiddenTargets string) ([]domain.ProbeAlertChannel, error) {
	ids, err := probeAdminNotificationIDs(notifications)
	if err != nil {
		return nil, err
	}
	hidden, err := probeAdminNotificationIDs(hiddenTargets)
	if err != nil {
		return nil, err
	}
	for _, id := range hidden {
		if !slices.Contains(ids, id) {
			return nil, domain.ErrValidation
		}
	}
	channels := make([]domain.ProbeAlertChannel, 0, len(ids))
	for _, id := range ids {
		channels = append(channels, domain.ProbeAlertChannel{NotificationID: id, IncludeTarget: !slices.Contains(hidden, id)})
	}
	return channels, domain.ValidateProbeAlertChannels(domain.ProbeAlertChannels{Channels: channels})
}

func readPrivateProbeInput(path string, limit int) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() > int64(limit) {
		return nil, errors.New("invalid private input file")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, errors.New("input unavailable")
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, int64(limit)+1))
	if err != nil || len(data) > limit {
		clear(data)
		return nil, errors.New("input exceeds bound")
	}
	return data, nil
}
