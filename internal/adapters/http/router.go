// Package http provides the Echo router adapter and HTTP handlers.
package http

import (
	"embed"
	"io/fs"
	"net/http"
	"net/netip"
	"strings"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/http/handlers"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/http/middleware"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

// Per-IP budgets for the public sign-in endpoints (issue #90).
const (
	// SignInAttemptsPerMinute covers login, verify-2fa and passkey finish.
	SignInAttemptsPerMinute = 10
	// AuthBeginAttemptsPerMinute covers passkey begin and first-user register.
	AuthBeginAttemptsPerMinute = 20
)

// RouterOptions configures global HTTP middleware (Phase 3 hardening).
type RouterOptions struct {
	MCP echo.HandlerFunc
	// Automation is the signed-in side of MCP write access (L01): enrolled
	// keys, plan review, cancel and passkey approval. Nil leaves the routes
	// unregistered; the handlers themselves refuse enrolling and approving
	// while MCP_AUTOMATION_ENABLED is off.
	Automation *handlers.AutomationHandlers
	// AutomationREST is the key-facing REST twin of the MCP prepare tool. Nil
	// leaves the routes unregistered; the handlers answer a typed 404 while
	// MCP_AUTOMATION_ENABLED is off.
	AutomationREST *handlers.AutomationRESTHandlers
	// MCPOAuth lets /api/mcp accept OAuth access tokens as a distinct read-only
	// principal. Nil (MCP_OAUTH_ENABLED off) leaves the route on session and
	// API-key authentication only.
	MCPOAuth *services.MCPOAuthAccess
	// MCPOAuthRoutes mounts authorization, consent, token, discovery and
	// Connected Applications. It takes effect only with MCPOAuth; otherwise
	// the protocol paths answer 404 and the SPA hides the OAuth pages.
	MCPOAuthRoutes *MCPOAuthRoutes
	Investigation  *services.InvestigationService
	HealthSummary  *services.HealthSummaryService
	Regions        *services.MonitorRegionsService
	// RegionalMonitors is the M5 read surface. A nil handler keeps the routes
	// registered but unavailable, so staged builds never serve SPA HTML as data.
	RegionalMonitors *handlers.MonitorRegionalHandlers
	// ProbeFleet is the M5 administrative fleet read surface. A nil handler
	// keeps the routes registered but unavailable with the same typed 503.
	ProbeFleet *handlers.ProbeFleetHandlers
	// ProbeAdmin is the registration-write and durable-operation surface
	// (protocol section 7). A nil handler keeps the routes registered but
	// unavailable; operation routes never fake a 202.
	ProbeAdmin *handlers.ProbeAdminHandlers
	// ProbeWatchdog reads and replaces per-probe offline-alert settings, the
	// HTTP twin of `phoenix-probe-admin watchdog`. Nil answers a typed 501.
	ProbeWatchdog *handlers.ProbeWatchdogHandlers
	// ProbeAlertChannels reads and replaces each probe's own alert channel
	// list, the HTTP twin of `phoenix-probe-admin alert-channels`. Nil answers
	// a typed 501.
	ProbeAlertChannels *handlers.ProbeAlertChannelHandlers
	// ProbePreflights is optional asynchronous discovery, never installation.
	// Nil keeps the authenticated routes registered with typed unavailability.
	ProbePreflights *handlers.ProbePreflightHandlers
	// ProbeInstalls is optional asynchronous SSH systemd installation. Nil
	// keeps the authenticated routes registered with typed unavailability.
	ProbeInstalls *handlers.ProbeInstallHandlers
	// ProbeActivations takes a resources_ready install to an enrolled probe.
	// Nil keeps the authenticated routes registered with typed unavailability.
	ProbeActivations *handlers.ProbeActivationHandlers
	ProbeUpgrades    *handlers.ProbeUpgradeHandlers
	ProbeFileChecks  *handlers.ProbeFileCheckHandlers
	// ProbeCleanups removes an install operation's host resources.
	ProbeCleanups *handlers.ProbeCleanupHandlers
	// ProbeHostBootstraps is the one-time SSH-password host preparation for
	// the restricted-key installer. Nil keeps the authenticated route
	// registered with typed unavailability.
	ProbeHostBootstraps *handlers.ProbeHostBootstrapHandlers
	ProbeSetup          *handlers.ProbeSetupHandlers
	// TrustedProxyCIDRs is an explicit allow-list of forwarding proxies.
	// Empty trusts only the socket peer. Invalid or catch-all prefixes fail
	// closed to direct extraction; bootstrap rejects them before startup.
	TrustedProxyCIDRs []netip.Prefix
	Production        bool
	RateLimit         middleware.RateLimitConfig
	CORS              middleware.CORSConfig
}

// NewRouter creates and configures the Echo router with all routes and
// middleware.
//
// The auth service is required so the auth endpoints have something to
// delegate to. Public health endpoints are registered unconditionally;
// CORS is enabled with the dev default; auth routes are split into
// public and protected groups so the same router is usable both with
// and without a session token.
// webAssets provides the embedded frontend static files for SPA serving.
// statusMeta resolves published status pages for server-side OG/unfurl injection
// into the SPA index shell (Sprint C R2.8). publicOrigin is the absolute PUBLIC_URL
// used for og:url when set; empty falls back to the request scheme+host.
func NewRouter(
	healthHandlers *handlers.HealthHandlers,
	authHandlers *handlers.AuthHandlers,
	monitorHandlers *handlers.MonitorHandlers,
	monitorGroupHandlers *handlers.MonitorGroupHandlers,
	notificationHandlers *handlers.NotificationHandlers,
	notificationTemplateHandlers *handlers.NotificationTemplateHandlers,
	statusPageHandlers *handlers.StatusPageHandlers,
	feedHandlers *handlers.FeedHandlers,
	wsHandlers *handlers.WSHandlers,
	tagHandlers *handlers.TagHandlers,
	maintenanceHandlers *handlers.MaintenanceHandlers,
	apiKeyHandlers *handlers.APIKeyHandlers,
	proxyHandlers *handlers.ProxyHandlers,
	userHandlers *handlers.UserHandlers,
	heartbeatHandlers *handlers.HeartbeatHandlers,
	conditionHandlers *handlers.MonitorConditionHandlers,
	statsHandlers *handlers.StatsHandlers,
	pushHandler *handlers.PushHandler,
	badgeHandlers *handlers.BadgeHandlers,
	backupHandlers *handlers.BackupHandlers,
	configHandlers *handlers.ConfigHandlers,
	alertHandlers *handlers.AlertHandlers,
	escalationHandlers *handlers.EscalationHandlers,
	insightsHandlers *handlers.InsightsHandlers,
	extensionHandlers *handlers.ExtensionHandlers,
	authSvc *services.AuthService,
	accessSvc *services.AccessService,
	apiKeyRepo ports.APIKeyRepository,
	metricsExporter ports.MetricsExporter,
	webAssets embed.FS,
	opts RouterOptions,
	statusMeta StatusPageMetaResolver,
	publicOrigin string,
) *echo.Echo {
	e := echo.New()
	e.HideBanner = true
	e.HidePort = true
	// Never inherit Echo v4's insecure legacy IP/header defaults. Forwarded
	// addresses are authoritative only through explicitly allowed proxies.
	e.IPExtractor = clientIPExtractor(opts.TrustedProxyCIDRs)

	corsCfg := opts.CORS
	// A zero-value config falls back to the permissive dev default, but an
	// explicit deny (DisableCrossOrigin) must survive untouched — production
	// bootstrap relies on it when CORS_ALLOW_ORIGINS is unset.
	if len(corsCfg.AllowOrigins) == 0 && !corsCfg.DisableCrossOrigin {
		corsCfg = middleware.DefaultCORSConfig()
	}

	// Global middleware order: CORS → request ID → security headers → rate limit.
	e.Use(middleware.CORS(corsCfg))
	e.Use(middleware.RequestID())
	headersCfg := middleware.SecurityHeadersConfig{Production: opts.Production}
	if distFS, err := fs.Sub(webAssets, "web/dist"); err == nil {
		// The embedded FS is fixed at build time; a read error here would
		// also break SPA serving below, so no hashes is the honest outcome.
		headersCfg.ScriptHashes, _ = middleware.InlineScriptHashes(distFS)
	}
	e.Use(middleware.SecurityHeaders(headersCfg))
	e.Use(middleware.RateLimit(opts.RateLimit))

	// Health check endpoints (no auth).
	e.GET("/api/health/live", healthHandlers.Live)
	e.GET("/api/health/ready", healthHandlers.Ready)
	// Bare /api/health is what operators and external checkers try first;
	// alias it to readiness (GitHub #127).
	e.GET("/api/health", healthHandlers.Ready)

	// Public auth endpoints (no auth required).
	authGroup := e.Group("/api/auth")
	// Credential guessing is throttled per client IP here and per account in
	// AuthService (issue #90). Password, TOTP and passkey verification share
	// one budget, so splitting guesses across endpoints buys nothing.
	signInLimit := middleware.CredentialRateLimit(middleware.CredentialRateLimitConfig{
		MaxAttempts: SignInAttemptsPerMinute,
		Window:      time.Minute,
		RedisURL:    opts.RateLimit.RedisURL,
		Scope:       "auth-signin",
		Message:     "too many sign-in attempts; try again later",
		// Only failed sign-ins spend the budget, so users behind one NAT
		// can still log in often.
		RefundSuccess: true,
	})
	// Starting a ceremony and registering the first user verify nothing, but
	// they cost work (challenge state, bcrypt), so they get a looser budget.
	authBeginLimit := middleware.CredentialRateLimit(middleware.CredentialRateLimitConfig{
		MaxAttempts: AuthBeginAttemptsPerMinute,
		Window:      time.Minute,
		RedisURL:    opts.RateLimit.RedisURL,
		Scope:       "auth-begin",
		Message:     "too many sign-in attempts; try again later",
	})
	authGroup.GET("/has-users", authHandlers.HasUsers)
	authGroup.POST("/register", authHandlers.Register, authBeginLimit)
	authGroup.POST("/login", authHandlers.Login, signInLimit)
	authGroup.POST("/verify-2fa", authHandlers.Verify2FA, signInLimit)
	// Public passkey (WebAuthn) assertion endpoints — used for passwordless login.
	authGroup.POST("/webauthn/login/begin", authHandlers.WebAuthnLoginBegin, authBeginLimit)
	authGroup.POST("/webauthn/login/finish", authHandlers.WebAuthnLoginFinish, signInLimit)
	// OIDC SSO (public). Status always answers; login/callback 404 when disabled.
	authGroup.GET("/oidc/status", authHandlers.OIDCStatus)
	authGroup.GET("/oidc/login", authHandlers.OIDCLogin)
	authGroup.GET("/oidc/callback", authHandlers.OIDCCallback)
	authGroup.GET("/oidc/logout", authHandlers.OIDCLogout)

	// Protected auth endpoints (auth required).
	if authSvc != nil {
		protectedGroup := e.Group("/api/auth", middleware.AuthMiddleware(authSvc))
		protectedGroup.GET("/me", authHandlers.Me)
		protectedGroup.POST("/ws-session", authHandlers.WebSocketSession)
		protectedGroup.POST("/setup-2fa", authHandlers.Setup2FA)
		protectedGroup.POST("/enable-2fa", authHandlers.Enable2FA)
		protectedGroup.POST("/disable-2fa", authHandlers.Disable2FA)
		protectedGroup.POST("/factor-management/authorize", authHandlers.AuthorizeFactorManagementPassword, signInLimit)
		protectedGroup.POST("/factor-management/webauthn/begin", authHandlers.FactorManagementPasskeyBegin, authBeginLimit)
		protectedGroup.POST("/factor-management/webauthn/finish", authHandlers.FactorManagementPasskeyFinish, signInLimit)
		// Passkey (WebAuthn) registration + management (needs a session).
		protectedGroup.POST("/webauthn/register/begin", authHandlers.WebAuthnRegisterBegin)
		protectedGroup.POST("/webauthn/register/finish", authHandlers.WebAuthnRegisterFinish)
		protectedGroup.GET("/webauthn/credentials", authHandlers.WebAuthnListCredentials)
		protectedGroup.DELETE("/webauthn/credentials/:id", authHandlers.WebAuthnDeleteCredential)
	}

	// RBAC gates. requireAdmin guards install-wide resources; the capability gates
	// guard notification/maintenance management, extension visibility and
	// creation. Monitor/group reads are not gated here — a middleware can reject
	// a request but cannot narrow a result set, so read scoping lives in the
	// handlers (which consult the same services.AccessService).
	requireAdmin := middleware.RequireAdmin(authSvc)
	requireNotifications := middleware.RequireCapability(accessSvc, middleware.CapManageNotifications)
	requireMaintenance := middleware.RequireCapability(accessSvc, middleware.CapManageMaintenance)
	readAuth := middleware.SessionOrAPIKey(authSvc, apiKeyRepo, "read")
	if opts.Investigation != nil && authSvc != nil {
		e.GET("/api/automation/v1/monitors/:id/investigation", handlers.InvestigateMonitor(opts.Investigation), readAuth)
		e.GET("/api/automation/v1/monitors/:id/availability", handlers.Availability(opts.Investigation), readAuth)
		e.GET("/api/automation/v1/monitors/:id/related-failures", handlers.RelatedFailures(accessSvc, opts.Investigation), readAuth)
		e.POST("/api/automation/v1/monitors/compare", handlers.CompareMonitors(opts.Investigation), readAuth)
		e.GET("/api/automation/v1/monitors/:id/timeline", handlers.MonitorTimeline(opts.Investigation), readAuth)
	}
	if opts.Investigation != nil && accessSvc != nil && authSvc != nil {
		e.GET("/api/automation/v1/health/changes", handlers.HealthChanges(accessSvc, opts.Investigation), readAuth)
	}
	if opts.Regions != nil && authSvc != nil {
		e.GET("/api/automation/v1/monitors/:id/regions", handlers.MonitorRegions(opts.Regions, middleware.RecheckRegionalKey), readAuth)
	}
	if opts.HealthSummary != nil && authSvc != nil {
		e.GET("/api/automation/v1/health/summary", handlers.HealthSummary(opts.HealthSummary), readAuth)
	}
	if opts.MCP != nil && authSvc != nil {
		e.POST("/api/mcp", opts.MCP, middleware.MCPCredential(authSvc, apiKeyRepo, opts.MCPOAuth))
		// The GET wildcard serves the SPA. Keep unsupported MCP methods on
		// the protocol route with an explicit HTTP response.
		e.GET("/api/mcp", func(c echo.Context) error {
			c.Response().Header().Set("Allow", http.MethodPost)
			return c.NoContent(http.StatusMethodNotAllowed)
		})
	}
	mountMCPOAuth(e, opts.MCPOAuthRoutes, opts.MCPOAuth, authSvc, opts.RateLimit.RedisURL)
	sessionAuth := middleware.AuthMiddleware(authSvc)
	requireCreateMonitors := middleware.RequireCapability(accessSvc, middleware.CapCreateMonitors)
	requireCreateGroups := middleware.RequireCapability(accessSvc, middleware.CapCreateGroups)
	if authSvc != nil {
		regional := opts.RegionalMonitors
		if regional == nil {
			regional = handlers.NewMonitorRegionalHandlers(nil, false)
		}
		e.GET("/api/monitors/:id/probes", regional.Assignments, middleware.AuthMiddleware(authSvc))
		e.GET("/api/monitors/:id/health", regional.Health, middleware.AuthMiddleware(authSvc))
		e.GET("/api/monitors/:id/probe-alerts", regional.ListAlerts, middleware.AuthMiddleware(authSvc))
		e.POST("/api/monitors/:id/probe-alerts/:alert_id/ack", regional.AcknowledgeAlert, middleware.AuthMiddleware(authSvc))
		e.GET("/api/monitors/:id/probe-alerts/:alert_id/ack/:command_id", regional.AlertCommand, middleware.AuthMiddleware(authSvc))
		e.GET("/api/monitors/:id/probe-incidents", regional.ListIncidents, middleware.AuthMiddleware(authSvc))
		e.DELETE("/api/monitors/:id/probe-incidents", regional.DeleteResolvedIncidents, middleware.AuthMiddleware(authSvc), requireAdmin)
		e.DELETE("/api/monitors/:id/probe-incidents/:alert_id", regional.DeleteIncident, middleware.AuthMiddleware(authSvc), requireAdmin)
		// Admin atomic complete assignment/policy replacement (protocol section
		// 7.1). The handler answers 503 when no write service is wired.
		e.PUT("/api/monitors/:id/probes", regional.Replace, middleware.AuthMiddleware(authSvc), requireAdmin)

		// Relationship-checked regional history and chart (protocol section 7).
		// The monitor/probe relationship is validated before any evidence read.
		e.GET("/api/monitors/:id/probes/:probe_id/heartbeats", regional.ListHistory, middleware.AuthMiddleware(authSvc))
		e.GET("/api/monitors/:id/probes/:probe_id/heartbeats/chart", regional.GetHistoryChart, middleware.AuthMiddleware(authSvc))

		// Administrative fleet reads (protocol section 7): authenticated admin
		// via session or write-scope API key. Non-admins are rejected before the
		// handler runs; the routes never widen monitor visibility.
		fleet := opts.ProbeFleet
		if fleet == nil {
			fleet = handlers.NewProbeFleetHandlers(nil, false)
		}
		probeGroup := e.Group("/api/probes",
			middleware.SessionOrAPIKey(authSvc, apiKeyRepo, "write"),
			requireAdmin)
		probeGroup.GET("", fleet.List)
		probeGroup.GET("/:probe_id", fleet.Detail)

		// Registration writes and durable administrative operations (protocol
		// section 7). A receipt is persisted before any 202; a router built
		// without the admin service keeps the routes registered but unavailable.
		admin := opts.ProbeAdmin
		if admin == nil {
			admin = handlers.NewProbeAdminHandlers(nil, nil, false)
		}
		probeGroup.POST("", admin.Create)
		probeGroup.PATCH("/:probe_id", admin.Update)
		probeGroup.POST("/:probe_id/enroll", admin.Enroll)
		probeGroup.POST("/:probe_id/rotate-credential", admin.RotateCredential)
		probeGroup.POST("/:probe_id/reset-stream", admin.ResetStream)
		probeGroup.POST("/:probe_id/revoke", admin.Revoke)
		probeGroup.DELETE("/:probe_id", admin.Delete)
		watchdog := opts.ProbeWatchdog
		if watchdog == nil {
			watchdog = handlers.NewProbeWatchdogHandlers(nil, false)
		}
		probeGroup.GET("/:probe_id/watchdog", watchdog.Get)
		probeGroup.PUT("/:probe_id/watchdog", watchdog.Replace)
		alertChannels := opts.ProbeAlertChannels
		if alertChannels == nil {
			alertChannels = handlers.NewProbeAlertChannelHandlers(nil, false)
		}
		probeGroup.GET("/:probe_id/alert-channels", alertChannels.Get)
		probeGroup.PUT("/:probe_id/alert-channels", alertChannels.Replace)
		e.GET("/api/probe-operations/:operation_id", admin.Operation,
			middleware.SessionOrAPIKey(authSvc, apiKeyRepo, "write"), requireAdmin)

		preflights := opts.ProbePreflights
		if preflights == nil {
			preflights = handlers.NewProbePreflightHandlers(nil, false)
		}
		preflightGroup := e.Group("/api/probe-host-preflights",
			middleware.SessionOrAPIKey(authSvc, apiKeyRepo, "write"), requireAdmin)
		preflightGroup.POST("", preflights.Submit)
		preflightGroup.GET("/:operation_id", preflights.Observe)
		preflightGroup.POST("/:operation_id/cancel", preflights.Cancel)

		setup := opts.ProbeSetup
		if setup == nil {
			setup = handlers.NewProbeSetupHandlers(nil)
		}
		e.GET("/api/probe-setup/profile", setup.Profile,
			middleware.SessionOrAPIKey(authSvc, apiKeyRepo, "write"), requireAdmin)

		installs := opts.ProbeInstalls
		if installs == nil {
			installs = handlers.NewProbeInstallHandlers(nil, false)
		}
		installGroup := e.Group("/api/probe-installs",
			middleware.SessionOrAPIKey(authSvc, apiKeyRepo, "write"), requireAdmin)
		installGroup.POST("", installs.Submit)
		installGroup.GET("/:operation_id", installs.Observe)
		installGroup.POST("/:operation_id/cancel", installs.Cancel)
		activations := opts.ProbeActivations
		if activations == nil {
			activations = handlers.NewProbeActivationHandlers(nil, false)
		}
		installGroup.POST("/:operation_id/activate", activations.Submit)
		installGroup.GET("/:operation_id/activation", activations.Observe)
		installGroup.POST("/:operation_id/activation/cancel", activations.Cancel)
		upgrades := opts.ProbeUpgrades
		if upgrades == nil {
			upgrades = handlers.NewProbeUpgradeHandlers(nil)
		}
		probeGroup.POST("/:probe_id/upgrade", upgrades.Submit)
		probeGroup.GET("/:probe_id/upgrades/:upgrade_id", upgrades.Observe)
		checks := opts.ProbeFileChecks
		installGroup.POST("/:operation_id/check-files", checks.Check)
		probeGroup.POST("/:probe_id/check-files", checks.Check)
		cleanups := opts.ProbeCleanups
		if cleanups == nil {
			cleanups = handlers.NewProbeCleanupHandlers(nil, false)
		}
		installGroup.POST("/:operation_id/cleanup", cleanups.Submit)
		installGroup.GET("/:operation_id/cleanup", cleanups.Latest)

		// One-time password host bootstrap. It carries a remote SSH/sudo
		// password, so on top of admin-only it gets the tight credential
		// budget: the hub must not become a password-guessing proxy.
		bootstraps := opts.ProbeHostBootstraps
		if bootstraps == nil {
			bootstraps = handlers.NewProbeHostBootstrapHandlers(nil, false)
		}
		bootstrapLimit := middleware.DefaultCredentialRateLimitConfig()
		bootstrapLimit.RedisURL = opts.RateLimit.RedisURL
		bootstrapLimit.Scope = "probe-host-bootstrap"
		bootstrapLimit.Message = "too many host bootstrap attempts; try again later"
		e.POST("/api/probe-host-bootstraps", bootstraps.Submit,
			middleware.SessionOrAPIKey(authSvc, apiKeyRepo, "write"), requireAdmin,
			middleware.CredentialRateLimit(bootstrapLimit))
	}

	// Reliability read model. The handler applies monitor visibility before it
	// computes any rows, so this route needs authentication but no install-wide
	// capability gate.
	if insightsHandlers != nil && authSvc != nil {
		e.GET("/api/insights", insightsHandlers.GetInsights, readAuth)
	}

	// Catalog discovery and browser launch use the current per-extension grant.
	// Default registrations redirect to Ingress; ticket-v1 also authorizes a
	// separate server-to-server redemption before the receiver opens a dashboard.
	if extensionHandlers != nil && authSvc != nil {
		e.GET("/api/extensions", extensionHandlers.List, readAuth, middleware.IssueSessionCookieOnBearer)
		e.GET("/api/extensions/:id/frame", extensionHandlers.Frame, middleware.BearerOrSessionCookie(authSvc))
		e.POST(middleware.ExtensionLaunchIssuePath, extensionHandlers.IssueTicket, middleware.AuthMiddleware(authSvc))
		e.POST(middleware.ExtensionLaunchRedeemPath, extensionHandlers.RedeemTicket)
		registerExtensionGateway(e, extensionHandlers, authSvc, apiKeyRepo, opts.RateLimit.RedisURL)
	}

	// Monitor routes (protected with auth middleware). Three different gates,
	// because "may I?" has three different answers here:
	//
	//	read    — no middleware; the handler scopes the result to what the caller
	//	          can see (a middleware cannot narrow a list, only reject it);
	//	create  — the create_monitors capability, a user-level question a
	//	          middleware CAN answer since there is no target resource yet;
	//	mutate  — NO middleware. Deliberate. Update/Delete/Clone name an existing
	//	          monitor, and the answer depends on who owns THAT monitor, which
	//	          the router cannot know. Gating them with requireCreateMonitors
	//	          would let any monitor-creating user edit everyone else's. The
	//	          handlers call requireMonitorEditAccess instead — that is the gate,
	//	          not a second layer behind one.
	if monitorHandlers != nil && authSvc != nil {
		monitorGroup := e.Group("/api/monitors")
		monitorGroup.POST("", monitorHandlers.Create, sessionAuth, requireCreateMonitors)
		monitorGroup.GET("", monitorHandlers.List, readAuth)
		monitorGroup.GET("/:id", monitorHandlers.GetByID, readAuth)
		monitorGroup.PUT("/:id", monitorHandlers.Update, sessionAuth)
		monitorGroup.DELETE("/:id", monitorHandlers.Delete, sessionAuth)
		monitorGroup.POST("/:id/clone", monitorHandlers.Clone, sessionAuth, requireCreateMonitors)

		if statsHandlers != nil {
			monitorGroup.GET("/:id/stats", statsHandlers.GetStats, readAuth)
		}
	}

	// Monitor group (folder) routes. Same three-way split as monitors above.
	if monitorGroupHandlers != nil && authSvc != nil {
		monitorGroupsGroup := e.Group("/api/monitor-groups")
		monitorGroupsGroup.POST("", monitorGroupHandlers.Create, sessionAuth, requireCreateGroups)
		monitorGroupsGroup.GET("", monitorGroupHandlers.List, readAuth)
		monitorGroupsGroup.GET("/:id", monitorGroupHandlers.GetByID, readAuth)
		monitorGroupsGroup.PUT("/:id", monitorGroupHandlers.Update, sessionAuth)
		monitorGroupsGroup.DELETE("/:id", monitorGroupHandlers.Delete, sessionAuth)
	}

	// Heartbeat query routes (protected with auth middleware). Reads need view
	// access to the monitor (checked in the handler); clearing history destroys
	// data and is admin-only.
	if heartbeatHandlers != nil && authSvc != nil {
		hbGroup := e.Group("/api/monitors/:id/heartbeats")
		hbGroup.GET("", heartbeatHandlers.ListByMonitor, readAuth)
		hbGroup.GET("/chart", heartbeatHandlers.GetChartData, readAuth)
		hbGroup.DELETE("", heartbeatHandlers.ClearHistory, sessionAuth, requireAdmin)
	}

	// Latest auxiliary monitor conditions (capacity, session pool, and future
	// typed observations). The handler scopes every row through AccessService.
	if conditionHandlers != nil && authSvc != nil {
		e.GET("/api/monitor-conditions", conditionHandlers.List, middleware.AuthMiddleware(authSvc))
	}

	// Monitor-notification list (for monitor detail page UI).
	if notificationHandlers != nil && authSvc != nil {
		monNotifGroup := e.Group("/api/monitors/:id/notifications", middleware.AuthMiddleware(authSvc))
		monNotifGroup.GET("", notificationHandlers.ListForMonitor)
	}

	// Reusable message templates share the notification-management capability.
	// Provider is immutable after creation so a saved notification can never be
	// left pointing at a template for a different channel type.
	if notificationTemplateHandlers != nil && authSvc != nil {
		templateGroup := e.Group("/api/notification-templates", middleware.AuthMiddleware(authSvc), requireNotifications)
		templateGroup.POST("", notificationTemplateHandlers.Create)
		templateGroup.GET("", notificationTemplateHandlers.List)
		templateGroup.GET("/variables", notificationTemplateHandlers.Variables)
		templateGroup.GET("/:id", notificationTemplateHandlers.GetByID)
		templateGroup.PUT("/:id", notificationTemplateHandlers.Update)
		templateGroup.DELETE("/:id", notificationTemplateHandlers.Delete)
	}

	// Group-notification list (for the monitor-group form's provider checkboxes).
	// A notification attached here alerts on the FOLDER's own derived status.
	if notificationHandlers != nil && authSvc != nil {
		groupNotifGroup := e.Group("/api/monitor-groups/:id/notifications", middleware.AuthMiddleware(authSvc))
		groupNotifGroup.GET("", notificationHandlers.ListForGroup)
	}

	// Notification routes. Mutations (including "test", which sends a real message
	// to the outside world) require the can_manage_notifications capability; admins
	// hold it implicitly. Reads are scoped in the handler: capability holders see
	// every notification in the install, everyone else only those attached to
	// monitors they can view.
	if notificationHandlers != nil && authSvc != nil {
		notifGroup := e.Group("/api/notifications", middleware.AuthMiddleware(authSvc))
		notifGroup.POST("", notificationHandlers.Create, requireNotifications)
		notifGroup.GET("", notificationHandlers.List)
		notifGroup.GET("/:id", notificationHandlers.GetByID)
		notifGroup.GET("/:id/assignments", notificationHandlers.ListAssignments)
		notifGroup.PUT("/:id", notificationHandlers.Update, requireNotifications)
		notifGroup.DELETE("/:id", notificationHandlers.Delete, requireNotifications)
		notifGroup.POST("/:id/test", notificationHandlers.Test, requireNotifications)

		// Monitor-notification association.
		notifGroup.POST("/:id/monitor/:monitorId", notificationHandlers.AttachToMonitor, requireNotifications)
		notifGroup.PUT("/:id/monitor/:monitorId", notificationHandlers.UpdateMonitorLink, requireNotifications)
		notifGroup.DELETE("/:id/monitor/:monitorId", notificationHandlers.DetachFromMonitor, requireNotifications)

		// Group-notification association — the folder alerts on its own rollup.
		notifGroup.POST("/:id/group/:groupId", notificationHandlers.AttachToGroup, requireNotifications)
		notifGroup.DELETE("/:id/group/:groupId", notificationHandlers.DetachFromGroup, requireNotifications)
	}

	// Status page routes — ADMIN-ONLY, reads included. Status pages expose monitors
	// publicly, so who may curate them is an admin decision, and the authenticated
	// list would otherwise leak the names of monitors a non-admin cannot see.
	// (The PUBLIC status endpoints below are unauthenticated by design.)
	if statusPageHandlers != nil && authSvc != nil {
		spGroup := e.Group("/api/status-pages", middleware.AuthMiddleware(authSvc), requireAdmin)
		spGroup.POST("", statusPageHandlers.Create)
		spGroup.GET("", statusPageHandlers.List)
		spGroup.GET("/:id", statusPageHandlers.GetByID)
		spGroup.PUT("/:id", statusPageHandlers.Update)
		spGroup.DELETE("/:id", statusPageHandlers.Delete)

		// Incident management under status pages.
		spGroup.POST("/:spId/incidents", statusPageHandlers.CreateIncident)
		spGroup.GET("/:spId/incidents", statusPageHandlers.ListIncidents)
		spGroup.PUT("/:spId/incidents/:incId", statusPageHandlers.UpdateIncident)
		spGroup.GET("/:spId/incidents/:incId/updates", statusPageHandlers.ListIncidentUpdates)
		spGroup.POST("/:spId/incidents/:incId/updates", statusPageHandlers.CreateIncidentUpdate)
		spGroup.DELETE("/:spId/incidents/:incId", statusPageHandlers.DeleteIncident)
		spGroup.POST("/:spId/incidents/:incId/resolve", statusPageHandlers.ResolveIncident)

		// Status page monitor assignments.
		spGroup.POST("/:spId/monitors", statusPageHandlers.AddMonitor)
		spGroup.GET("/:spId/monitors", statusPageHandlers.ListMonitors)
		spGroup.PUT("/:spId/monitors", statusPageHandlers.ReorderMonitors)
		spGroup.DELETE("/:spId/monitors/:monitorId", statusPageHandlers.RemoveMonitor)

		// Status page CNAME management.
		spGroup.POST("/:spId/cnames", statusPageHandlers.AddCNAME)
		spGroup.GET("/:spId/cnames", statusPageHandlers.ListCNAMEs)
		spGroup.DELETE("/:spId/cnames/:cnameId", statusPageHandlers.RemoveCNAME)

		// Email subscription admin (Sprint C F3.1).
		spGroup.GET("/:spId/subscribers", statusPageHandlers.ListSubscribers)
		spGroup.DELETE("/:spId/subscribers/:subscriberId", statusPageHandlers.DeleteSubscriber)
		spGroup.GET("/:spId/subscription-channel", statusPageHandlers.GetSubscriptionChannel)
		spGroup.PUT("/:spId/subscription-channel", statusPageHandlers.SetSubscriptionChannel)
		spGroup.DELETE("/:spId/subscription-channel", statusPageHandlers.DeleteSubscriptionChannel)
	}

	// Public status page endpoints (no auth required).
	credentialLimit := middleware.DefaultCredentialRateLimitConfig()
	credentialLimit.RedisURL = opts.RateLimit.RedisURL
	// Every route that checks a page's access code draws on one budget.
	accessCodeLimit := middleware.CredentialRateLimit(credentialLimit)
	if statusPageHandlers != nil {
		e.GET("/api/status/pages/:slug", statusPageHandlers.GetBySlug)
		e.GET("/api/status/:slug", statusPageHandlers.GetPublicStatus)
		e.GET("/api/status/resolve", statusPageHandlers.ResolveDomain)
		e.POST(
			"/api/status/:slug/verify-access",
			statusPageHandlers.VerifyAccess,
			accessCodeLimit,
		)
		// Double-opt-in email subscribe / confirm / unsubscribe (rate-limited).
		e.POST(
			"/api/status/:slug/subscribers",
			statusPageHandlers.Subscribe,
			accessCodeLimit,
		)
		e.POST(
			"/api/status/subscriptions/confirm",
			statusPageHandlers.ConfirmSubscription,
			middleware.CredentialRateLimit(credentialLimit),
		)
		e.POST(
			"/api/status/subscriptions/unsubscribe",
			statusPageHandlers.Unsubscribe,
			middleware.CredentialRateLimit(credentialLimit),
		)
	}
	// Public status-page feeds (F3.6). Fail closed on access-protected pages.
	if feedHandlers != nil {
		// Feed readers poll with a feed token, which no budget applies to.
		limitAccessCode := middleware.WhenHeaderSet(handlers.AccessCodeHeader, accessCodeLimit)
		e.GET("/api/status/:slug/feed.xml", feedHandlers.Atom, limitAccessCode)
		e.GET("/api/status/:slug/calendar.ics", feedHandlers.Calendar, limitAccessCode)
	}

	// Tag routes (protected). Reading tags is open to any authenticated user — the
	// dashboard's tag filter needs the list, and a tag is just a name and a color.
	// Writing is admin-only: tags are install-wide (deleting one strips it from
	// every monitor carrying it), and assigning one to a monitor mutates that
	// monitor, which non-admins may not do.
	if tagHandlers != nil && authSvc != nil {
		tagGroup := e.Group("/api/tags", middleware.AuthMiddleware(authSvc))
		tagGroup.POST("", tagHandlers.Create, requireAdmin)
		tagGroup.GET("", tagHandlers.List)
		tagGroup.PUT("/:id", tagHandlers.Update, requireAdmin)
		tagGroup.DELETE("/:id", tagHandlers.Delete, requireAdmin)

		// Monitor tag assignments. GET is view-scoped in the handler.
		mtGroup := e.Group("/api/monitors/:id/tags", middleware.AuthMiddleware(authSvc))
		mtGroup.POST("", tagHandlers.AssignToMonitor, requireAdmin)
		mtGroup.DELETE("/:tag_id", tagHandlers.RemoveFromMonitor, requireAdmin)
		mtGroup.GET("", tagHandlers.ListForMonitor)
	}

	// Top-level incidents are install-wide and therefore admin-only.
	if statusPageHandlers != nil && authSvc != nil {
		e.GET("/api/incidents", statusPageHandlers.ListAllIncidents, readAuth, requireAdmin)
	}

	// F2.2 alert lifecycle. List/get/ack are session-scoped (view RBAC in handler).
	// Token ack is public — the high-entropy ack_token is the credential.
	if alertHandlers != nil {
		e.POST("/api/alerts/ack-by-token", alertHandlers.AcknowledgeByToken)
		if authSvc != nil {
			alertGroup := e.Group("/api/alerts")
			alertGroup.GET("", alertHandlers.List, readAuth)
			alertGroup.GET("/:id", alertHandlers.Get, readAuth)
			alertGroup.POST("/:id/ack", alertHandlers.Acknowledge, sessionAuth)
		}
	}

	// F2.3 escalation policies.
	//
	// Two different gates on purpose. Policy CRUD needs can_manage_notifications
	// (admins hold it implicitly) because a policy is a notification-routing
	// object whose steps name channels already behind that capability. But
	// ASSIGNING a policy to a monitor or a folder changes what that monitor does
	// when it fails, and AGENTS.md keeps monitor and group writes admin-only —
	// so assignment carries requireAdmin as well, and a non-admin notification
	// manager cannot rewire the paging of a monitor they may not even see.
	if escalationHandlers != nil && authSvc != nil {
		escGroup := e.Group("/api/escalation-policies", middleware.AuthMiddleware(authSvc), requireNotifications)
		escGroup.GET("", escalationHandlers.List)
		escGroup.POST("", escalationHandlers.Create)
		escGroup.GET("/:id", escalationHandlers.Get)
		escGroup.PUT("/:id", escalationHandlers.Update)
		escGroup.DELETE("/:id", escalationHandlers.Delete)
		// Reverse listing (policy → monitors/groups). Same gate as List, with
		// entity references projected through the caller's monitor/group visibility.
		// Writes stay admin-only on the assignment routes below.
		escGroup.GET("/:id/assignments", escalationHandlers.ListAssignments)

		monEscGroup := e.Group("/api/monitors/:id/escalation-policy",
			middleware.AuthMiddleware(authSvc), requireAdmin, requireNotifications)
		monEscGroup.GET("", escalationHandlers.GetMonitorAssignment)
		monEscGroup.PUT("", escalationHandlers.SetMonitorAssignment)

		grpEscGroup := e.Group("/api/monitor-groups/:id/escalation-policy",
			middleware.AuthMiddleware(authSvc), requireAdmin, requireNotifications)
		grpEscGroup.GET("", escalationHandlers.GetGroupAssignment)
		grpEscGroup.PUT("", escalationHandlers.SetGroupAssignment)
	}

	// Maintenance window routes. Mutations require the can_manage_maintenance
	// capability (admins hold it implicitly); reads are scoped in the handler —
	// capability holders see every window, everyone else only the windows covering
	// monitors they can view.
	if maintenanceHandlers != nil && authSvc != nil {
		maintGroup := e.Group("/api/maintenance")
		maintGroup.POST("", maintenanceHandlers.Create, sessionAuth, requireMaintenance)
		maintGroup.GET("", maintenanceHandlers.List, readAuth)
		maintGroup.GET("/:id", maintenanceHandlers.Get, readAuth)
		maintGroup.PUT("/:id", maintenanceHandlers.Update, sessionAuth, requireMaintenance)
		maintGroup.DELETE("/:id", maintenanceHandlers.Delete, sessionAuth, requireMaintenance)

		maintMonGroup := e.Group("/api/maintenance/:id/monitors")
		maintMonGroup.POST("", maintenanceHandlers.AssignMonitor, sessionAuth, requireMaintenance)
		maintMonGroup.DELETE("/:monitor_id", maintenanceHandlers.UnassignMonitor, sessionAuth, requireMaintenance)
		maintMonGroup.GET("", maintenanceHandlers.ListMonitors, readAuth)
	}

	// MCP automation over REST (L01): only an API key with the mcp:automation
	// scope passes the handler; it prepares plans and reads its own plans.
	if opts.AutomationREST != nil && authSvc != nil {
		keyAuth := middleware.SessionOrAPIKey(authSvc, apiKeyRepo, domain.MCPAutomationScope)
		e.POST("/api/automation/v1/plans/monitors", opts.AutomationREST.PrepareMonitor, keyAuth)
		e.GET("/api/automation/v1/plans/:id", opts.AutomationREST.GetPlan, keyAuth)
	}

	// MCP automation (L01). Session only: an API key or OAuth token can never
	// review, approve or enroll. Passkey ceremonies share the sign-in budgets.
	if opts.Automation != nil && authSvc != nil {
		automation := e.Group("/api/automation", sessionAuth)
		automation.GET("/operations/:id", opts.Automation.GetPlan)
		automation.POST("/operations/:id/cancel", opts.Automation.CancelPlan)
		automation.POST("/operations/:id/approve/begin", opts.Automation.BeginApproval, authBeginLimit)
		automation.POST("/operations/:id/approve/finish", opts.Automation.FinishApproval, signInLimit)
		automation.GET("/enrollments", opts.Automation.ListEnrollments)
		automation.POST("/enrollments/begin", opts.Automation.BeginEnrollment, authBeginLimit)
		automation.POST("/enrollments/finish", opts.Automation.FinishEnrollment, signInLimit)
		automation.DELETE("/enrollments/:id", opts.Automation.RevokeEnrollment)
	}

	// API key routes — ADMIN-ONLY, reads included. An API key is a credential that
	// carries its owner's authority; minting one is an admin act.
	if apiKeyHandlers != nil && authSvc != nil {
		keyGroup := e.Group("/api/api-keys", middleware.AuthMiddleware(authSvc), requireAdmin)
		keyGroup.POST("", apiKeyHandlers.Create)
		keyGroup.GET("", apiKeyHandlers.List)
		keyGroup.DELETE("/:id", apiKeyHandlers.Delete)
		selfKeys := e.Group("/api/me/api-keys", sessionAuth, middleware.RequireCapability(accessSvc, middleware.CapCreateAPIKeys))
		selfKeys.GET("", apiKeyHandlers.ListSelf)
		selfKeys.POST("", apiKeyHandlers.CreateSelf)
		selfKeys.DELETE("/:id", apiKeyHandlers.DeleteSelf)
	}

	// Proxy routes — ADMIN-ONLY, reads included. Proxies carry credentials and
	// decide where a check's traffic is routed; that is infrastructure config.
	if proxyHandlers != nil && authSvc != nil {
		proxyGroup := e.Group("/api/proxies", middleware.AuthMiddleware(authSvc), requireAdmin)
		proxyGroup.POST("", proxyHandlers.Create)
		proxyGroup.GET("", proxyHandlers.List)
		proxyGroup.PUT("/:id", proxyHandlers.Update)
		proxyGroup.DELETE("/:id", proxyHandlers.Delete)
	}

	// Backup export/import — ADMIN-ONLY. Export includes secrets by design (see
	// handlers.BackupHandlers.Export and services.BackupDocument), so it is an
	// install-wide credential dump: nothing short of admin may call it.
	if backupHandlers != nil && authSvc != nil {
		backupGroup := e.Group("/api/backup", middleware.AuthMiddleware(authSvc), requireAdmin)
		backupGroup.GET("/export", backupHandlers.Export)
		backupGroup.POST("/import", backupHandlers.Import)
	}

	// Declarative config-as-code — ADMIN-ONLY. Export is secret-redacted;
	// apply is idempotent and prune-optional. Auth is session JWT or a
	// write-scoped API key (GitOps CI). See docs/F5-S14-CONFIG-AS-CODE-CONTRACTS.md.
	if configHandlers != nil && authSvc != nil {
		configAuth := middleware.AuthMiddleware(authSvc)
		if apiKeyRepo != nil {
			configAuth = middleware.SessionOrAPIKey(authSvc, apiKeyRepo, "write")
		}
		configGroup := e.Group("/api/config", configAuth, requireAdmin)
		configGroup.GET("/export", configHandlers.Export)
		configGroup.POST("/validate", configHandlers.Validate)
		configGroup.POST("/plan", configHandlers.Plan)
		configGroup.POST("/apply", configHandlers.Apply)
	}

	// Admin user-management routes. Self-registration is disabled (see
	// AuthHandlers.Register), so these are reachable via a session JWT or
	// an API key with the "write" scope, AND the resolved principal must
	// be an admin (domain.User.IsAdmin) — enforced by RequireAdmin, which
	// runs after SessionOrAPIKey has resolved ContextUserIDKey.
	if userHandlers != nil && authSvc != nil && apiKeyRepo != nil {
		userGroup := e.Group("/api/users",
			middleware.SessionOrAPIKey(authSvc, apiKeyRepo, "write"),
			middleware.RequireAdmin(authSvc),
		)
		userGroup.POST("", userHandlers.Create)
		userGroup.GET("", userHandlers.List)
		userGroup.GET("/:id", userHandlers.GetByID)
		userGroup.PUT("/:id", userHandlers.Update)
		userGroup.DELETE("/:id", userHandlers.Delete)

		// RBAC grant administration: which monitors and groups a user may see.
		// PUT replaces the user's whole grant set (see UserHandlers.UpdatePermissions).
		userGroup.GET("/:id/permissions", userHandlers.GetPermissions)
		userGroup.PUT("/:id/permissions", userHandlers.UpdatePermissions)
		userGroup.GET("/:id/extension-access", userHandlers.GetExtensionAccess)
		userGroup.PUT("/:id/extension-access", userHandlers.ReplaceExtensionAccess)
	}

	// Prometheus metrics (protected by API key middleware).
	if metricsExporter != nil && authSvc != nil && apiKeyRepo != nil {
		m := middleware.APIKeyMiddleware(authSvc, apiKeyRepo)
		h, _ := metricsExporter.Handler()
		if hh, ok := h.(http.Handler); ok {
			e.GET("/metrics", echo.WrapHandler(hh), m)
		}
	}

	// WebSocket upgrade endpoint. The handler authenticates the short-lived,
	// /ws-scoped HttpOnly cookie issued by POST /api/auth/ws-session.
	if wsHandlers != nil {
		e.GET("/ws", wsHandlers.HandleWS)
	}

	// Public push ingest endpoint (no auth; token in path is the credential).
	if pushHandler != nil {
		e.POST("/api/push/:token", pushHandler.Receive)
		e.GET("/api/push/:token", pushHandler.Receive)
	}

	// Public status badge endpoints (no auth). These render shields.io-style
	// SVG images (status/uptime/ping) for embedding in external READMEs, the
	// same way Uptime Kuma's badges work — anyone who knows a monitor id can
	// read that monitor's status/uptime/ping via its badge image.
	if badgeHandlers != nil {
		e.GET("/api/badge/:id/status.svg", badgeHandlers.Status)
		e.GET("/api/badge/:id/uptime.svg", badgeHandlers.Uptime)
		e.GET("/api/badge/:id/ping.svg", badgeHandlers.Ping)
	}

	// Embedded frontend SPA static file serving.
	// Overrides Echo's HTTPErrorHandler so that 404s for non-API/WS paths
	// serve index.html (SPA fallback). API and WS 404s pass through to
	// the default handler. Manual file serving avoids http.FileServer's
	// directory redirect (301) behavior.
	//
	// statusMeta + publicOrigin are closed over so only the HTML fallback
	// gets per-page OG tags; JS/CSS assets stay byte-identical (Sprint C R2.8).
	if _, statErr := fs.Stat(webAssets, "web/dist/index.html"); statErr == nil {
		distFS, subErr := fs.Sub(webAssets, "web/dist")
		if subErr == nil {
			files := newWebFiles(distFS)
			prevHandler := e.HTTPErrorHandler
			e.HTTPErrorHandler = func(err error, c echo.Context) {
				if c.Response().Committed {
					return
				}
				he, ok := err.(*echo.HTTPError)
				if ok && he.Code == http.StatusNotFound {
					path := c.Request().URL.Path
					if !strings.HasPrefix(path, "/api") && !strings.HasPrefix(path, "/ws") {
						servePath := strings.TrimPrefix(path, "/")
						if servePath == "" {
							servePath = "index.html"
						}
						if serveErr := serveEmbeddedFile(c, files, servePath, statusMeta, publicOrigin); serveErr == nil {
							return
						}
					}
				}
				prevHandler(err, c)
			}
		}
	}

	return e
}

// serveEmbeddedFile serves a file from the embedded FS directly to the response.
// Falls back to index.html for SPA client-side routes. Avoids http.FileServer
// which issues 301 redirects for directory paths.
func serveEmbeddedFile(c echo.Context, files *webFiles, reqPath string, statusMeta StatusPageMetaResolver, publicOrigin string) error {
	// Try to open the requested file.
	f, err := files.fsys.Open(reqPath)
	if err != nil {
		// File not found → serve index.html (SPA fallback).
		return serveFileContent(c, files, "index.html", statusMeta, publicOrigin)
	}
	defer func() { _ = f.Close() }()

	stat, err := f.Stat()
	if err != nil {
		return serveFileContent(c, files, "index.html", statusMeta, publicOrigin)
	}

	// If it's a directory, try index.html inside it, then fall back to root index.html.
	if stat.IsDir() {
		indexPath := strings.TrimSuffix(reqPath, "/") + "/index.html"
		if _, err := files.fsys.Open(indexPath); err == nil {
			return serveFileContent(c, files, indexPath, statusMeta, publicOrigin)
		}
		return serveFileContent(c, files, "index.html", statusMeta, publicOrigin)
	}

	return serveFileContent(c, files, reqPath, statusMeta, publicOrigin)
}

// serveFileContent serves a single file from the embedded FS using Echo's response.
// When name is index.html, page-specific OG/Twitter metadata is injected for
// published public status pages (slug or custom-domain root). The content of
// other files is never changed, only compressed.
func serveFileContent(c echo.Context, files *webFiles, name string, statusMeta StatusPageMetaResolver, publicOrigin string) error {
	file, err := files.load(name)
	if err != nil {
		return echo.NewHTTPError(http.StatusNotFound, "Not Found")
	}

	if name == "index.html" || strings.HasSuffix(name, "/index.html") {
		origin := strings.TrimRight(strings.TrimSpace(publicOrigin), "/")
		if origin == "" {
			scheme := "http"
			if c.Request().TLS != nil {
				scheme = "https"
			}
			if xf := c.Request().Header.Get("X-Forwarded-Proto"); xf != "" {
				scheme = xf
			}
			origin = scheme + "://" + c.Request().Host
		}
		data := InjectStatusPageMeta(
			c.Request().Context(),
			statusMeta,
			c.Request().URL.Path,
			c.Request().Host,
			origin,
			file.data,
		)
		file = &webFile{data: data, contentType: file.contentType, tag: webTag(data)}
	}

	return writeWebFile(c, name, file)
}
