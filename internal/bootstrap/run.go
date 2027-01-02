package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"

	// Module-root package is `assets` (//go:embed web/dist); import path is the module path.
	phxassets "github.com/fiztoz/uptime-phoenix"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/auth"
	checkeradapter "github.com/fiztoz/uptime-phoenix/internal/adapters/checker"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/eventbus"
	httppkg "github.com/fiztoz/uptime-phoenix/internal/adapters/http"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/http/handlers"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/http/middleware"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/logger"
	phoenixmcp "github.com/fiztoz/uptime-phoenix/internal/adapters/mcp"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/metrics"
	notifieradapter "github.com/fiztoz/uptime-phoenix/internal/adapters/notifier"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/probe"
	repo "github.com/fiztoz/uptime-phoenix/internal/adapters/repository"
	mariadbrepo "github.com/fiztoz/uptime-phoenix/internal/adapters/repository/mariadb"
	sqliterepo "github.com/fiztoz/uptime-phoenix/internal/adapters/repository/sqlite"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/scheduler"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/telemetry"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/ws"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

// Run starts Phoenix with the given configuration and blocks until shutdown.
func Run(cfg Config) error {
	trustedProxyCIDRs, err := parseTrustedProxyCIDRs(cfg.TrustedProxyCIDRs)
	if err != nil {
		return err
	}
	if err := validateProbePreflightConfig(cfg); err != nil {
		return err
	}
	if err := validateProbeInstallConfig(cfg); err != nil {
		return err
	}
	if cfg.ProbesEnabled && cfg.ProbeSecretKeyFile == "" {
		return fmt.Errorf("PROBES_ENABLED requires PROBE_SECRET_KEY_FILE")
	}
	if err := validateJWTExpireHours(cfg.JWTExpireH); err != nil {
		return err
	}

	log := logger.New(cfg.LogLevel)
	log.Info("phoenix starting", "port", cfg.Port, "db_engine", cfg.DBEngine, "mode", cfg.Mode)

	ctx, cancelRuntime := context.WithCancel(context.Background())
	defer cancelRuntime()
	otelShutdown, err := telemetry.Init(ctx, telemetry.Config{
		Endpoint:    cfg.OTELEndpoint,
		ServiceName: cfg.OTELService,
	})
	if err != nil {
		log.Error("opentelemetry init failed", "error", err)
		return err
	}
	defer func() { _ = otelShutdown(context.Background()) }()

	db, err := openDB(cfg, log)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()

	if err := repo.RunMigrationsWithPolicy(db.DB, cfg.DBEngine, migrationLockPolicy(cfg)); err != nil {
		log.Error("failed to run migrations", "error", err)
		return err
	}
	log.Info("database migrations complete")

	repos := wireRepositories(cfg.DBEngine, db)

	var protector ports.ProbeConfigProtector
	var credentialProtector ports.ProbeCredentialProtector
	var commandProtector ports.ProbeCommandProtector
	var installationHubID string
	if cfg.ProbeSecretKeyFile != "" {
		p, err := auth.NewProbeConfigProtectorFromFile(ctx, cfg.ProbeSecretKeyFile)
		if err != nil {
			log.Error("failed to load probe secret key", "error", err)
			return fmt.Errorf("probe secret key: %w", err)
		}
		protector = p
		credentialProtector = p
		commandProtector = p
		installationSvc := services.NewProbeInstallationService(repos.probeInstallation)
		inst, err := installationSvc.InitializeOrVerify(ctx, protector, cfg.ProbeHubID)
		if err != nil {
			log.Error("failed to initialize or verify probe installation", "error", err)
			return fmt.Errorf("probe installation: %w", err)
		}
		log.Info("probe installation verified", "hub_id", inst.HubID)
		installationHubID = inst.HubID
	}

	if err := repo.RequireSafeOperativeStartup(ctx, db, protector != nil, cfg.ProbesEnabled); err != nil {
		return fmt.Errorf("operative authority requires protected probe runtime: %w", err)
	}
	jwtAuth := auth.NewJWTAuthenticator(cfg.JWTSecret, cfg.JWTExpireH, repos.user)
	totpProvider := auth.NewTOTPProvider(cfg.TOTPIssuer)

	authOpts := []services.AuthServiceOption{services.WithFactorManagementTickets(repos.factorTickets), services.WithSelfServiceKeyMaxAge(cfg.SelfServiceKeyMaxAgeDays)}
	webAuthnProvider, waErr := auth.NewWebAuthnProvider(auth.WebAuthnConfig{
		RPID:          cfg.WebAuthnRPID,
		RPDisplayName: cfg.WebAuthnRPName,
		RPOrigins:     splitAndTrim(cfg.WebAuthnRPOrigins),
	})
	if waErr != nil {
		// Passkeys are an optional feature: log and continue without them so a
		// bad RP config never blocks the rest of auth from starting.
		log.Error("webauthn provider init failed, passkeys disabled", "error", waErr)
	} else {
		authOpts = append(authOpts, services.WithWebAuthn(webAuthnProvider, repos.webAuthnCred))
		log.Info("webauthn (passkey) provider initialized", "rp_id", cfg.WebAuthnRPID)
	}

	if oidcOpt, oidcErr := buildOIDCOption(cfg, repos, log); oidcErr != nil {
		// Misconfiguration is fatal when the operator set an issuer — do not
		// silently boot with SSO half-on.
		log.Error("oidc provider init failed", "error", oidcErr)
		return fmt.Errorf("oidc: %w", oidcErr)
	} else if oidcOpt != nil {
		authOpts = append(authOpts, oidcOpt)
	}

	setupToken := services.FirstUserSetupToken(cfg.JWTSecret)
	authOpts = append(authOpts, services.WithFirstUserSetupToken(setupToken))
	authSvc := services.NewAuthService(repos.user, repos.apiKey, jwtAuth, totpProvider, authOpts...)
	log.Info("auth service initialized")

	if cfg.BootstrapUsername != "" && cfg.BootstrapPassword != "" {
		if err := bootstrapUser(context.Background(), authSvc, repos.user, cfg.BootstrapUsername, cfg.BootstrapPassword); err != nil {
			log.Error("bootstrap user failed", "error", err)
			return err
		}
	} else if n, err := repos.user.Count(context.Background()); err == nil && n == 0 {
		// Without the token, the first visitor to a fresh public instance
		// would become admin (#92).
		log.Warn("no users yet: create the first admin in the web UI with this one-time setup token, or set BOOTSTRAP_USERNAME and BOOTSTRAP_PASSWORD",
			"setup_token", setupToken)
	}

	_ = checkeradapter.Get
	_ = notifieradapter.Get

	bus := wireEventBus(cfg, log)
	defer bus.Close()

	monitorSvc := services.NewMonitorService(repos.monitor, bus)
	// T34 activation gate for the two HTTP-facing remote-write entry points
	// (assignment replacement and create/clone with assignments). The operator
	// CLI's assign command builds its own from the same store and lookback. The
	// lookback follows the configured shard lease TTL so a running worker cannot
	// look dead.
	fleetGate := services.NewFleetActivationGate(repos.hubWorkerReadiness, fleetLeaseLookback(cfg))
	monitorSvc.SetAssignmentProvisioning(repos.probeAssignWriter, repos.probeRegistry, checkeradapter.CapabilityInspector{}, fleetGate)
	monitorSvc.SetAssignmentReader(repos.probeAssignments)
	monitorSvc.SetAggregatePagingEnabled(cfg.ProbesAggregatePagingEnabled)
	monitorSvc.SetProxyRepo(repos.proxy)
	// Without this the service rejects every monitor that carries a GroupID, so
	// filing a monitor into a group would fail at runtime while the tests (which
	// wire the repo themselves) stay green.
	monitorSvc.SetGroupRepo(repos.monitorGroup)
	monitorSvc.SetDefaultNotificationLinker(repos.notification, repos.monitorNotif)
	monitorSvc.SetConditionRepository(repos.monitorCondition)
	proxySvc := services.NewProxyService(repos.proxy)
	monitorGroupSvc := services.NewMonitorGroupService(repos.monitorGroup, repos.monitor, repos.heartbeat, log)
	// Deleting a group re-homes its monitors; without the bus, open browsers keep
	// showing them inside the folder that no longer exists.
	monitorGroupSvc.SetEventBus(bus)
	heartbeatSvc := services.NewHeartbeatService(repos.heartbeat, bus)
	heartbeatSvc.SetTLSInfoRepo(repos.tlsInfo)
	heartbeatSvc.SetRegionalRecorder(repos.probeAssignments, repos.localHeartbeat)
	healthSvc := services.NewMonitorHealthService(repos.monitor, repos.probeAssignments, repos.regionalCommit, nil)
	healthSvc.SetProjections(repos.projections)
	heartbeatSvc.SetOverallProjector(healthSvc)
	heartbeatSvc.SetAggregateStatus(healthSvc)
	monitorGroupSvc.SetAggregateStatus(healthSvc)

	notificationSvc := services.NewNotificationService(repos.notification, repos.monitorNotif)
	notificationSvc.SetEventBus(bus)
	notificationSvc.SetTemplateRepository(repos.notificationTemplate)
	notificationTemplateSvc := services.NewNotificationTemplateService(repos.notificationTemplate)
	// Folder alerting: without this the group attach/detach routes fail closed
	// rather than 2xx-ing into the void, and no folder ever alerts.
	notificationSvc.SetGroupNotificationRepo(repos.groupNotif)
	notificationSvc.SetProbeAlertChannelReader(repo.NewProbeAlertChannelStore(db))
	// Reverse-assignment UI (GET /api/notifications/:id/assignments) resolves
	// monitor and folder names from these lookups.
	notificationSvc.SetAssignmentLookups(repos.monitor, repos.monitorGroup)
	for _, t := range []string{
		"telegram", "discord", "slack", "smtp", "webhook",
		"teams", "mattermost", "gotify",
		"bark", "feishu", "line",
	} {
		if sender, ok := notifieradapter.Get(t); ok {
			notificationSvc.RegisterSender(sender)
			log.Info("notification sender registered", "type", t)
		}
	}

	passwordHasher := auth.NewPasswordHasher()
	statusPageSvc := services.NewStatusPageService(
		repos.statusPage,
		repos.incident,
		repos.cname,
		repos.spMonitor,
		repos.monitor,
		repos.heartbeat,
		passwordHasher,
	)
	feedTokenCodec := auth.NewStatusFeedTokenCodec(cfg.JWTSecret)
	statusPageSvc.SetFeedTokenCodec(feedTokenCodec)
	// Public status cert expiry surface (Sprint C F2.1 public slice).
	statusPageSvc.SetTLSInfoRepo(repos.tlsInfo)
	statusPageSvc.SetIncidentUpdateRepo(repos.incidentUpdate)

	// Status-page email subscriptions (Sprint C F3.1). Requires PUBLIC_URL and a
	// per-page active SMTP notification channel; empty PublicURL disables mail.
	tokenCodec := auth.NewSubscriberTokenCodec(cfg.JWTSecret)
	txMailer := notifieradapter.NewTransactionalSMTP()
	subscriptionSvc := services.NewSubscriptionService(
		repos.statusPage,
		repos.spSubscriber,
		repos.notification,
		tokenCodec,
		txMailer,
		passwordHasher,
		cfg.PublicURL,
	)
	statusPageSvc.SetIncidentNotifier(subscriptionSvc)
	statusPageSvc.SetSubscriptionAvailability(subscriptionSvc)
	statusPageSvc.SetAggregateStatus(healthSvc)
	if cfg.ProbesEnabled {
		statusPageSvc.SetRegionalHealth(healthSvc)
	}

	tagSvc := services.NewTagService(repos.tag, repos.monitorTag)
	notificationSvc.SetTagReader(tagSvc)
	statusPageSvc.SetTagReader(tagSvc)
	cronEval := scheduler.NewCronEvaluator()
	maintenanceSvc := services.NewMaintenanceService(repos.maintenance, repos.maintMonitor, cronEval)
	// Maintenance create/reschedule fan-out to status-page email subscribers.
	maintenanceSvc.SetAnnouncementNotifier(subscriptionSvc)
	subscriptionSvc.SetSchedules(cronEval)
	conditionSvc := services.NewMonitorConditionService(repos.monitorCondition, notificationSvc, maintenanceSvc, bus)
	heartbeatSvc.SetConditionEvaluator(conditionSvc)
	heartbeatSvc.SetMaintenance(maintenanceSvc)
	heartbeatSvc.SetHistoryClearStore(repo.NewHistoryClearStore(db))

	// The single authorization choke point. Every handler, every middleware and the
	// WebSocket hub resolve "may this user see / do this?" through this one service
	// — see services.AccessService. All four repos are required: without the group
	// and monitor repos a group grant cannot be expanded, and the service would
	// (correctly, but uselessly) fail closed on every non-admin.
	accessSvc := services.NewAccessService(repos.user, repos.userPerm, repos.monitorGroup, repos.monitor)
	// Health reads fail closed without the access choke point: every M5 regional
	// route would 404 even for monitors the caller owns.
	healthSvc.SetAccess(accessSvc)
	accessSvc.SetEventBus(bus)
	// Outbound reach (#88): monitor checks and notification deliveries reach
	// what their owner may reach. AccessService decides; netguard enforces.
	accessSvc.SetNotificationRepository(repos.notification)
	notificationSvc.SetOutboundTrustResolver(accessSvc)
	authSvc.SetUserChangeHook(accessSvc.InvalidateUser)
	regionalSvc := services.NewMonitorRegionalService(healthSvc, repos.probeRegistry)
	regionalSvc.SetDiagnostics(repos.probeDiagnostics)
	regionalSvc.SetHistory(repo.NewRegionalCommitStore(db), repos.probeAssignments)
	if cfg.ProbesEnabled {
		deliveryConfigs := repo.NewRemoteProbeConfigSyncStore(db, nil, probe.NewHubConfigDecoder(checkeradapter.Get, notifieradapter.Get), protector)
		if err := regionalSvc.SetDeliveryConfigReader(installationHubID, deliveryConfigs); err != nil {
			return err
		}
		localDeliveryConfigs := repo.NewLocalProbeDeliveryConfigStore(db, probe.NewLocalDeliveryConfigDecoder(checkeradapter.Get, notifieradapter.Get), protector)
		if err := regionalSvc.SetLocalDeliveryConfigReader(localDeliveryConfigs); err != nil {
			return err
		}
	}
	fleetSvc := services.NewProbeFleetService(repos.probeDiagnostics)
	hub := ws.NewHub(bus, repos.monitor, repos.heartbeat, accessSvc, tagSvc, slog.Default())
	hub.SetOverallStatus(repo.NewRegionalCommitStore(db))
	browserPublisher := handlers.NewRegionalBrowserPublisher(regionalSvc, fleetSvc, repo.NewRegionalCommitStore(db), bus, hub.BroadcastRegional, hub.ActiveConnections)
	if cfg.ProbesEnabled && cfg.Mode != "worker" {
		go browserPublisher.Run(ctx)
	}
	log.Info("access service initialized")

	backupSvc := services.NewBackupService(
		repos.monitor,
		repos.monitorGroup,
		repos.notification,
		repos.monitorNotif,
		repos.tag,
		repos.monitorTag,
		repos.statusPage,
		repos.spMonitor,
		repos.cname,
		repos.incident,
		repos.maintenance,
		repos.maintMonitor,
		repos.proxy,
	)
	backupSvc.SetGroupNotificationRepo(repos.groupNotif)
	backupSvc.SetNotificationTemplateRepo(repos.notificationTemplate)
	backupSvc.SetSubscriberRepo(repos.spSubscriber)
	backupSvc.SetProbeRegistry(repos.probeRegistry)
	backupSvc.SetProbeAssignments(repos.probeAssignments)
	backupSvc.SetFleetActivationGate(fleetGate)
	backupSvc.SetMonitorService(monitorSvc)
	backupSvc.SetProxyService(proxySvc)
	backupSvc.SetMonitorGroupService(monitorGroupSvc)
	backupSvc.SetEscalationRepos(repos.escalationPolicy, repos.escalationAssign)
	backupSvc.SetProbeAlertSettings(repo.NewProbeAlertChannelStore(db), repo.NewProbeWatchdogSettingsStore(db))
	backupSvc.SetIncidentUpdateRepo(repos.incidentUpdate)
	backupSvc.SetCronEvaluator(cronEval)

	configSvc := services.NewConfigService(
		repos.configKey,
		repos.tag,
		repos.proxy,
		repos.notification,
		repos.monitorGroup,
		repos.monitor,
		repos.monitorTag,
		repos.monitorNotif,
		repos.groupNotif,
		repos.statusPage,
		repos.spMonitor,
		repos.maintenance,
		repos.maintMonitor,
		passwordHasher,
	)
	configSvc.SetProbeRegistry(repos.probeRegistry)
	configSvc.SetProbeAssignments(repos.probeAssignments)
	configSvc.SetProbeAlertChannels(repo.NewProbeAlertChannelStore(db))
	configSvc.SetAggregatePagingEnabled(cfg.ProbesAggregatePagingEnabled)
	configSvc.SetFleetActivationGate(fleetGate)
	configSvc.SetCronEvaluator(cronEval)

	// Wire automatic alerting: the dispatcher turns confirmed status transitions
	// into notifications (with maintenance suppression and resend throttling).
	// It runs inside the heartbeat path, in the monitor's owning worker, so each
	// transition alerts exactly once even under sharded/HA deployments.
	// On recovery it also auto-resolves status-page incidents when the flag is set.
	// F2.2: alert lifecycle entity + ack suppression of resends.
	alertSvc := services.NewAlertService(repos.alert)
	heartbeatHistory, ok := repos.heartbeat.(ports.HeartbeatConfirmedReader)
	if !ok {
		return fmt.Errorf("heartbeat repository can't read confirmed results")
	}
	notifDispatcher := services.NewNotificationDispatcher(notificationSvc, maintenanceSvc)
	notifDispatcher.SetThrottleRepository(repos.notificationThrottle)
	notifDispatcher.SetAssignmentRepository(repos.probeAssignments)
	notifDispatcher.SetAutoResolver(statusPageSvc)
	notifDispatcher.SetAggregateStatus(healthSvc)
	notifDispatcher.SetAlertLifecycle(alertSvc)
	notifDispatcher.SetHeartbeatHistory(heartbeatHistory)
	notifDispatcher.SetPublicURL(cfg.PublicURL)
	// Folder alerting rides the heartbeat path and, when probes are enabled, the
	// worker's committed remote evidence. It does not ride the bus: a
	// bus-subscribed alerter would fire once per worker under Redis fan-out. The
	// remaining race — two workers moving the same folder at once — is closed by
	// the compare-and-set inside GroupAlertService, not by this wiring.
	groupAlertSvc := services.NewGroupAlertService(
		repos.monitorGroup,
		repos.groupNotif,
		repos.monitor,
		repos.heartbeat,
		notificationSvc,
	)
	groupAlertSvc.SetAggregateStatus(healthSvc)
	notifDispatcher.SetGroupEvaluator(groupAlertSvc)
	// F2.3: escalation ladders. StartForAlert runs AFTER the dispatcher's own
	// step-zero notification, and cancellation is wired into AlertService rather
	// than into each caller — ack arrives from the admin API and from the public
	// deep link, resolution from the heartbeat path, and a cancellation forgotten
	// at any one of those sites would keep paging someone who already responded.
	escalationSvc := services.NewEscalationService(
		repos.escalationPolicy,
		repos.escalationAssign,
		repos.alertEscalation,
		repos.alert,
		repos.monitor,
		repos.monitorGroup,
		notificationSvc,
	)
	escalationSvc.SetWorkerID(cfg.WorkerID)
	escalationSvc.SetAssignmentRepository(repos.probeAssignments)
	escalationSvc.SetPublicURL(cfg.PublicURL)
	escalationSvc.SetMonitorState(repos.heartbeat, maintenanceSvc)
	notifDispatcher.SetEscalationStarter(escalationSvc)
	alertSvc.SetEscalationCanceller(escalationSvc)
	heartbeatSvc.SetDispatcher(notifDispatcher)
	// Certificate-expiry alerts (opt-in per monitor). Same owning-worker path as
	// status alerts so Redis fan-out cannot duplicate them (Sprint C F2.1).
	certAlertSvc := services.NewCertificateAlertService(repos.tlsInfo, notificationSvc, maintenanceSvc)
	heartbeatSvc.SetCertAlert(certAlertSvc)
	log.Info("notification dispatcher wired to heartbeat service", "group_alerting", true, "cert_alerts", true, "alert_lifecycle", true, "escalation", true)

	var deliveryConsumer *services.DeliveryOutboxConsumer
	if cfg.ProbeSecretKeyFile != "" && protector != nil {
		inspector := probe.ConfigInspector{}
		preparedSvc := services.NewProbeConfigService(repos.probeConfig, inspector, protector)
		validator := probe.NewLocalConfigValidator(checkeradapter.Get, notifieradapter.Get)
		validationSvc := services.NewLocalProbeConfigValidationService(preparedSvc, validator)
		activationSvc := services.NewLocalProbeConfigActivationService(validationSvc, repos.probeActivation)
		encoder := probe.LocalConfigEncoder{}
		refreshSvc := services.NewLocalProbeConfigRefreshService(
			repos.localProbeConfigSource,
			encoder,
			preparedSvc,
			activationSvc,
			repos.probeActivation,
			repos.probeInstallation,
		)
		preparationReader, ok := repos.probeActivation.(ports.LocalDeliveryPreparationReader)
		if !ok {
			return fmt.Errorf("probe activation repo does not implement local preparation reader")
		}
		refreshSvc.SetDeliveryPreparations(preparationReader)
		roundReconciler, ok := repos.probeActivation.(ports.LocalDeliveryPreparationRoundReconciler)
		if !ok {
			return fmt.Errorf("probe activation repo does not implement local preparation rounds")
		}
		refreshSvc.SetPreparationRounds(roundReconciler)
		refreshSvc.StartEventSubscription(ctx, bus)
		activeCfg, err := refreshSvc.Refresh(ctx)
		switch {
		case err == nil:
			log.Info("probe configuration activated", "revision", activeCfg.Revision)
		case errors.Is(err, domain.ErrValidation) && ctx.Err() == nil:
			// Keep serving: the setting to correct is changed through this API, and
			// the worker started above retries every few seconds.
			log.Error("saved settings could not be applied; the hub's own checks wait until they are", "error", err)
		default:
			log.Error("failed to activate initial probe configuration", "error", err)
			return fmt.Errorf("probe config refresh: %w", err)
		}

		appliedSettings := repo.NewProbeActivationStore(db, encoder, protector)
		heartbeatSvc.SetCheckSettings(appliedSettings)
		heartbeatSvc.SetMonitorNotificationRepo(repos.monitorNotif)
		// The recorder owns availability lifecycle and durable work. Only the
		// consumer performs availability provider I/O in this mode.
		notifDispatcher.SetOutboxDelivery(true)
		reader, ok := repos.probeActivation.(ports.LocalAppliedConfigReader)
		if !ok {
			return domain.ErrValidation
		}
		escalationSvc.SetAppliedConfigReader(reader)
		escalationSvc.SetDeliveryOutbox(repo.NewEscalationOutboxStore(db, encoder))

		consumerCfg := services.DefaultDeliveryConsumerConfig()
		consumerCfg.PublicURL = cfg.PublicURL
		deliveryConsumer = services.NewDeliveryOutboxConsumer(
			repos.deliveryOutbox,
			repos.notification,
			consumerCfg,
		)
		deliveryConsumer.SetAssignmentRepository(repos.probeAssignments)
		deliveryConsumer.SetActivationRepository(appliedSettings)
		deliveryConsumer.SetIncidentRepository(repos.probeIncident)
		deliveryConsumer.SetMonitorNotificationRepository(repos.monitorNotif)
		deliveryConsumer.SetMonitorRepository(repos.monitor)
		deliveryConsumer.SetAlertRepository(repos.alert)
		deliveryConsumer.SetTemplateRepository(repos.notificationTemplate)
		deliveryConsumer.SetMaintenanceChecker(maintenanceSvc)
		deliveryConsumer.SetCronEvaluator(cronEval)
		deliveryConsumer.SetTagReader(tagSvc)
		deliveryConsumer.SetOutboundTrustResolver(accessSvc)
		localAuthority := repo.NewOperativeDeliveryStore(db, probe.DeliveryCutoverCodec{}, commandProtector, nil, encoder, protector)
		deliveryConsumer.SetProviderAuthority(localAuthority, localAuthority)
		for _, t := range []string{
			"telegram", "discord", "slack", "smtp", "webhook",
			"teams", "mattermost", "gotify",
			"bark", "feishu", "line",
		} {
			if sender, ok := notifieradapter.Get(t); ok {
				deliveryConsumer.RegisterSender(sender)
			}
		}
	}

	aggregateSvc := services.NewAggregateService(repos.heartbeat, repos.monitor, log)
	aggregateSvc.SetOverall(healthSvc)
	monitorStatsSvc := services.NewMonitorStatsService(repos.heartbeat, repos.monitor, repos.tlsInfo, aggregateSvc)
	reliabilityReader, ok := repos.heartbeat.(ports.ReliabilityReader)
	if !ok {
		return fmt.Errorf("heartbeat repository does not support reliability transition reads")
	}
	aggregateReader, ok := repos.heartbeat.(ports.AggregateBatchReader)
	if !ok {
		return fmt.Errorf("heartbeat repository does not support batched reliability rollups")
	}
	insightsSvc := services.NewInsightsService(reliabilityReader, aggregateReader, repos.monitor, repos.monitorGroup, accessSvc)
	insightsSvc.SetProjectionReader(repos.projections)
	log.Info("aggregate and insights services initialized")

	metricsExporter := metrics.NewPrometheusExporter()
	insightsSvc.SetObserver(metricsExporter)

	isAPI := cfg.Mode == "all" || cfg.Mode == "api"
	isWorker := cfg.Mode == "all" || cfg.Mode == "worker"
	if isAPI {
		// Only the API serves /metrics. In split mode the workers' checks reach
		// it over the bus.
		go services.CountHeartbeats(bus.Subscribe("heartbeat"), metricsExporter)
	}
	var historyDone chan struct{}
	if isWorker {
		historyDone = make(chan struct{})
		historyService := services.NewProbeHistoryService(repo.NewRegionalCommitStore(db))
		go func() { defer close(historyDone); probeHistoryLoop(ctx, historyService, log) }()
		defer func() { cancelRuntime(); <-historyDone }()
	}
	var connectorDone chan struct{}
	if cfg.ProbesEnabled && isWorker {
		policy, err := probe.LoadEndpointPolicy(cfg.ProbeEndpointPolicyFile)
		if err != nil {
			return err
		}
		owner, err := uuid.NewRandom()
		if err != nil {
			return fmt.Errorf("probe connector owner unavailable")
		}
		// Standby planning cannot be claimed by any delivery consumer and does not
		// attest mode application. Its separate stored lease fences every write.
		standby := services.NewAggregateStandbyService(repo.NewAggregateStandbyStore(db), owner.String())
		standbyDone := make(chan struct{})
		go func() {
			defer close(standbyDone)
			standby.Run(ctx, 5*time.Second, func(err error) { log.Warn("aggregate standby", "error", err) })
		}()
		defer func() { cancelRuntime(); <-standbyDone }()
		replayStore := repo.NewProbeReplayStore(db, probe.NewHubConfigDecoder(checkeradapter.Get, notifieradapter.Get), protector)
		replayStore.SetCommands(commandProtector, probe.AcknowledgementCodec{})
		stateIngest, err := services.NewProbeStateService(replayStore, accessSvc)
		if err != nil {
			return err
		}
		stateIngest.SetGroupAlerter(groupAlertSvc)
		stateIngest.SetBrowserPublisher(browserPublisher)
		stateIngest.SetStatusPageRecovery(healthSvc, statusPageSvc)
		transport := probe.NewHubTransport(policy)
		transport.SetStateIngest(stateIngest)
		deliveryConfig := repo.NewRemoteProbeConfigSyncStore(db, probe.RemoteConfigEncoder{}, probe.NewHubConfigDecoder(checkeradapter.Get, notifieradapter.Get), protector)
		deliveryConfig.SetDeliveryPreparations(probe.DeliveryPreparationCodec{}, commandProtector)
		transport.SetRegionalApplications(deliveryConfig)
		transport.SetDeliveryPreparations(deliveryConfig)
		operativeStore := repo.NewOperativeDeliveryStore(db, probe.DeliveryCutoverCodec{}, commandProtector, deliveryConfig, probe.LocalConfigEncoder{})
		transport.SetDeliveryCutover(cfg.ProbesAggregatePagingEnabled)
		transport.SetCutoverCapabilities(operativeStore)
		operative, err := services.NewOperativeDeliveryService(operativeStore, operativeStore, operativeStore, owner.String(), cfg.ProbesAggregatePagingEnabled, notifieradapter.Get)
		if err != nil {
			return err
		}
		operative.SetOutboundTrustResolver(accessSvc)
		operativeDone := make(chan struct{})
		go func() {
			defer close(operativeDone)
			operative.Run(ctx, func(err error) { log.Warn("operative cutover work unavailable", "error", err) })
		}()
		defer func() { cancelRuntime(); <-operativeDone }()
		connections := repo.NewProbeConnectorStore(db)
		commandStore := repo.NewProbeCommandStore(db, commandProtector, probe.AcknowledgementCodec{}, credentialProtector, probe.CredentialCommandCodec{}, probe.CertificateCommandCodec{})
		commands, err := services.NewProbeCommandService(commandStore, connections, commandProtector, probe.AcknowledgementCodec{}, probe.CredentialCommandCodec{}, probe.CertificateCommandCodec{})
		if err != nil {
			return err
		}
		commands.SetDeliveryPreparationsCodec(probe.DeliveryPreparationCodec{})
		commands.SetDeliveryCutoverCodec(probe.DeliveryCutoverCodec{})
		commands.SetBrowserEvents(bus, repos.probeIncident)
		transport.SetCommands(commands)
		connector, err := services.NewProbeConnectorService(connections, connections, connections, credentialProtector,
			services.NewProbeConfigService(repos.probeConfig, probe.ConfigInspector{}, protector),
			transport, installationHubID, owner.String(),
			func(failures int, healthy time.Duration) time.Duration {
				return probe.ReconnectDelay(failures, healthy, rand.Float64())
			})
		if err != nil {
			return err
		}
		replay, err := services.NewProbeReplayService(replayStore, accessSvc)
		if err != nil {
			return err
		}
		replay.SetGroupAlerter(groupAlertSvc)
		replay.SetBrowserPublisher(browserPublisher)
		replay.SetStatusPageRecovery(healthSvc, statusPageSvc)
		connector.SetReplayIngest(replay)
		connector.SetContactRecorder(connections)
		connector.SetCredentialRotation(commandStore)
		connector.SetCertificateRotation(commandStore)
		connector.SetStreamReset(repo.NewProbeStreamResetStore(db, protector, credentialProtector, probe.StreamResetCodec{}))
		connector.SetConfigSync(repo.NewRemoteProbeConfigSyncStore(db, probe.RemoteConfigEncoder{}, probe.NewHubConfigDecoder(checkeradapter.Get, notifieradapter.Get), protector))
		watchdogStore := repo.NewProbeWatchdogStore(db, protector, probe.EdgeTelemetryEncoder{})
		if err := connector.SetWatchdogFactory(func(ctx context.Context, owner domain.ProbeRuntimeLease) (*services.ProbeWatchdogRuntime, error) {
			connection, err := connections.GetConnection(ctx, owner.ProbeID)
			if err != nil {
				return nil, err
			}
			authority := domain.ProbeWatchdogAuthority{HubID: installationHubID, ProbeID: owner.ProbeID, StreamID: connection.StreamID, RuntimeOwner: owner}
			reader := repo.NewProbeWatchdogConfigReader(watchdogStore, authority, probe.NewHubConfigDecoder(checkeradapter.Get, notifieradapter.Get))
			readAuthority := func(context.Context) (domain.ProbeWatchdogAuthority, error) { return authority, nil }
			runtime, err := services.NewProbeWatchdogRuntime(watchdogStore, reader, readAuthority, "probe")
			if err != nil {
				return nil, err
			}
			delivery, err := services.NewProbeWatchdogDeliveryService(repo.NewRegionalCommitStore(db), reader, watchdogStore, readAuthority, notifieradapter.Get)
			if err != nil {
				return nil, err
			}
			delivery.SetOutboundTrustResolver(accessSvc)
			runtime.SetDelivery(delivery, owner.ProbeID)
			return runtime, nil
		}); err != nil {
			return err
		}
		connectorDone = make(chan struct{})
		go func() {
			defer close(connectorDone)
			connector.Run(ctx, func(err error) { log.Warn("probe connector", "error", err) })
		}()
		defer func() { cancelRuntime(); <-connectorDone }()
		log.Info("probe connector enabled", "owner_id", owner.String())
	}

	// The hub filters every outbound frame against the receiving client's visible
	// monitor set. Without accessSvc it would fail closed and emit nothing.

	// Make dropped events observable. Both the bus subscriber buffer and the
	// per-client send buffer discard on overflow by design; without these counters
	// that loss is invisible and a backlogged install looks identical to an idle
	// one. Wired for whichever bus was selected, so split mode is covered too.
	// The same attach drives phoenix_ws_connections_active from Add/RemoveClient.
	hub.SetDropMetrics(metricsExporter)
	switch b := bus.(type) {
	case *eventbus.MemoryBus:
		b.SetDropMetrics(metricsExporter)
	case *eventbus.RedisBus:
		b.SetDropMetrics(metricsExporter)
	}

	var sched ports.Scheduler
	var schedCancel context.CancelFunc
	var schedDone, escalationsDone chan struct{}
	if isWorker {
		if cfg.WorkerID != "" {
			// Sharded mode: multiple workers share the load via DB leases.
			sharded := scheduler.NewShardedScheduler(
				repos.monitor,
				checkeradapter.Get,
				heartbeatSvc,
				maintenanceSvc,
				slog.Default(),
				scheduler.ShardedSchedulerConfig{
					WorkerID:  cfg.WorkerID,
					BatchSize: cfg.ShardBatchSize,
					LeaseTTL:  time.Duration(cfg.ShardLeaseTTL) * time.Second,
					PollEvery: time.Duration(cfg.ShardPollEvery) * time.Second,
				},
			)
			sharded.SetProxyRepo(repos.proxy)
			sharded.SetOutboundTrustResolver(accessSvc)
			sharded.SetAccessService(accessSvc)
			sharded.SetAssignmentRepo(repos.probeAssignments)
			// Only sharded workers attest: they are the ones enumerable through
			// monitors.worker_id. A local-mode worker holds no lease, so it has no
			// identity to attest under and no mixed-version window (one process,
			// upgraded atomically).
			sharded.SetFleetReadiness(repos.hubWorkerReadiness)
			if cfg.ProbeSecretKeyFile != "" {
				sharded.SetActivationRepo(repos.probeActivation)
			}
			sched = sharded
			log.Info("sharded scheduler configured",
				"worker_id", cfg.WorkerID,
				"batch_size", cfg.ShardBatchSize,
				"lease_ttl", cfg.ShardLeaseTTL,
				"poll_every", cfg.ShardPollEvery,
			)
		} else {
			// Local mode: single worker owns all monitors.
			local := scheduler.NewLocalScheduler(
				repos.monitor,
				repos.heartbeat,
				checkeradapter.Get,
				heartbeatSvc,
				maintenanceSvc,
				slog.Default(),
			)
			local.SetProxyRepo(repos.proxy)
			local.SetOutboundTrustResolver(accessSvc)
			local.SetAccessService(accessSvc)
			local.SetAssignmentRepo(repos.probeAssignments)
			if cfg.ProbeSecretKeyFile != "" {
				local.SetActivationRepo(repos.probeActivation)
			}
			sched = local
		}
		var schedCtx context.Context
		schedCtx, schedCancel = context.WithCancel(context.Background())
		defer schedCancel()
		schedDone = make(chan struct{})
		go func() {
			defer close(schedDone)
			if err := sched.Run(schedCtx); err != nil {
				log.Error("scheduler stopped with error", "error", err)
			}
		}()
		log.Info("scheduler started", "mode", cfg.Mode, "sharded", cfg.WorkerID != "")
		go auditRestrictedMonitorTargets(schedCtx, repos.monitor, accessSvc, log)

		// Start aggregate rollup goroutines.
		go func() {
			aggregateRollupLoop(schedCtx, aggregateSvc, log)
		}()
		// F2.3 escalation runner.
		escalationsDone = make(chan struct{})
		go func() {
			defer close(escalationsDone)
			escalationRunnerLoop(schedCtx, escalationSvc, escalationPollInterval(cfg), log)
		}()
		// Heartbeat retention — prune rows older than HEARTBEAT_RETENTION_DAYS.
		if cfg.HeartbeatRetentionDays > 0 {
			go func() {
				heartbeatRetentionLoop(schedCtx, heartbeatSvc, cfg.HeartbeatRetentionDays, log)
			}()
			age := time.Duration(cfg.HeartbeatRetentionDays) * 24 * time.Hour
			go probeCleanupLoop(schedCtx, "old checks cleanup", age, repo.NewRegionalCommitStore(db).DeleteOldChecks, log)
		} else {
			log.Info("heartbeat retention disabled (HEARTBEAT_RETENTION_DAYS=0)")
		}
		if deliveryConsumer != nil {
			go func() {
				deliveryConsumerLoop(schedCtx, deliveryConsumer, time.Second, log)
			}()
			go probeCleanupLoop(schedCtx, "delivery queue cleanup", finishedDeliveryAge, repo.NewRegionalCommitStore(db).DeleteFinishedDeliveries, log)
			go probeCleanupLoop(schedCtx, "probe configuration cleanup", unusedProbeConfigAge, repo.NewProbeConfigStore(db).DeleteUnused, log)
		}
	}

	healthHandlers := handlers.NewHealthHandlers(func() bool {
		pingCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		return db.PingContext(pingCtx) == nil
	})

	authHandlers := handlers.NewAuthHandlers(authSvc)
	monitorHandlers := handlers.NewMonitorHandlers(monitorSvc, accessSvc, tagSvc, repos.monitorGroup)
	monitorGroupHandlers := handlers.NewMonitorGroupHandlers(monitorGroupSvc, accessSvc)
	notificationHandlers := handlers.NewNotificationHandlers(notificationSvc, accessSvc)
	notificationTemplateHandlers := handlers.NewNotificationTemplateHandlers(notificationTemplateSvc, accessSvc)
	statusPageHandlers := handlers.NewStatusPageHandlers(statusPageSvc)
	statusPageHandlers.SetSubscriptionService(subscriptionSvc)
	feedSvc := services.NewFeedService(
		repos.statusPage,
		repos.incident,
		repos.spMonitor,
		maintenanceSvc,
		passwordHasher,
		cfg.PublicURL,
	)
	feedSvc.SetFeedTokenCodec(feedTokenCodec)
	feedHandlers := handlers.NewFeedHandlers(feedSvc)
	wsHandlers := handlers.NewWSHandlers(hub, authSvc, handlers.WSConfig{
		AllowedOriginPatterns:   splitAndTrim(cfg.WSAllowedOrigins),
		InsecureSkipOriginCheck: cfg.WSAllowAnyOrigin,
	})
	tagHandlers := handlers.NewTagHandlers(tagSvc, accessSvc)
	maintenanceHandlers := handlers.NewMaintenanceHandlers(maintenanceSvc, accessSvc)
	apiKeyHandlers := handlers.NewAPIKeyHandlers(authSvc, accessSvc)
	proxyHandlers := handlers.NewProxyHandlers(proxySvc)
	userHandlers := handlers.NewUserHandlers(authSvc, accessSvc)
	heartbeatHandlers := handlers.NewHeartbeatHandlers(heartbeatSvc, accessSvc)
	conditionHandlers := handlers.NewMonitorConditionHandlers(conditionSvc, accessSvc)
	statsHandlers := handlers.NewStatsHandlers(monitorStatsSvc, accessSvc)
	pushHandler := handlers.NewPushHandler(monitorSvc, heartbeatSvc)
	pushHandler.SetAssignmentRepo(repos.probeAssignments)
	badgeHandlers := handlers.NewBadgeHandlers(repos.monitor, repos.heartbeat, aggregateSvc)
	badgeHandlers.SetAggregateStatus(healthSvc)
	backupHandlers := handlers.NewBackupHandlers(backupSvc)
	configHandlers := handlers.NewConfigHandlers(configSvc)
	alertHandlers := handlers.NewAlertHandlers(alertSvc, accessSvc)
	// The alert list shows each alert's ladder progress. Batched, never per row.
	alertHandlers.SetEscalationReader(escalationSvc)
	escalationHandlers := handlers.NewEscalationHandlers(escalationSvc, accessSvc)
	insightsHandlers := handlers.NewInsightsHandlers(insightsSvc)
	var extensionHandlers *handlers.ExtensionHandlers
	var federation *phoenixmcp.Federation
	if isAPI {
		extensionHandlers = handlers.NewExtensionHandlers(cfg.ExtensionsJSON, accessSvc)
		federation = phoenixmcp.NewFederation(
			phoenixmcp.FederationTarget{ID: cfg.MCPECSFederationID, Gateway: extensionHandlers.MCPGateway(cfg.MCPECSFederationID)},
			phoenixmcp.FederationTarget{ID: cfg.MCPKafkaFederationID, Gateway: extensionHandlers.MCPGateway(cfg.MCPKafkaFederationID)},
		)
		ticketStore := repo.NewExtensionLaunchStore(db)
		ticketsEnabled, err := extensionHandlers.ConfigureTicketLaunches(cfg.ExtensionsJSON, cfg.PublicURL, cfg.ExtensionLaunchSecretDir, ticketStore, trustedProxyCIDRs)
		if err != nil {
			return err
		}
		if ticketsEnabled {
			go func() {
				ticker := time.NewTicker(15 * time.Second)
				defer ticker.Stop()
				for {
					select {
					case <-ctx.Done():
						return
					case <-ticker.C:
						if err := ticketStore.PruneExpired(ctx); err != nil && ctx.Err() == nil {
							log.Warn("could not expire extension launch tickets", "error", err)
						}
					}
				}
			}()
		}
	}
	var mcpOAuth *services.MCPOAuthAccess
	var mcpOAuthRoutes *httppkg.MCPOAuthRoutes
	if cfg.MCPOAuthEnabled {
		mcpOAuth, mcpOAuthRoutes, err = newMCPOAuthRuntime(cfg, db, accessSvc, trustedProxyCIDRs)
		if err != nil {
			return err
		}
		// Cleanup belongs to the OAuth runtime and never runs without it.
		go mcpOAuthCleanupLoop(ctx, repo.NewMCPOAuthStore(db), mcpOAuthCleanupInterval, log)
	}
	heartbeatHandlers.SetOverall(regionalSvc)
	regionalHandlers := handlers.NewMonitorRegionalHandlers(regionalSvc, cfg.ProbesEnabled)
	if cfg.ProbesEnabled {
		regionalHandlers.SetBrowserPublisher(browserPublisher)
	}
	assignmentSvc := services.NewProbeAssignmentService(repos.probeAssignWriter, repos.probeAssignments, repos.probeRegistry, repos.monitor, checkeradapter.CapabilityInspector{}, fleetGate)
	assignmentSvc.SetAggregatePagingEnabled(cfg.ProbesAggregatePagingEnabled)
	regionalHandlers.SetAssignments(assignmentSvc)
	var adminSvc *services.ProbeAdminService
	if cfg.ProbesEnabled {
		// Durable administrative operations wrap the same connector/rotation/
		// reset services the local operator flow composes. They are constructed
		// here so the API surface can serve them without running the connector
		// loop (an API replica does not become a worker by serving admin routes).
		policy, err := probe.LoadEndpointPolicy(cfg.ProbeEndpointPolicyFile)
		if err != nil {
			return err
		}
		adminOwner, err := uuid.NewRandom()
		if err != nil {
			return fmt.Errorf("probe admin owner unavailable")
		}
		connections := repo.NewProbeConnectorStore(db)
		adminConnector, err := services.NewProbeConnectorService(connections, connections, connections, credentialProtector,
			services.NewProbeConfigService(repos.probeConfig, probe.ConfigInspector{}, protector),
			probe.NewHubTransport(policy), installationHubID, adminOwner.String(),
			func(failures int, healthy time.Duration) time.Duration {
				return probe.ReconnectDelay(failures, healthy, rand.Float64())
			})
		if err != nil {
			return err
		}
		rotations, err := services.NewProbeCredentialRotationService(
			repo.NewProbeCommandStore(db, commandProtector, probe.AcknowledgementCodec{}, credentialProtector, probe.CredentialCommandCodec{}, probe.CertificateCommandCodec{}),
			connections, commandProtector, credentialProtector, probe.CredentialCommandCodec{})
		if err != nil {
			return err
		}
		adminSvc = services.NewProbeAdminService(repo.NewProbeOperationStore(db), repos.probeRegistry, repos.probeInstallation,
			connections, adminConnector, rotations, repo.NewProbeStreamResetStore(db, protector, credentialProtector, probe.StreamResetCodec{}))
		adminSvc.SetLifecycle(repo.NewProbeLifecycleStore(db))
		ackStore := repo.NewProbeCommandStore(db, commandProtector, probe.AcknowledgementCodec{}, credentialProtector, probe.CredentialCommandCodec{}, probe.CertificateCommandCodec{})
		ackCommands, err := services.NewProbeCommandService(ackStore, connections, commandProtector, probe.AcknowledgementCodec{}, probe.CredentialCommandCodec{}, probe.CertificateCommandCodec{})
		if err != nil {
			return err
		}
		ackCommands.SetBrowserEvents(bus, repos.probeIncident)
		probeAlerts := services.NewProbeAlertService(accessSvc, repos.probeIncident, repos.probeRegistry, repos.probeInstallation, ackCommands, ackStore)
		probeAlerts.SetIncidentLog(repo.NewRegionalCommitStore(db))
		regionalHandlers.SetAlerts(probeAlerts)
	}
	preflightOperations, err := newProbePreflightOperations(ctx, cfg, db)
	if err != nil {
		return err
	}
	if preflightOperations != nil {
		// Registered after db.Close: LIFO shutdown joins all discovery work
		// and its bounded final writes before the database is closed.
		defer func() { _ = preflightOperations.Close(context.Background()) }()
	}
	installOperations, err := newProbeInstallOperations(ctx, cfg, db, adminSvc)
	if err != nil {
		return err
	}
	if installOperations != nil {
		// LIFO shutdown joins every install run and its bounded final
		// journal writes before the database is closed.
		defer func() { _ = installOperations.Close(context.Background()) }()
	}
	investigation := services.NewInvestigationService(healthSvc, heartbeatSvc, repos.alert, maintenanceSvc)
	investigation.SetStats(monitorStatsSvc)
	var summaries ports.MonitorSummaryReader
	switch cfg.DBEngine {
	case "mariadb":
		summaries = mariadbrepo.NewMonitorRepo(db)
	default:
		summaries = sqliterepo.NewMonitorRepo(db)
	}
	healthSummary := services.NewHealthSummaryService(accessSvc, summaries)
	latestHeartbeats, ok := repos.heartbeat.(ports.HeartbeatBatchReader)
	if !ok {
		return fmt.Errorf("heartbeat repository does not support batched latest reads")
	}
	metricsExporter.SetMonitorReader(services.NewMonitorMetricsService(summaries, latestHeartbeats, repo.NewCertificateDaysStore(db)))
	var regions *services.MonitorRegionsService
	if cfg.ProbesEnabled {
		regions = services.NewMonitorRegionsService(healthSvc, cfg.JWTSecret)
	}
	// MCP write access (L01). The store and the enrolled-key check are always
	// wired so an enrolled key never sees the older direct admin tools; the
	// flag only decides whether keys can propose and owners can enroll.
	automationStore := repo.NewAutomationStore(db)
	var approver ports.WebAuthnApprover
	if waErr == nil && webAuthnProvider != nil {
		approver = webAuthnProvider
	}
	automationProposals := services.NewAutomationProposals(repos.user, automationStore, automationStore, repos.monitorGroup, accessSvc, nil).
		WithConfigValidator(checkeradapter.ValidateConfig)
	automationApproval := services.NewAutomationApproval(repos.user, repos.webAuthnCred, approver, automationStore, automationStore, services.SystemClock()).
		WithApplier(automationStore, bus, accessSvc).WithConfigValidator(checkeradapter.ValidateConfig)
	automationHandlers := handlers.NewAutomationHandlers(cfg.MCPAutomationEnabled,
		services.NewAutomationEnrollments(repos.user, repos.webAuthnCred, approver, automationStore, automationStore, repos.monitorGroup, accessSvc, nil),
		services.NewAutomationReviews(automationStore, automationApproval))
	if cfg.MCPAutomationEnabled {
		log.Info("MCP automation enabled: enrolled keys can prepare plans for passkey approval")
	}
	// Always sweep: plans and challenges made while the flag was on still
	// expire and are pruned after it is switched off.
	go automationSweepLoop(ctx, automationStore, log)
	httpOpts := httppkg.RouterOptions{
		Automation:     automationHandlers,
		AutomationREST: handlers.NewAutomationRESTHandlers(cfg.MCPAutomationEnabled, automationProposals),
		Investigation:  investigation,
		HealthSummary:  healthSummary,
		Regions:        regions,
		MCP: phoenixmcp.NewHandler(&phoenixmcp.Reads{
			Regions:       regions,
			Investigation: investigation, HealthSummary: healthSummary, Access: accessSvc, Monitors: monitorSvc,
			Heartbeats: heartbeatSvc, Stats: monitorStatsSvc, Regional: regionalSvc, Alerts: alertSvc,
			Federation: federation,
			Automation: automationProposals, AutomationEnabled: cfg.MCPAutomationEnabled,
			CatalogReads: phoenixmcp.CatalogReads{
				Auth: authSvc, Incidents: statusPageSvc, Maintenance: maintenanceSvc, Extensions: extensionHandlers,
			},
		}),
		MCPOAuth:            mcpOAuth,
		MCPOAuthRoutes:      mcpOAuthRoutes,
		RegionalMonitors:    regionalHandlers,
		ProbeFleet:          handlers.NewProbeFleetHandlers(fleetSvc, cfg.ProbesEnabled),
		ProbeAdmin:          handlers.NewProbeAdminHandlers(adminSvc, fleetSvc, cfg.ProbesEnabled),
		ProbeWatchdog:       handlers.NewProbeWatchdogHandlers(repo.NewProbeWatchdogSettingsStore(db), cfg.ProbesEnabled),
		ProbeAlertChannels:  handlers.NewProbeAlertChannelHandlers(repo.NewProbeAlertChannelStore(db), cfg.ProbesEnabled),
		ProbePreflights:     handlers.NewProbePreflightHandlers(preflightOperations, cfg.ProbeSSHPreflightEnabled && cfg.Mode != "worker"),
		ProbeInstalls:       handlers.NewProbeInstallHandlers(installOperations.service(), cfg.ProbeSSHInstallEnabled && cfg.Mode != "worker"),
		ProbeActivations:    handlers.NewProbeActivationHandlers(installOperations.activationService(), cfg.ProbeSSHInstallEnabled && cfg.Mode != "worker"),
		ProbeUpgrades:       handlers.NewProbeUpgradeHandlers(installOperations.upgradeService()),
		ProbeFileChecks:     handlers.NewProbeFileCheckHandlers(installOperations.inspectionService()),
		ProbeCleanups:       handlers.NewProbeCleanupHandlers(installOperations.cleanupService(), cfg.ProbeSSHInstallEnabled && cfg.Mode != "worker"),
		ProbeHostBootstraps: handlers.NewProbeHostBootstrapHandlers(installOperations.bootstrapService(), cfg.ProbeSSHInstallEnabled && cfg.Mode != "worker"),
		ProbeSetup:          handlers.NewProbeSetupHandlers(installOperations.setupProfile()),
		Production:          cfg.Production,
		TrustedProxyCIDRs:   trustedProxyCIDRs,
		RateLimit: middleware.RateLimitConfig{
			RequestsPerSecond: cfg.RateLimitRPS,
			Burst:             cfg.RateLimitBurst,
			RedisURL:          cfg.RedisURL,
		},
		CORS: corsConfigFromEnv(cfg),
	}

	e := httppkg.NewRouter(
		healthHandlers,
		authHandlers,
		monitorHandlers,
		monitorGroupHandlers,
		notificationHandlers,
		notificationTemplateHandlers,
		statusPageHandlers,
		feedHandlers,
		wsHandlers,
		tagHandlers,
		maintenanceHandlers,
		apiKeyHandlers,
		proxyHandlers,
		userHandlers,
		heartbeatHandlers,
		conditionHandlers,
		statsHandlers,
		pushHandler,
		badgeHandlers,
		backupHandlers,
		configHandlers,
		alertHandlers,
		escalationHandlers,
		insightsHandlers,
		extensionHandlers,
		authSvc,
		accessSvc,
		repos.apiKey,
		metricsExporter,
		phxassets.WebAssets,
		httpOpts,
		statusPageSvc,
		cfg.PublicURL,
	)

	if protector != nil {
		e.Use(middleware.ConfigRefreshAfterMutation(bus))
	}

	if isAPI {
		go func() {
			addr := net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port))
			log.Info("http server listening", "addr", addr, "mode", cfg.Mode)
			if err := e.Start(addr); err != nil && !errors.Is(err, http.ErrServerClosed) {
				log.Error("server start failed", "error", err)
				os.Exit(1)
			}
		}()
	} else {
		log.Info("http server disabled (worker mode)")
	}

	sigCtx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	<-sigCtx.Done()
	log.Info("shutdown signal received")
	cancelRuntime()
	if historyDone != nil {
		<-historyDone
	}
	if connectorDone != nil {
		<-connectorDone
	}

	if schedCancel != nil {
		schedCancel()
	}
	stopCtx, stopCancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer stopCancel()
	if schedDone != nil {
		// Results that are being recorded are still stored, and a sharded worker releases its
		// monitors. Both need the database.
		select {
		case <-schedDone:
		case <-stopCtx.Done():
			log.Warn("scheduler did not stop in time")
		}
	}
	if escalationsDone != nil {
		// Steps that are being sent still store their outcome or are given back.
		select {
		case <-escalationsDone:
		case <-stopCtx.Done():
			log.Warn("escalation runner did not stop in time")
		}
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if isAPI {
		if err := e.Shutdown(shutdownCtx); err != nil {
			log.Error("server shutdown error", "error", err)
		}
	}

	// Mail to subscribers goes on after the request that caused it.
	mailCtx, cancelMail := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelMail()
	if err := subscriptionSvc.Close(mailCtx); err != nil {
		log.Warn("status page mail did not finish in time", "error", err)
	}

	bus.Close()
	_ = db.Close()

	log.Info("phoenix stopped gracefully")
	return nil
}

func corsConfigFromEnv(cfg Config) middleware.CORSConfig {
	if cfg.CORSAllowOrigins == "" {
		return defaultCORSForMode(cfg)
	}
	parts := strings.Split(cfg.CORSAllowOrigins, ",")
	origins := make([]string, 0, len(parts))
	for _, p := range parts {
		if s := strings.TrimSpace(p); s != "" {
			origins = append(origins, s)
		}
	}
	if len(origins) == 0 {
		return defaultCORSForMode(cfg)
	}
	c := middleware.DefaultCORSConfig()
	c.AllowOrigins = origins
	return c
}

// defaultCORSForMode picks the unconfigured-CORS default: the permissive
// wildcard in dev, deny-by-default in production. A production deployment
// must opt in to cross-origin access via CORS_ALLOW_ORIGINS — it never
// inherits the dev `*`.
func defaultCORSForMode(cfg Config) middleware.CORSConfig {
	if cfg.Production {
		return middleware.SecureCORSConfig()
	}
	return middleware.DefaultCORSConfig()
}

// splitAndTrim splits a comma-separated env value into non-empty, trimmed
// items. Used for WebAuthn RP origins and WebSocket origin patterns.
func splitAndTrim(csv string) []string {
	parts := strings.Split(csv, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if s := strings.TrimSpace(p); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func openDB(cfg Config, log *logger.SlogLogger) (*bun.DB, error) {
	switch cfg.DBEngine {
	case "mariadb":
		retry := mariadbrepo.DefaultConnectRetry(time.Duration(cfg.DBConnectTimeoutSeconds) * time.Second)
		retry.OnRetry = func(attempt int, wait time.Duration, err error) {
			log.Warn("mariadb not reachable yet; retrying", "attempt", attempt, "retry_in", wait.String(), "error", err)
		}
		db, err := mariadbrepo.NewDBWithRetry(context.Background(), cfg.DBDSN, mariadbrepo.PoolSettings{
			MaxOpenConns:    cfg.DBMaxOpenConns,
			MaxIdleConns:    cfg.DBMaxIdleConns,
			ConnMaxIdleTime: time.Duration(cfg.DBConnMaxIdleSeconds) * time.Second,
			ConnMaxLifetime: time.Duration(cfg.DBConnMaxLifetimeSeconds) * time.Second,
		}, retry)
		if err != nil {
			log.Error("failed to connect to mariadb", "error", err)
			return nil, err
		}
		return db, nil
	case "sqlite":
		db, err := sqliterepo.NewDB(cfg.DBDSN)
		if err != nil {
			log.Error("failed to connect to sqlite", "error", err)
			return nil, err
		}
		return db, nil
	default:
		log.Error("unknown db engine", "engine", cfg.DBEngine)
		return nil, fmt.Errorf("unknown db engine: %s", cfg.DBEngine)
	}
}

type repoBundle struct {
	user                   ports.UserRepository
	apiKey                 ports.APIKeyRepository
	monitor                ports.MonitorRepository
	monitorGroup           ports.MonitorGroupRepository
	heartbeat              ports.HeartbeatRepository
	monitorCondition       ports.MonitorConditionRepository
	tlsInfo                ports.TLSInfoRepository
	notification           ports.NotificationRepository
	notificationTemplate   ports.NotificationTemplateRepository
	monitorNotif           ports.MonitorNotificationRepository
	groupNotif             ports.GroupNotificationRepository
	statusPage             ports.StatusPageRepository
	incident               ports.IncidentRepository
	incidentUpdate         ports.IncidentUpdateRepository
	cname                  ports.StatusPageCNAMERepository
	spMonitor              ports.StatusPageMonitorRepository
	spSubscriber           ports.StatusPageSubscriberRepository
	tag                    ports.TagRepository
	maintenance            ports.MaintenanceRepository
	proxy                  ports.ProxyRepository
	monitorTag             ports.MonitorTagRepository
	maintMonitor           ports.MaintenanceWindowMonitorRepository
	webAuthnCred           ports.WebAuthnCredentialRepository
	factorTickets          ports.FactorManagementTicketRepository
	userPerm               ports.UserPermissionRepository
	oidcIdentity           ports.OIDCIdentityRepository
	configKey              ports.ConfigKeyRepository
	alert                  ports.AlertRepository
	notificationThrottle   ports.NotificationThrottleRepository
	escalationPolicy       ports.EscalationPolicyRepository
	escalationAssign       ports.EscalationAssignmentRepository
	alertEscalation        ports.AlertEscalationRepository
	probeRegistry          ports.ProbeRegistryRepository
	probeDiagnostics       ports.ProbeDiagnosticsRepository
	probeAssignments       ports.MonitorProbeAssignmentRepository
	probeAssignWriter      ports.ProbeAssignmentWriter
	regionalCommit         ports.RegionalCommitRepository
	localHeartbeat         ports.LocalHeartbeatRecorder
	projections            ports.MonitorHealthProjectionRepository
	probeInstallation      ports.ProbeInstallationRepository
	probeActivation        ports.ProbeConfigActivationRepository
	deliveryOutbox         ports.LocalDeliveryQueue
	probeIncident          ports.ProbeIncidentRepository
	probeConfig            ports.ProbeConfigRepository
	localProbeConfigSource ports.LocalProbeConfigSourceRepository
	hubWorkerReadiness     ports.HubWorkerReadiness
}

// fleetLeaseLookback bounds how old a monitor lease may be and still count as
// live for the T34 remote-activation gate. It must cover the fleet's shard lease
// TTL, otherwise a running worker that has not attested assignment ownership
// would age out of the roster and the gate would pass on false evidence. The
// floor keeps a misconfigured sub-minute TTL from blinding it.
func fleetLeaseLookback(cfg Config) time.Duration {
	lookback := time.Duration(cfg.ShardLeaseTTL) * time.Second
	if lookback < time.Minute {
		lookback = time.Minute
	}
	return lookback
}

func wireRepositories(engine string, db *bun.DB) repoBundle {
	var b repoBundle
	b.notificationThrottle = repo.NewNotificationThrottleStore(db)
	b.factorTickets = repo.NewFactorManagementTicketStore(db)
	b.probeRegistry = repo.NewProbeRegistryStore(db)
	b.probeDiagnostics = repo.NewProbeDiagnosticsStore(db)
	b.hubWorkerReadiness = repo.NewHubWorkerReadinessStore(db)
	switch engine {
	case "mariadb":
		r := mariadbrepo.NewRepository(db)
		b.user = r.UserRepo
		b.apiKey = r.APIKeyRepo
		b.monitor = r.MonitorRepo
		b.monitorGroup = r.MonitorGroupRepo
		b.heartbeat = r.HeartbeatRepo
		b.monitorCondition = r.MonitorConditionRepo
		b.tlsInfo = r.TLSInfoRepo
		b.notification = r.NotificationRepo
		b.notificationTemplate = r.NotificationTemplateRepo
		b.monitorNotif = r.MonitorNotificationRepo
		b.groupNotif = r.GroupNotificationRepo
		b.statusPage = r.StatusPageRepo
		b.incident = r.IncidentRepo
		b.incidentUpdate = r.IncidentUpdateRepo
		b.cname = r.StatusPageCnameRepo
		b.spMonitor = r.StatusPageMonitorRepo
		b.spSubscriber = r.StatusPageSubscriberRepo
		b.tag = r.TagRepo
		b.maintenance = r.MaintenanceRepo
		b.proxy = r.ProxyRepo
		b.monitorTag = r.MonitorTagRepo
		b.maintMonitor = r.MaintenanceWindowMonitorRepo
		b.webAuthnCred = r.WebAuthnCredentialRepo
		b.userPerm = r.UserPermissionRepo
		b.oidcIdentity = r.OIDCIdentityRepo
		b.configKey = r.ConfigKeyRepo
		b.alert = r.AlertRepo
		b.escalationPolicy = r.EscalationPolicyRepo
		b.escalationAssign = r.EscalationAssignmentRepo
		b.alertEscalation = r.AlertEscalationRepo
		encoder := probe.LocalConfigEncoder{}
		assignments := mariadbrepo.NewProbeAssignmentRepo(db)
		b.probeAssignments = assignments
		b.probeAssignWriter = assignments
		b.probeInstallation = mariadbrepo.NewProbeInstallationRepo(db)
		b.probeActivation = mariadbrepo.NewProbeActivationRepo(db, encoder)
		b.probeConfig = mariadbrepo.NewProbeConfigRepo(db)
		b.localProbeConfigSource = repo.NewLocalProbeConfigSourceStore(db)
		commits := mariadbrepo.NewRegionalCommitRepo(db)
		b.regionalCommit = commits
		b.localHeartbeat = commits
		b.projections = commits
		b.deliveryOutbox = commits
		b.probeIncident = commits
	case "sqlite":
		r := sqliterepo.NewRepository(db)
		b.user = r.UserRepo
		b.apiKey = r.APIKeyRepo
		b.monitor = r.MonitorRepo
		b.monitorGroup = r.MonitorGroupRepo
		b.heartbeat = r.HeartbeatRepo
		b.monitorCondition = r.MonitorConditionRepo
		b.tlsInfo = r.TLSInfoRepo
		b.notification = r.NotificationRepo
		b.notificationTemplate = r.NotificationTemplateRepo
		b.monitorNotif = r.MonitorNotificationRepo
		b.groupNotif = r.GroupNotificationRepo
		b.statusPage = r.StatusPageRepo
		b.incident = r.IncidentRepo
		b.incidentUpdate = r.IncidentUpdateRepo
		b.cname = r.StatusPageCnameRepo
		b.spMonitor = r.StatusPageMonitorRepo
		b.spSubscriber = r.StatusPageSubscriberRepo
		b.tag = r.TagRepo
		b.maintenance = r.MaintenanceRepo
		b.proxy = r.ProxyRepo
		b.monitorTag = r.MonitorTagRepo
		b.maintMonitor = r.MaintenanceWindowMonitorRepo
		b.webAuthnCred = r.WebAuthnCredentialRepo
		b.userPerm = r.UserPermissionRepo
		b.oidcIdentity = r.OIDCIdentityRepo
		b.configKey = r.ConfigKeyRepo
		b.alert = r.AlertRepo
		b.escalationPolicy = r.EscalationPolicyRepo
		b.escalationAssign = r.EscalationAssignmentRepo
		b.alertEscalation = r.AlertEscalationRepo
		encoder := probe.LocalConfigEncoder{}
		assignments := sqliterepo.NewProbeAssignmentRepo(db)
		b.probeAssignments = assignments
		b.probeAssignWriter = assignments
		b.probeInstallation = sqliterepo.NewProbeInstallationRepo(db)
		b.probeActivation = sqliterepo.NewProbeActivationRepo(db, encoder)
		b.probeConfig = sqliterepo.NewProbeConfigRepo(db)
		b.localProbeConfigSource = repo.NewLocalProbeConfigSourceStore(db)
		commits := sqliterepo.NewRegionalCommitRepo(db)
		b.regionalCommit = commits
		b.localHeartbeat = commits
		b.projections = commits
		b.deliveryOutbox = commits
		b.probeIncident = commits
	}
	return b
}

// buildOIDCOption constructs the AuthService OIDC option when OIDC_ISSUER is set.
// Returns (nil, nil) when OIDC is not configured.
func buildOIDCOption(cfg Config, repos repoBundle, log *logger.SlogLogger) (services.AuthServiceOption, error) {
	issuer := strings.TrimSpace(cfg.OIDCIssuer)
	if issuer == "" {
		return nil, nil
	}
	redirectURL := strings.TrimSpace(cfg.OIDCRedirectURL)
	if redirectURL == "" && strings.TrimSpace(cfg.PublicURL) != "" {
		redirectURL = strings.TrimRight(strings.TrimSpace(cfg.PublicURL), "/") + "/api/auth/oidc/callback"
	}
	if cfg.OIDCClientID == "" || cfg.OIDCClientSecret == "" || redirectURL == "" {
		return nil, fmt.Errorf("OIDC_ISSUER is set but OIDC_CLIENT_ID, OIDC_CLIENT_SECRET, and OIDC_REDIRECT_URL (or PUBLIC_URL) are required")
	}
	grantMap, err := services.ParseOIDCGrantMap(cfg.OIDCGrantMap)
	if err != nil {
		return nil, fmt.Errorf("OIDC_GRANT_MAP: %w", err)
	}
	scopes := services.SplitCSV(cfg.OIDCScopes)
	provider, err := auth.NewOIDCProvider(context.Background(), auth.OIDCConfig{
		Issuer:       issuer,
		ClientID:     cfg.OIDCClientID,
		ClientSecret: cfg.OIDCClientSecret,
		RedirectURL:  redirectURL,
		Scopes:       scopes,
		GroupsClaim:  cfg.OIDCGroupsClaim,
	})
	if err != nil {
		return nil, err
	}
	policy := services.OIDCPolicy{
		JITEnabled:                      cfg.OIDCJITEnabled,
		LinkByEmail:                     cfg.OIDCLinkByEmail,
		AllowedGroups:                   services.SplitCSV(cfg.OIDCAllowedGroups),
		AdminGroups:                     services.SplitCSV(cfg.OIDCAdminGroups),
		CapNotificationsGroups:          services.SplitCSV(cfg.OIDCCapNotificationsGroups),
		CapMaintenanceGroups:            services.SplitCSV(cfg.OIDCCapMaintenanceGroups),
		CapCreateMonitorsGroups:         services.SplitCSV(cfg.OIDCCapCreateMonitorsGroups),
		CapCreateTopLevelMonitorsGroups: services.SplitCSV(cfg.OIDCCapCreateTopLevelMonitorsGroups),
		CapCreateGroupsGroups:           services.SplitCSV(cfg.OIDCCapCreateGroupsGroups),
		CapEditGroupMetadataGroups:      services.SplitCSV(cfg.OIDCCapEditGroupMetadataGroups),
		CapViewExtensionsGroups:         services.SplitCSV(cfg.OIDCCapViewExtensionsGroups),
		CapViewAllMonitorsGroups:        services.SplitCSV(cfg.OIDCCapViewAllMonitorsGroups),
		GrantMap:                        grantMap,
		StateSecret:                     cfg.JWTSecret,
		FrontendRedirect:                strings.TrimRight(strings.TrimSpace(cfg.PublicURL), "/"),
	}
	log.Info("oidc sso enabled", "issuer", issuer, "redirect_url", redirectURL, "jit", cfg.OIDCJITEnabled)
	return services.WithOIDC(provider, repos.oidcIdentity, repos.userPerm, policy), nil
}

func wireEventBus(cfg Config, log *logger.SlogLogger) ports.EventBus {
	if cfg.RedisURL == "" {
		return eventbus.NewMemoryBus()
	}

	// REDIS_URL is chosen once at process start. A first-ping miss used to
	// fall back to MemoryBus permanently, which in split mode looks healthy
	// while API WebSockets never see worker events. Retry so in-release
	// Valkey (or a slow external Redis) can finish coming up.
	const attempts = 15
	log.Info("initializing redis eventbus (multi-pod mode)")
	var last error
	for i := 1; i <= attempts; i++ {
		rbus, err := eventbus.NewRedisBus(context.Background(), cfg.RedisURL, log)
		if err == nil {
			return rbus
		}
		last = err
		if i < attempts {
			log.Warn("redis eventbus not ready, retrying", "attempt", i, "error", err)
			time.Sleep(2 * time.Second)
		}
	}
	log.Error("redis eventbus failed, falling back to memory", "error", last)
	return eventbus.NewMemoryBus()
}

func bootstrapUser(ctx context.Context, authSvc *services.AuthService, userRepo ports.UserRepository, username, password string) error {
	count, err := userRepo.Count(ctx)
	if err != nil {
		return fmt.Errorf("checking user count: %w", err)
	}
	if count > 0 {
		slog.Info("users already exist, skipping bootstrap", "count", count)
		return nil
	}

	slog.Info("bootstrapping initial user", "username", username)
	if _, err := authSvc.Register(ctx, username, password); err != nil {
		// Multiple API replicas can observe an empty user table before either
		// commits the first registration. The unique username constraint elects
		// one winner; the losing replica should continue booting once it sees that
		// winner rather than treating the expected race as a fatal startup error.
		if errors.Is(err, services.ErrUserExists) || errors.Is(err, services.ErrRegistrationClosed) {
			slog.Info("bootstrap user was created by another instance", "username", username)
			return nil
		}
		return fmt.Errorf("creating bootstrap user: %w", err)
	}
	slog.Info("bootstrap user created successfully", "username", username)
	return nil
}

// heartbeatRetentionLoop periodically deletes heartbeats older than retentionDays.
// The cutoff is always computed in UTC (rule 6). Runs once shortly after start,
// then daily. Blocks until ctx is canceled.
func heartbeatRetentionLoop(ctx context.Context, hbSvc *services.HeartbeatService, retentionDays int, log *logger.SlogLogger) {
	log.Info("heartbeat retention loop starting", "retention_days", retentionDays)
	defer log.Info("heartbeat retention loop stopped")

	runOnce := func() {
		// Always UTC — a local-zoned cutoff would delete up to ~7h of "future"
		// (relative to UTC wall-clock rows) on a UTC+7 host.
		cutoff := time.Now().UTC().AddDate(0, 0, -retentionDays)
		retCtx, cancel := context.WithTimeout(ctx, 10*time.Minute)
		defer cancel()
		if err := hbSvc.DeleteOlderThan(retCtx, cutoff); err != nil {
			log.Error("heartbeat retention failed", "cutoff", cutoff.Format(time.RFC3339), "error", err)
			return
		}
		log.Info("heartbeat retention completed", "cutoff", cutoff.Format(time.RFC3339))
	}

	// Initial pass after a short delay so startup isn't blocked by a large delete.
	select {
	case <-ctx.Done():
		return
	case <-time.After(30 * time.Second):
		runOnce()
	}

	ticker := time.NewTicker(24 * time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			runOnce()
		}
	}
}

// escalationPollInterval clamps ESCALATION_POLL_SECONDS into a sane range. A
// zero or negative value would spin the runner; anything past a minute would
// make a "wait 1 minute" rung arrive arbitrarily late.
func escalationPollInterval(cfg Config) time.Duration {
	secs := cfg.EscalationPollSeconds
	if secs < 1 {
		secs = 1
	}
	if secs > 60 {
		secs = 60
	}
	return time.Duration(secs) * time.Second
}

// escalationRunnerLoop advances firing alerts through their escalation ladders
// (F2.3). Blocks until ctx is canceled.
//
// It runs in the WORKER, alongside the scheduler, for the same reason the
// notification dispatcher does: escalation must fire once per step, not once
// per pod. Correctness does not depend on that placement, though — every step
// is claimed with a database compare-and-set lease, so running this loop in
// several workers at once is safe by construction rather than by deployment
// convention.
func escalationRunnerLoop(ctx context.Context, svc *services.EscalationService, interval time.Duration, log *logger.SlogLogger) {
	log.Info("escalation runner loop starting", "interval", interval.String())
	defer log.Info("escalation runner loop stopped")

	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			sent, err := svc.RunDueUntilIdle(ctx, ticker.C) // Every step has its own limit.
			if err != nil {
				log.Error("escalation runner failed", "error", err)
				continue
			}
			if sent > 0 {
				log.Info("escalation steps dispatched", "count", sent)
			}
		}
	}
}

// aggregateRollupLoop runs aggregate rollup jobs on a schedule.
// It runs 1m rollups every minute, 1h rollups every 10 minutes,
// and 1d rollups every hour. Blocks until ctx is canceled.
func aggregateRollupLoop(ctx context.Context, aggSvc *services.AggregateService, log *logger.SlogLogger) {
	log.Info("aggregate rollup loop starting")
	defer log.Info("aggregate rollup loop stopped")

	// Stagger the tickers so they don't all fire at once.
	ticker1m := time.NewTicker(1 * time.Minute)
	ticker1h := time.NewTicker(10 * time.Minute)
	ticker1d := time.NewTicker(1 * time.Hour)
	defer ticker1m.Stop()
	defer ticker1h.Stop()
	defer ticker1d.Stop()

	// Catch up on startup. Periodic ticks only look back 2m / 2h / 2d, so a
	// restart would otherwise leave heartbeat_1h/1d empty for the 24h Insights
	// window.
	now := time.Now().UTC()
	rollupCtx, rollupCancel := context.WithTimeout(ctx, 5*time.Minute)
	if err := aggSvc.Rollup1m(rollupCtx, now.Add(-26*time.Hour), now); err != nil {
		log.Error("initial 1m rollup failed", "error", err)
	}
	rollupCancel()

	rollupCtx, rollupCancel = context.WithTimeout(ctx, 2*time.Minute)
	if err := aggSvc.Rollup1h(rollupCtx, now.Add(-26*time.Hour), now); err != nil {
		log.Error("initial 1h rollup failed", "error", err)
	}
	rollupCancel()

	rollupCtx, rollupCancel = context.WithTimeout(ctx, 5*time.Minute)
	if err := aggSvc.Rollup1d(rollupCtx, now.Add(-90*24*time.Hour), now); err != nil {
		log.Error("initial 1d rollup failed", "error", err)
	}
	rollupCancel()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker1m.C:
			now := time.Now().UTC()
			from := now.Add(-2 * time.Minute)
			rollupCtx, rollupCancel = context.WithTimeout(ctx, 30*time.Second)
			if err := aggSvc.Rollup1m(rollupCtx, from, now); err != nil {
				log.Error("1m rollup failed", "error", err)
			}
			rollupCancel()

		case <-ticker1h.C:
			now := time.Now().UTC()
			from := now.Add(-2 * time.Hour)
			rollupCtx, rollupCancel = context.WithTimeout(ctx, 1*time.Minute)
			if err := aggSvc.Rollup1h(rollupCtx, from, now); err != nil {
				log.Error("1h rollup failed", "error", err)
			}
			rollupCancel()

		case <-ticker1d.C:
			now := time.Now().UTC()
			from := now.Add(-2 * 24 * time.Hour)
			rollupCtx, rollupCancel = context.WithTimeout(ctx, 5*time.Minute)
			if err := aggSvc.Rollup1d(rollupCtx, from, now); err != nil {
				log.Error("1d rollup failed", "error", err)
			}
			rollupCancel()
		}
	}
}

// deliveryConsumerLoop processes queued delivery intents on a schedule.
// Blocks until ctx is canceled.
func deliveryConsumerLoop(ctx context.Context, consumer *services.DeliveryOutboxConsumer, interval time.Duration, log *logger.SlogLogger) {
	log.Info("delivery consumer loop starting", "interval", interval.String())
	defer log.Info("delivery consumer loop stopped")

	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			processed, err := consumer.ProcessBatch(ctx, domain.LocalProbeID, ticker.C)
			if err != nil {
				log.Error("delivery consumer batch failed", "error", err)
				continue
			}
			if processed > 0 {
				log.Info("deliveries processed", "count", processed)
			}
		}
	}
}

// finishedDeliveryAge is how long a sent, failed or dropped alert stays in the queue.
const finishedDeliveryAge = 7 * 24 * time.Hour

// unusedProbeConfigAge is how long a replaced probe configuration stays. Checks that
// started with it have finished by then.
const unusedProbeConfigAge = 7 * 24 * time.Hour

// probeCleanupLoop deletes old rows: soon after the start and then every hour. Every
// replica may run it. It blocks until ctx is canceled.
func probeCleanupLoop(ctx context.Context, name string, age time.Duration, deleteOld func(ctx context.Context, before time.Time) (int, error), log *logger.SlogLogger) {
	for wait := time.Minute; ; wait = time.Hour {
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		cleanupCtx, cancel := context.WithTimeout(ctx, 10*time.Minute)
		deleted, err := deleteOld(cleanupCtx, time.Now().UTC().Add(-age))
		cancel()
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			log.Error(name+" failed", "deleted", deleted, "error", err)
		} else if deleted > 0 {
			log.Info(name, "deleted", deleted)
		}
	}
}

// automationSweepLoop records expired plans and removes settled plans and
// spent or expired challenges past their retention. Every replica may run it:
// each statement is idempotent on the database clock.
func automationSweepLoop(ctx context.Context, store *repo.AutomationStore, log *logger.SlogLogger) {
	ticker := time.NewTicker(10 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			sweepCtx, cancel := context.WithTimeout(ctx, time.Minute)
			expired, pruned, err := store.Sweep(sweepCtx)
			cancel()
			if err != nil {
				log.Error("MCP automation sweep failed", "error", err)
				continue
			}
			if expired+pruned > 0 {
				log.Info("MCP automation sweep", "expired", expired, "pruned", pruned)
			}
		}
	}
}
