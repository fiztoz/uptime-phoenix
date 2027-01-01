# Uptime Phoenix — Detailed Design Document

> A self-hosted, K8s-native, minimal-dependency monitoring tool.
> Architecture: Port-and-Adapter (Hexagonal). Stack: Go + Svelte 5. Database: MariaDB (SQLite for dev).

---

## Table of Contents

1. [Design Principles](#1-design-principles)
2. [System Architecture](#2-system-architecture)
3. [Port-and-Adapter Layout](#3-port-and-adapter-layout)
4. [Domain Model](#4-domain-model)
5. [Port Interfaces](#5-port-interfaces)
6. [Database Schema (MariaDB)](#6-database-schema-mariadb)
7. [Monitor Types (Checker Adapters)](#7-monitor-types-checker-adapters)
8. [Notification Providers (Sender Adapters)](#8-notification-providers-sender-adapters)
9. [Real-time Layer (WebSocket + EventBus)](#9-real-time-layer-websocket--eventbus)
10. [Frontend Architecture (Svelte 5)](#10-frontend-architecture-svelte-5)
11. [Authentication & 2FA](#11-authentication--2fa)
12. [Status Pages](#12-status-pages)
13. [Scheduler & Heartbeat Lifecycle](#13-scheduler--heartbeat-lifecycle)
14. [Observability](#14-observability)
15. [Deployment (K8s + Helm)](#15-deployment-k8s--helm)

---

## 1. Design Principles

1. **Minimal dependencies by default.** One pod, one PVC, zero external services. `helm install` → works. Redis, external MariaDB, and separate web tier are opt-in, never required.
2. **Domain logic is pure.** `internal/core/` imports no framework, no DB driver, no HTTP library. Only stdlib + domain types.
3. **Every integration is one file.** Each monitor type and each notification provider is a single Go file implementing one interface. The compiler enforces the contract.
4. **EventBus is a port.** In-process in Phase 1, Redis pub/sub in Phase 2. Domain code calls `bus.Publish(ctx, evt)` and never knows the difference.
5. **Database is hot-pluggable.** MariaDB (default) and SQLite (dev) implement the same `Repository` interface. Postgres can be added as a third adapter without touching domain code.
6. **Frontend is embedded by default.** `//go:embed web/dist` serves the SPA from the Go binary. Splitting to a separate nginx Deployment is a Helm value, not a code change.
7. **K8s-native from day 1.** Health probes, graceful shutdown, PDB, ConfigMap/Secret-based config, Helm chart packaging.
8. **Lean.** No required Kafka, RabbitMQ, message brokers, or external DB operators. Only add infrastructure when scale demands it.

---

## 2. System Architecture

### Default Deployment (Phase 1 — single pod, zero external dependencies)

```
                    ┌─────────────────────────────────────────┐
                    │           Browser / Mobile              │
                    │      (Svelte 5 SPA + SvelteKit SSG)    │
                    └──────────────────┬──────────────────────┘
                                       │ HTTPS + WSS
                    ┌──────────────────▼──────────────────────┐
                    │       Ingress (nginx / traefik)         │
                    │       TLS, proxy-read-timeout: 3600     │
                    └──────────────────┬──────────────────────┘
                                       │
                    ┌──────────────────▼──────────────────────┐
                    │         phoenix (single pod)            │
                    │                                         │
                    │  ┌──────────────────────────────────┐   │
                    │  │  Echo HTTP server (:3000)        │   │
                    │  │  ├─ /api/*  → REST handlers      │   │
                    │  │  ├─ /ws    → WebSocket hub       │   │
                    │  │  ├─ /metrics → Prometheus        │   │
                    │  │  └─ /*     → embedded SPA (SSG)  │   │
                    │  └────────────┬─────────────────────┘   │
                    │               │                         │
                    │  ┌────────────▼─────────────────────┐   │
                    │  │  Core Services (use cases)       │   │
                    │  │  MonitorService, HeartbeatService│   │
                    │  │  NotificationService, AuthService│   │
                    │  │  StatusPageService               │   │
                    │  └────┬────────┬──────────┬─────────┘   │
                    │       │        │          │             │
                    │  ┌────▼──┐ ┌──▼────┐ ┌───▼──────────┐  │
                    │  │EventBus│ │Sched-│ │ Checker Pool │  │
                    │  │(in-proc)│ │  uler│ │ (13 types)  │  │
                    │  └────┬──┘ └──┬────┘ └──────────────┘  │
                    │       │       │                        │
                    │  ┌────▼───────▼────────────────────┐   │
                    │  │  Repository (MariaDB or SQLite) │   │
                    │  └────────────────┬────────────────┘   │
                    └───────────────────┼────────────────────┘
                                        │
                         ┌──────────────▼──────────────┐
                         │   PVC (MariaDB data, 10Gi)  │
                         └─────────────────────────────┘
```

### Opt-in Scaled Deployment (Phase 2 — multi-pod)

```
           ┌──────────────┐  ┌──────────────┐  ┌──────────────┐
           │ uptime-phoenix-api │  │ uptime-phoenix-api │  │ uptime-phoenix-api │  (HPA, 2-N)
           │ (stateless)  │  │ (stateless)  │  │ (stateless)  │
           │ HTTP + WS    │  │ HTTP + WS    │  │ HTTP + WS    │
           └──────┬───────┘  └──────┬───────┘  └──────┬───────┘
                  │                 │                 │
                  └────────┬────────┘                 │
                           │  pub/sub                 │
                  ┌────────▼────────┐         ┌───────▼────────┐
                  │     Redis       │         │   MariaDB      │
                  │ (event fan-out) │         │ (source of     │
                  └────────┬────────┘         │   truth)       │
                           │                  └────────────────┘
                  ┌────────▼────────┐
                  │ uptime-phoenix-worker │  (replicas=1, PDB)
                  │ scheduler +     │
                  │ checkers +      │
                  │ notifications   │
                  └─────────────────┘
```

All transitions from default → scaled are **Helm value changes**, not code changes.

---

## 3. Port-and-Adapter Layout

```
phoenix/
├── cmd/
│   ├── app/main.go                    # Phase 1: all-in-one entry point
│   ├── api/main.go                    # Phase 2: stateless API entry point
│   └── worker/main.go                 # Phase 2: scheduler entry point
│
├── internal/
│   ├── core/                          # ══ HEXAGON CENTER ══
│   │   ├── domain/                    # Pure types, no imports
│   │   │   ├── monitor.go
│   │   │   ├── heartbeat.go
│   │   │   ├── status.go
│   │   │   ├── notification.go
│   │   │   ├── status_page.go
│   │   │   ├── tag.go
│   │   │   ├── maintenance.go
│   │   │   ├── user.go
│   │   │   ├── api_key.go
│   │   │   ├── incident.go
│   │   │   └── errors.go
│   │   ├── ports/                     # Interfaces only
│   │   │   ├── repository.go          # MonitorRepo, HeartbeatRepo, etc.
│   │   │   ├── checker.go             # Checker interface
│   │   │   ├── notifier.go            # NotificationSender interface
│   │   │   ├── eventbus.go            # EventBus interface
│   │   │   ├── scheduler.go           # Scheduler interface
│   │   │   ├── auth.go                # Authenticator, TwoFactor
│   │   │   ├── clock.go               # Clock
│   │   │   ├── logger.go              # Logger
│   │   │   ├── metrics.go             # MetricsExporter
│   │   │   └── config.go              # ConfigProvider
│   │   └── services/                  # Use cases — depend only on ports
│   │       ├── monitor_service.go
│   │       ├── heartbeat_service.go
│   │       ├── notification_service.go
│   │       ├── statuspage_service.go
│   │       ├── auth_service.go
│   │       ├── tag_service.go
│   │       ├── maintenance_service.go
│   │       └── aggregate_service.go   # rollup computation
│   │
│   └── adapters/                      # ══ HEXAGON EDGES ══
│       ├── http/                      # Primary (inbound)
│       │   ├── router.go              # Echo router setup
│       │   ├── middleware/            # auth, cors, ratelimit, requestid
│       │   └── handlers/             # one file per resource
│       ├── ws/                        # Primary (inbound) — WebSocket
│       │   ├── hub.go                 # connection manager
│       │   └── events.go              # event name constants
│       ├── repository/                # Secondary (outbound) — DB
│       │   ├── mariadb/               # MariaDB adapter (Bun)
│       │   │   ├── repo.go
│       │   │   └── migrations/
│       │   └── sqlite/                # SQLite adapter (Bun, CGO-free)
│       │       ├── repo.go
│       │       └── migrations/
│       ├── eventbus/                  # Secondary — event transport
│       │   ├── memory.go              # in-process (Phase 1 default)
│       │   └── redis.go               # Redis pub/sub (Phase 2 opt-in)
│       ├── checker/                   # Secondary — monitor types
│       │   ├── http.go                # HTTP(s) + keyword + JSON query + TLS
│       │   ├── tcp.go
│       │   ├── ping.go                # pro-bing (ICMP)
│       │   ├── dns.go                 # miekg/dns
│       │   ├── websocket.go           # coder/websocket
│       │   ├── push.go                # inbound HTTP receiver
│       │   ├── docker.go              # docker/docker/client
│       │   ├── mqtt.go                # eclipse/paho.mqtt.golang
│       │   ├── rabbitmq.go            # github.com/rabbitmq/amqp091-go
│       │   ├── grpc.go                # google.golang.org/grpc health
│       │   ├── snmp.go                # gosnmp/gosnmp
│       │   ├── database.go            # postgres/mysql/mariadb/mssql/mongo/redis; ping + select_1; optional session/storage thresholds
│       │   ├── database_capacity.go   # session-pool / storage queries (fixed SQL) + threshold math
│       │   ├── s3.go                  # AWS / MinIO / S3-compatible signed HeadBucket / HeadObject / GetObject
│       │   ├── s3_sigv4.go            # in-tree SigV4 (no AWS SDK)
│       │   └── registry.go            # auto-registers all checkers
│       ├── notifier/                  # Secondary — 11 notification providers
│       │   ├── telegram.go
│       │   ├── discord.go
│       │   ├── slack.go
│       │   ├── smtp.go                # email
│       │   ├── webhook.go
│       │   ├── teams.go
│       │   ├── mattermost.go
│       │   ├── gotify.go
│       │   ├── bark.go
│       │   ├── feishu.go
│       │   ├── line.go
│       │   ├── ratelimit.go           # shared retry/backoff middleware
│       │   ├── alert_format.go        # shared payload / severity helpers
│       │   └── registry.go
│       ├── auth/                      # Secondary
│       │   ├── jwt.go                 # golang-jwt/jwt/v5
│       │   ├── totp.go                # pquerna/otp
│       │   ├── password.go            # golang.org/x/crypto/bcrypt
│       │   ├── webauthn.go            # go-webauthn
│       │   └── oidc.go                # coreos/go-oidc + golang.org/x/oauth2
│       ├── scheduler/                 # Secondary
│       │   ├── local.go               # in-process (robfig/cron/v3)
│       │   └── sharded.go             # DB-leased multi-worker (shipped)
│       ├── metrics/                   # Secondary
│       │   └── prometheus.go          # prometheus/client_golang
│       └── logger/                    # Secondary
│           └── slog.go                # log/slog
│
├── web/                               # Svelte 5 + SvelteKit frontend
│   ├── src/
│   │   ├── routes/
│   │   │   ├── (admin)/               # SPA mode (ssr=false)
│   │   │   │   ├── dashboard/
│   │   │   │   ├── monitors/
│   │   │   │   ├── settings/
│   │   │   │   └── incidents/
│   │   │   └── (public)/              # SSG mode (prerender=true)
│   │   │       └── [domain]/
│   │   ├── lib/
│   │   │   ├── stores/                # runes-based ($state, $derived)
│   │   │   │   ├── ws.svelte.ts       # WebSocket client + reconnection
│   │   │   │   ├── monitors.svelte.ts
│   │   │   │   └── auth.svelte.ts
│   │   │   ├── components/
│   │   │   │   ├── ui/                # shadcn-svelte primitives
│   │   │   │   └── charts/            # LayerCake charts
│   │   │   └── i18n/                  # paraglide-js output
│   │   └── hooks.server.ts            # auth guard + custom domain routing
│   ├── static/
│   ├── project.inlang/                # i18n config
│   ├── svelte.config.js
│   └── vite.config.ts
│
├── charts/uptime-phoenix/                    # Helm chart
│   ├── Chart.yaml
│   ├── values.yaml
│   └── templates/
│       ├── deployment.yaml            # single-pod (default) or split
│       ├── service.yaml
│       ├── ingress.yaml
│       ├── pvc.yaml
│       ├── secret.yaml
│       ├── configmap.yaml
│       ├── pdb.yaml
│       └── _helpers.tpl
│
├── Dockerfile                         # Go binary, CGO_ENABLED=0, distroless
├── go.mod
├── go.sum
└── Makefile
```

### Dependency Direction Rule

```
cmd/ ──▶ adapters/ ──▶ core/services/ ──▶ core/ports/ ──▶ core/domain/
           │                                              (pure types)
           └── implements core/ports/* interfaces
```

**Adapters depend on core. Core never depends on adapters.**

---

## 4. Domain Model

```go
// internal/core/domain/status.go
package domain

type Status int

const (
    StatusDown       Status = 0
    StatusUp         Status = 1
    StatusPending    Status = 2
    StatusMaintenance Status = 3
)

func (s Status) String() string {
    switch s {
    case StatusUp:         return "UP"
    case StatusDown:       return "DOWN"
    case StatusPending:    return "PENDING"
    case StatusMaintenance: return "MAINTENANCE"
    default:               return "UNKNOWN"
    }
}
```

```go
// internal/core/domain/monitor.go
package domain

type Monitor struct {
    ID              int64
    UserID          int64
    Name            string
    Type            string            // "http", "tcp", "ping", "dns", ...
    Active          bool
    Interval        int               // seconds between checks
    RetryInterval   int               // seconds between retries
    MaxRetries      int
    Timeout         float64           // seconds
    Config          map[string]any    // per-type config (JSONB in DB)
    AcceptedStatusCodes []string      // for HTTP: ["200-299", "301"]
    ProxyID         *int64
    UpsideDown      bool              // flip UP/DOWN
    ResendInterval  int               // minutes between repeated alerts
    PushToken       string            // for push-type monitors
    ParentID        *int64            // for grouping
    Weight          int               // display order
    CreatedAt       time.Time
    UpdatedAt       time.Time
}
```

```go
// internal/core/domain/heartbeat.go
package domain

type Heartbeat struct {
    ID          int64
    MonitorID   int64
    Status      Status
    Time        time.Time
    Msg         string
    Ping        int               // latency in ms (NULL if not measured)
    Duration    int               // total check duration in ms
    Important   bool              // flagged for extended retention
    DownCount   int               // consecutive down count
}
```

```go
// internal/core/domain/monitor_condition.go
package domain

type ConditionState string // ok, warning, error; stale is derived from freshness

type ConditionObservation struct {
    Kind       string       // session_pool or storage
    State      ConditionState
    Used       *float64     // nil means no measurement; zero remains meaningful
    Limit      *float64
    Percent    *float64
    Threshold  *float64
    Unit       string       // connections or bytes
    Resource   string       // engine-specific semantic label
    Scope      string
    Source     string
    Message    string
    ObservedAt time.Time
    StaleAfter time.Time
}

type MonitorCondition struct {
    MonitorID int64
    ConditionObservation
    LastSuccessAt     *time.Time
    ConsecutiveState  ConditionState
    ConsecutiveCount  int
    LastNotifiedState ConditionState
    LastNotifiedAt    *time.Time
}
```

```go
// internal/core/domain/notification.go
package domain

type Notification struct {
    ID            int64
    UserID        int64
    Name          string
    Type          string            // "telegram", "discord", "slack", ...
    Active        bool
    IsDefault     bool
    IncludeAckURL bool              // default false; Discord uses a Link button when on
    TemplateID    *int64           // nil = provider's built-in layout
    Config        map[string]any    // per-provider config (JSONB in DB)
    CreatedAt     time.Time
    UpdatedAt     time.Time
}

type NotificationTemplate struct {
    ID            int64
    UserID        int64
    Name          string
    Provider      string         // discord, smtp, webhook, or line
    TitleTemplate string         // Discord embed title / SMTP subject
    BodyTemplate  string
    Config        map[string]any // provider-specific layout (Discord embeds / SMTP HTML)
    CreatedAt     time.Time
    UpdatedAt     time.Time
}

type AlertContext struct {
    AlertScope     string         // monitor or group
    MonitorID      int64
    MonitorName    string
    MonitorType    string
    MonitorTarget  string
    GroupID        int64
    GroupName      string
    GroupCondition GroupCondition
    Status         Status
    PreviousStatus Status
    Message        string
    Duration       time.Duration
    StartedAt      time.Time
    CheckOutput    string
    Tags           map[string]string
    EventKind      string         // status_change, certificate_expiry, capacity_condition
    ConditionKind  string
    ConditionState ConditionState
    // ConditionUsed/Limit/Percent/Threshold + unit/resource/scope/source/observed_at
    // are populated only for capacity_condition.
}
```

```go
// internal/core/domain/status_page.go
package domain

type StatusPage struct {
    ID              int64
    Slug            string
    Title           string
    Description     string
    Icon            string
    Theme           string            // "light", "dark", "auto"
    Published       bool
    CustomDomain    string
    PasswordHash    string            // optional protection
    FooterText      string
    CustomCSS       string
    ShowTags        bool
    AutoResolveIncidents bool
    CreatedAt       time.Time
    UpdatedAt       time.Time
}
```

*(Additional domain types: `User`, `Tag`, `MaintenanceWindow`, `APIKey`, `Incident`, `Proxy`, `DockerHost`, `TLSInfo`, `Setting` — same pattern, pure structs.)*

---

## 5. Port Interfaces

```go
// internal/core/ports/repository.go
package ports

import "context"
import "github.com/fiztoz/uptime-phoenix/internal/core/domain"

type MonitorRepository interface {
    Create(ctx context.Context, m *domain.Monitor) error
    GetByID(ctx context.Context, id int64) (*domain.Monitor, error)
    List(ctx context.Context, filter MonitorFilter) ([]*domain.Monitor, error)
    ListActive(ctx context.Context) ([]*domain.Monitor, error)
    Update(ctx context.Context, m *domain.Monitor) error
    Delete(ctx context.Context, id int64) error
}

type HeartbeatRepository interface {
    Save(ctx context.Context, h *domain.Heartbeat) error
    GetLatest(ctx context.Context, monitorID int64) (*domain.Heartbeat, error)
    ListByMonitor(ctx context.Context, monitorID int64, from, to time.Time) ([]*domain.Heartbeat, error)
    SaveAggregate1m(ctx context.Context, agg *Aggregate1m) error
    SaveAggregate1h(ctx context.Context, agg *Aggregate1h) error
    SaveAggregate1d(ctx context.Context, agg *Aggregate1d) error
    GetAggregate1m(ctx context.Context, monitorID int64, from time.Time) ([]*Aggregate1m, error)
    GetAggregate1h(ctx context.Context, monitorID int64, from time.Time) ([]*Aggregate1h, error)
    GetAggregate1d(ctx context.Context, monitorID int64, from time.Time) ([]*Aggregate1d, error)
}

type MonitorConditionRepository interface {
    Upsert(ctx context.Context, condition *domain.MonitorCondition) error
    Get(ctx context.Context, monitorID int64, kind string) (*domain.MonitorCondition, error)
    ListAll(ctx context.Context) ([]*domain.MonitorCondition, error)
    ListByMonitorIDs(ctx context.Context, monitorIDs []int64) ([]*domain.MonitorCondition, error)
    DeleteKind(ctx context.Context, monitorID int64, kind string) error
    DeleteByMonitor(ctx context.Context, monitorID int64) error
}

// Similar interfaces for: NotificationRepository, StatusPageRepository,
// TagRepository, MaintenanceRepository, APIKeyRepository, IncidentRepository,
// UserRepository, SettingRepository, ProxyRepository, DockerHostRepository,
// TLSInfoRepository
```

```go
// internal/core/ports/checker.go
package ports

import "context"

type CheckResult struct {
    Status     domain.Status
    LatencyMs  int64 // primary connect/ping/select latency
    DurationMs int64 // complete check, including optional auxiliary queries
    Message    string
    Metadata   map[string]string  // e.g. {"tls_days_remaining": "45"}
    Conditions []domain.ConditionObservation
}

type Checker interface {
    Type() string
    Validate(config map[string]any) error
    Check(ctx context.Context, config map[string]any) (CheckResult, error)
}
```

```go
// internal/core/ports/notifier.go
package ports

import "context"
import "github.com/fiztoz/uptime-phoenix/internal/core/domain"

type NotificationSender interface {
    Type() string
    Validate(config map[string]any) error
    Send(ctx context.Context, config map[string]any, alert domain.AlertContext) error
}
```

```go
// internal/core/ports/eventbus.go
package ports

import "context"

type Event struct {
    Type    string
    Payload any
}

type EventBus interface {
    Publish(ctx context.Context, event Event) error
    Subscribe(eventType string) <-chan Event
    Close()
}
```

```go
// internal/core/ports/auth.go
package ports

import "context"
import "github.com/fiztoz/uptime-phoenix/internal/core/domain"

type Authenticator interface {
    Login(ctx context.Context, username, password string) (token string, err error)
    VerifyToken(ctx context.Context, token string) (userID int64, err error)
    HashPassword(password string) (string, error)
    VerifyPassword(hashed, password string) error
}

type TwoFactor interface {
    GenerateSecret() (secret string, qrURL string, err error)
    VerifyToken(secret, token string) bool
}
```

---

## 6. Database Schema (MariaDB)

### Design Notes

- **MariaDB 10.11+** (or 11.x) as the primary engine.
- **SQLite** for local dev and single-node edge (via `modernc.org/sqlite`, CGO-free).
- **Bun** as the query builder — supports both MariaDB and SQLite from the same Go code.
- **JSON columns** for per-type monitor config and per-provider notification config (MariaDB `JSON` type; SQLite stores as TEXT).
- **Partitioning** by RANGE on `time` for the `heartbeats` table (monthly partitions).
- **Migrations** via `bun/migrate` — versioned `.sql` files, embedded in binary.
  MariaDB and SQLite stay lockstep through `031_user_extension_visibility`; every
  schema change has matching up/down files for both adapters.

### Core Tables

```sql
-- 001_init.up.sql (MariaDB variant)

-- users
CREATE TABLE users (
    id              BIGINT AUTO_INCREMENT PRIMARY KEY,
    username        VARCHAR(255) NOT NULL UNIQUE,
    password_hash   VARCHAR(255) NOT NULL,
    active          BOOLEAN NOT NULL DEFAULT TRUE,
    timezone        VARCHAR(150) DEFAULT 'UTC',
    totp_secret     VARBINARY(128),          -- encrypted TOTP secret
    totp_enabled    BOOLEAN NOT NULL DEFAULT FALSE,
    created_at      TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at      TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP
);

-- monitors (per-type config in JSON column)
CREATE TABLE monitors (
    id              BIGINT AUTO_INCREMENT PRIMARY KEY,
    user_id         BIGINT,
    name            VARCHAR(255) NOT NULL,
    description     TEXT,
    type            VARCHAR(30) NOT NULL,    -- http, tcp, ping, dns, ...
    active          BOOLEAN NOT NULL DEFAULT TRUE,
    interval        INT NOT NULL DEFAULT 60,
    retry_interval  INT NOT NULL DEFAULT 0,
    max_retries     INT NOT NULL DEFAULT 0,
    timeout         DOUBLE NOT NULL DEFAULT 30.0,
    parent_id       BIGINT,
    weight          INT NOT NULL DEFAULT 2000,
    push_token      VARCHAR(64),
    proxy_id        BIGINT,
    tls_ignore      BOOLEAN NOT NULL DEFAULT FALSE,
    accepted_statuscodes JSON NOT NULL DEFAULT '["200-299"]',
    resend_interval INT NOT NULL DEFAULT 0,
    upside_down     BOOLEAN NOT NULL DEFAULT FALSE,
    config          JSON NOT NULL,           -- per-type config
    docker_host_id  BIGINT,
    created_at      TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at      TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP,
    FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE SET NULL,
    FOREIGN KEY (parent_id) REFERENCES monitors(id) ON DELETE SET NULL,
    FOREIGN KEY (proxy_id) REFERENCES proxies(id) ON DELETE SET NULL,
    FOREIGN KEY (docker_host_id) REFERENCES docker_hosts(id) ON DELETE SET NULL,
    INDEX idx_monitors_active (active),
    INDEX idx_monitors_type (type),
    INDEX idx_monitors_user (user_id)
);

-- heartbeats (PARTITIONED by RANGE on time, monthly)
CREATE TABLE heartbeats (
    id          BIGINT NOT NULL AUTO_INCREMENT,
    monitor_id  BIGINT NOT NULL,
    status      TINYINT NOT NULL,            -- 0=DOWN, 1=UP, 2=PENDING, 3=MAINTENANCE
    time        TIMESTAMP NOT NULL,
    msg         TEXT,
    ping        INT,                         -- latency ms
    duration    INT NOT NULL DEFAULT 0,
    important   BOOLEAN NOT NULL DEFAULT FALSE,
    down_count  INT NOT NULL DEFAULT 0,
    PRIMARY KEY (id, time),
    FOREIGN KEY (monitor_id) REFERENCES monitors(id) ON DELETE CASCADE,
    INDEX idx_hb_monitor_time (monitor_id, time DESC)
) PARTITION BY RANGE (UNIX_TIMESTAMP(time)) (
    PARTITION p202606 VALUES LESS THAN (UNIX_TIMESTAMP('2026-07-01 00:00:00')),
    PARTITION p202607 VALUES LESS THAN (UNIX_TIMESTAMP('2026-08-01 00:00:00')),
    PARTITION p202608 VALUES LESS THAN (UNIX_TIMESTAMP('2026-09-01 00:00:00')),
    PARTITION p202609 VALUES LESS THAN (UNIX_TIMESTAMP('2026-10-01 00:00:00')),
    PARTITION p202610 VALUES LESS THAN (UNIX_TIMESTAMP('2026-11-01 00:00:00')),
    PARTITION p202611 VALUES LESS THAN (UNIX_TIMESTAMP('2026-12-01 00:00:00')),
    PARTITION p202612 VALUES LESS THAN (UNIX_TIMESTAMP('2027-01-01 00:00:00')),
    PARTITION pmax    VALUES LESS THAN MAXVALUE
);

-- latest auxiliary state, not heartbeat history (migration 029)
CREATE TABLE monitor_conditions (
    monitor_id           BIGINT NOT NULL,
    kind                 VARCHAR(32) NOT NULL,
    state                VARCHAR(16) NOT NULL,
    used_value           DOUBLE,
    limit_value          DOUBLE,
    percent_value        DOUBLE,
    threshold_value      DOUBLE,
    unit                 VARCHAR(24) NOT NULL DEFAULT '',
    resource             VARCHAR(32) NOT NULL DEFAULT '',
    scope                VARCHAR(32) NOT NULL DEFAULT '',
    source               VARCHAR(160) NOT NULL DEFAULT '',
    message              TEXT NOT NULL,
    observed_at          DATETIME(6) NOT NULL,
    stale_after          DATETIME(6) NOT NULL,
    last_success_at      DATETIME(6),
    consecutive_state    VARCHAR(16) NOT NULL DEFAULT '',
    consecutive_count    INT NOT NULL DEFAULT 0,
    last_notified_state  VARCHAR(16) NOT NULL DEFAULT '',
    last_notified_at     DATETIME(6),
    PRIMARY KEY (monitor_id, kind),
    FOREIGN KEY (monitor_id) REFERENCES monitors(id) ON DELETE CASCADE,
    INDEX idx_monitor_conditions_state (state, stale_after)
);

-- Aggregate rollup tables (same structure for 1m, 1h, 1d)
CREATE TABLE heartbeat_1m (
    id              BIGINT AUTO_INCREMENT PRIMARY KEY,
    monitor_id      BIGINT NOT NULL,
    bucket          TIMESTAMP NOT NULL,      -- truncated to minute
    up_count        INT NOT NULL DEFAULT 0,
    down_count      INT NOT NULL DEFAULT 0,
    pending_count   INT NOT NULL DEFAULT 0,
    maint_count     INT NOT NULL DEFAULT 0,
    avg_ping        DOUBLE,
    min_ping        INT,
    max_ping        INT,
    total_checks    INT NOT NULL DEFAULT 0,
    UNIQUE KEY uq_monitor_bucket (monitor_id, bucket),
    INDEX idx_1m_monitor_bucket (monitor_id, bucket DESC)
);

-- heartbeat_1h and heartbeat_1d follow the same pattern
-- (bucket truncated to hour / day respectively; heartbeat_1d uses DATE column)

-- reusable message layouts (migration 027)
CREATE TABLE notification_templates (
    id             BIGINT AUTO_INCREMENT PRIMARY KEY,
    user_id        BIGINT,
    name           VARCHAR(255) NOT NULL,
    provider       VARCHAR(50) NOT NULL,
    title_template VARCHAR(1000) NOT NULL DEFAULT '',
    body_template  TEXT NOT NULL,
    created_at     TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at     TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP,
    FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE SET NULL
);

-- notifications (per-provider config in JSON)
CREATE TABLE notifications (
    id          BIGINT AUTO_INCREMENT PRIMARY KEY,
    user_id     BIGINT,
    name        VARCHAR(255) NOT NULL,
    type        VARCHAR(50) NOT NULL,        -- telegram, discord, slack, ...
    active           BOOLEAN NOT NULL DEFAULT TRUE,
    is_default       BOOLEAN NOT NULL DEFAULT FALSE,
    include_ack_url  BOOLEAN NOT NULL DEFAULT FALSE,
    template_id      BIGINT,
    config           JSON NOT NULL,               -- per-provider config
    created_at  TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at  TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP,
    FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE SET NULL,
    FOREIGN KEY (template_id) REFERENCES notification_templates(id) ON DELETE SET NULL,
    INDEX idx_notif_user (user_id),
    INDEX idx_notif_type (type)
);

-- monitor_notification (many-to-many)
CREATE TABLE monitor_notification (
    id              BIGINT AUTO_INCREMENT PRIMARY KEY,
    monitor_id      BIGINT NOT NULL,
    notification_id BIGINT NOT NULL,
    include_target  BOOLEAN NOT NULL DEFAULT TRUE,  -- per-link: monitor A may include target, monitor B not
    UNIQUE KEY uq_pair (monitor_id, notification_id),
    FOREIGN KEY (monitor_id) REFERENCES monitors(id) ON DELETE CASCADE,
    FOREIGN KEY (notification_id) REFERENCES notifications(id) ON DELETE CASCADE
);

-- status_pages
CREATE TABLE status_pages (
    id                  BIGINT AUTO_INCREMENT PRIMARY KEY,
    slug                VARCHAR(255) NOT NULL UNIQUE,
    title               VARCHAR(255) NOT NULL,
    description         TEXT,
    icon                VARCHAR(255),
    theme               VARCHAR(30) NOT NULL DEFAULT 'light',
    published           BOOLEAN NOT NULL DEFAULT TRUE,
    custom_domain       VARCHAR(255),
    password_hash       VARCHAR(255),
    footer_text         TEXT,
    custom_css          TEXT,
    dashboard_style     VARCHAR(30) NOT NULL DEFAULT 'full',
    show_tags           BOOLEAN NOT NULL DEFAULT FALSE,
    auto_resolve_incidents BOOLEAN NOT NULL DEFAULT FALSE,
    sla_target          DECIMAL(6,3),
    created_at          TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at          TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP,
    INDEX idx_sp_domain (custom_domain)
);

-- status_page_cnames (custom domain aliases)
CREATE TABLE status_page_cnames (
    id              BIGINT AUTO_INCREMENT PRIMARY KEY,
    status_page_id  BIGINT NOT NULL,
    domain          VARCHAR(255) NOT NULL UNIQUE,
    FOREIGN KEY (status_page_id) REFERENCES status_pages(id) ON DELETE CASCADE
);

-- status_page_monitors
CREATE TABLE status_page_monitors (
    id              BIGINT AUTO_INCREMENT PRIMARY KEY,
    status_page_id  BIGINT NOT NULL,
    monitor_id      BIGINT NOT NULL,
    display_order   INT NOT NULL DEFAULT 1000,
    UNIQUE KEY uq_pair (status_page_id, monitor_id),
    FOREIGN KEY (status_page_id) REFERENCES status_pages(id) ON DELETE CASCADE,
    FOREIGN KEY (monitor_id) REFERENCES monitors(id) ON DELETE CASCADE
);

-- tags
CREATE TABLE tags (
    id      BIGINT AUTO_INCREMENT PRIMARY KEY,
    name    VARCHAR(255) NOT NULL UNIQUE,
    color   VARCHAR(7) NOT NULL DEFAULT '#666666'
);

-- monitor_tags
CREATE TABLE monitor_tags (
    id          BIGINT AUTO_INCREMENT PRIMARY KEY,
    monitor_id  BIGINT NOT NULL,
    tag_id      BIGINT NOT NULL,
    value       TEXT,
    UNIQUE KEY uq_pair (monitor_id, tag_id),
    FOREIGN KEY (monitor_id) REFERENCES monitors(id) ON DELETE CASCADE,
    FOREIGN KEY (tag_id) REFERENCES tags(id) ON DELETE CASCADE
);

-- proxies
CREATE TABLE proxies (
    id          BIGINT AUTO_INCREMENT PRIMARY KEY,
    user_id     BIGINT NOT NULL,
    protocol    VARCHAR(10) NOT NULL,        -- http, https, socks5
    host        VARCHAR(255) NOT NULL,
    port        INT NOT NULL,
    auth        BOOLEAN NOT NULL DEFAULT FALSE,
    username    VARCHAR(255),
    password    VARCHAR(255),                -- encrypted at app layer
    active      BOOLEAN NOT NULL DEFAULT TRUE,
    is_default  BOOLEAN NOT NULL DEFAULT FALSE,
    FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE
);

-- maintenance_windows
CREATE TABLE maintenance_windows (
    id          BIGINT AUTO_INCREMENT PRIMARY KEY,
    user_id     BIGINT,
    title       VARCHAR(255) NOT NULL,
    description TEXT NOT NULL,
    active      BOOLEAN NOT NULL DEFAULT TRUE,
    strategy    VARCHAR(50) NOT NULL DEFAULT 'single',  -- single, cron
    start_date  TIMESTAMP,
    end_date    TIMESTAMP,
    cron_expr   VARCHAR(100),
    duration    INT,                         -- minutes (for cron strategy)
    FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE SET NULL
);

-- maintenance_window_monitors
CREATE TABLE maintenance_window_monitors (
    id                  BIGINT AUTO_INCREMENT PRIMARY KEY,
    maintenance_window_id BIGINT NOT NULL,
    monitor_id          BIGINT NOT NULL,
    UNIQUE KEY uq_pair (maintenance_window_id, monitor_id),
    FOREIGN KEY (maintenance_window_id) REFERENCES maintenance_windows(id) ON DELETE CASCADE,
    FOREIGN KEY (monitor_id) REFERENCES monitors(id) ON DELETE CASCADE
);

-- api_keys
CREATE TABLE api_keys (
    id          BIGINT AUTO_INCREMENT PRIMARY KEY,
    user_id     BIGINT NOT NULL,
    name        VARCHAR(255) NOT NULL,
    key_hash    VARCHAR(255) NOT NULL UNIQUE,  -- SHA-256 of actual key
    active      BOOLEAN NOT NULL DEFAULT TRUE,
    expires_at  TIMESTAMP,
    scopes      JSON NOT NULL DEFAULT '["read"]',
    last_used_at TIMESTAMP,
    FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE
);

-- incidents
CREATE TABLE incidents (
    id              BIGINT AUTO_INCREMENT PRIMARY KEY,
    status_page_id  BIGINT NOT NULL,
    title           VARCHAR(255) NOT NULL,
    content         TEXT NOT NULL,
    style           VARCHAR(30) NOT NULL DEFAULT 'warning',
    pinned          BOOLEAN NOT NULL DEFAULT TRUE,
    active          BOOLEAN NOT NULL DEFAULT TRUE,
    created_at      TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    FOREIGN KEY (status_page_id) REFERENCES status_pages(id) ON DELETE CASCADE
);

-- docker_hosts
CREATE TABLE docker_hosts (
    id              BIGINT AUTO_INCREMENT PRIMARY KEY,
    user_id         BIGINT NOT NULL,
    name            VARCHAR(255) NOT NULL,
    docker_daemon   VARCHAR(255) NOT NULL,
    docker_type     VARCHAR(50) NOT NULL DEFAULT 'socket',
    FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE
);

-- tls_info (cached TLS cert info per monitor)
CREATE TABLE tls_info (
    id          BIGINT AUTO_INCREMENT PRIMARY KEY,
    monitor_id  BIGINT NOT NULL UNIQUE,
    info_json   JSON NOT NULL,
    checked_at  TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    FOREIGN KEY (monitor_id) REFERENCES monitors(id) ON DELETE CASCADE
);

-- settings (key-value app config)
CREATE TABLE settings (
    id      BIGINT AUTO_INCREMENT PRIMARY KEY,
    key     VARCHAR(200) NOT NULL UNIQUE,
    value   JSON NOT NULL
);

-- notification_sent_history (rate limiting / dedup)
CREATE TABLE notification_sent_history (
    id              BIGINT AUTO_INCREMENT PRIMARY KEY,
    notification_id BIGINT NOT NULL,
    monitor_id      BIGINT NOT NULL,
    last_sent_at    TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    UNIQUE KEY uq_pair (notification_id, monitor_id),
    FOREIGN KEY (notification_id) REFERENCES notifications(id) ON DELETE CASCADE,
    FOREIGN KEY (monitor_id) REFERENCES monitors(id) ON DELETE CASCADE
);
```

### Partition Management

Partition `pYYYYMM` holds the checks of that month. The last partition, `pmax`, has
no upper bound and takes every later check. So a missing month never loses a check,
but `pmax` then grows and is read for every query on recent data.

Migration 001 creates the months up to `p202706` and `pmax`. Later months are split
off from `pmax`; `ADD PARTITION` is refused while it exists:

```sql
ALTER TABLE heartbeats REORGANIZE PARTITION pmax INTO (
    PARTITION p202707 VALUES LESS THAN (UNIX_TIMESTAMP('2027-08-01 00:00:00')),
    PARTITION pmax VALUES LESS THAN MAXVALUE
);
-- And drops partitions older than retention period:
ALTER TABLE heartbeats DROP PARTITION p202606;
```

The Helm CronJob `cronJobs.partition` (off by default) does this every month with
`charts/uptime-phoenix/files/partition-manage.sh`, three months ahead. Outside
Kubernetes run `scripts/ops/partition-manage.sh`. It adds all missing months at once,
so it can start late. Checks that are already in `pmax` are then copied to the
partition of their month, which blocks writes to the table until it is done.

### Common Queries

```sql
-- Latest heartbeat per monitor (for dashboard)
SELECT m.*, h.status, h.time, h.ping
FROM monitors m
LEFT JOIN heartbeats h ON h.monitor_id = m.id
  AND h.id = (
    SELECT id FROM heartbeats
    WHERE monitor_id = m.id
    ORDER BY time DESC LIMIT 1
  )
WHERE m.active = TRUE;

-- 24h chart data (from 1m rollup)
SELECT bucket, up_count, down_count, avg_ping
FROM heartbeat_1m
WHERE monitor_id = ? AND bucket >= NOW() - INTERVAL 24 HOUR
ORDER BY bucket ASC;

-- 30d uptime percentage (from 1h rollup)
SELECT
  SUM(up_count) / NULLIF(SUM(total_checks) - SUM(maint_count), 0) * 100 AS uptime_pct
FROM heartbeat_1h
WHERE monitor_id = ? AND bucket >= NOW() - INTERVAL 30 DAY;
```

---

## 7. Monitor Types (Checker Adapters)

Each monitor type is a single file implementing `ports.Checker`. The registry auto-discovers them.

### Checker Registry

```go
// internal/adapters/checker/registry.go
package checker

import "github.com/fiztoz/uptime-phoenix/internal/core/ports"

var registry = map[string]ports.Checker{}

func Register(c ports.Checker) { registry[c.Type()] = c }
func Get(t string) (ports.Checker, bool) { c, ok := registry[t]; return c, ok }

func init() {
    Register(HTTPChecker{})
    Register(TCPChecker{})
    Register(PingChecker{})
    Register(DNSChecker{})
    Register(WebSocketChecker{})
    Register(PushChecker{})
    Register(DockerChecker{})
    Register(MQTTChecker{})
    Register(RabbitMQChecker{})
    Register(GRPCChecker{})
    Register(SNMPChecker{})
    Register(DatabaseChecker{})
    Register(S3Checker{})
}
```

### Monitor Types Summary

| Type | Library | Key Config Fields | Gotchas |
|---|---|---|---|
| `http` | `net/http` + `tidwall/gjson` | `url`, `method`, `headers`, `body`, `keyword`, `json_query`, `json_query_syntax`, `json_operator`, `expected_value`, `accepted_statuscodes`, `follow_redirects`, `treat_cross_host_redirect_as_down` | A redirect that leaves the monitored host is named in the check message, host only (`www.` is ignored; admin-owned monitors on the hub get the host name, others only that it differs). See `docs/guides/http-monitors-behind-a-waf.md`. Query syntax: native `gjson` (default) or the directly translatable JSONPath subset (`$`, child names, array indexes, `[*]`). JSON operators: `exists`, `has_value`, `not_exists`, `equals`, `not_equals`, `contains`, `not_contains`; `has_value` rejects `null`, `""`, `[]`, and `{}` but accepts `false` and `0`; set `context.WithTimeout`; extract TLS cert from `resp.TLS`. Every check opens a new connection, so the latency includes DNS, TCP and TLS; only the requests of one check share connections |
| `tcp` | `net` (stdlib) | `hostname`, `port` | `net.DialTimeout` includes DNS resolution |
| `ping` | `prometheus-community/pro-bing` | `hostname`, `count` | Linux: `sysctl net.ipv4.ping_group_range`; macOS: unprivileged works |
| `dns` | `miekg/dns` | `hostname`, `resolve_type`, `resolve_server`, `expected_value` | Set `Client.Dialer.Timeout`; ask again over TCP when the answer is truncated |
| `websocket` | `coder/websocket` | `url`, `headers` | `HandshakeTimeout` critical; no default |
| `push` | `net/http` (inbound) | `push_token` (generated) | HMAC signature verification on `X-Signature` header. Passive: each push is recorded by `/api/push/:token`; the scheduler records nothing while the latest push is younger than `interval`, and records DOWN (`push: no push received …`, retries apply) once it is older. A new monitor gets one interval from creation |
| `docker` | `moby/moby/client` | `docker_daemon`, `container` | Local Unix socket or remote Docker API (`tcp://host:port`); see `docs/guides/docker-remote-setup.md` |
| `mqtt` | `eclipse/paho.mqtt.golang` | `broker`, `topic`, `username`, `password`, `success_message` | `SetAutoReconnect(false)` for one-shot check; check tokens |
| `rabbitmq` | `github.com/rabbitmq/amqp091-go` | `url` (aliases: `connection_string`, `dsn`), optional `queue`, `exchange`, `exchange_type` | AMQP 0-9-1 only; opens a channel; queue/exchange checks use passive declare; use least-privilege RabbitMQ user |
| `grpc` | `google.golang.org/grpc` + `health/v1` | `url`, `service_name`, `tls` | The health request has the whole timeout, including the connection |
| `snmp` | `gosnmp/gosnmp` | `hostname`, `oid`, `version`, `community` | Pure Go, no CGO; SNMPv3 needs extra fields; an OID that the agent does not have is DOWN |
| `database` | `pgx` / `mysql` / `go-mssqldb` / `mongo-driver/v2` / `go-redis/v9` | `engine`, `connection_string` (alias `dsn`), `health_check` (`ping`\|`select_1`), `check_session_pool`, `session_pool_threshold`, `check_storage`, `storage_scope` (`database`\|`instance`), `storage_threshold`, `storage_max_gb` | Engines: postgres, mysql, mariadb, mssql, mongodb, redis. Fixed presets only — no free-form SQL. Primary connect/ping/select drives UP/DOWN. Optional capacity queries run on the same cadence as the primary probe and emit persisted `ok`/`warning`/`error` conditions and derived `stale` without changing availability. `storage_scope=instance` sums all non-template (PostgreSQL) or visible (MySQL) databases on the instance; other engines keep their existing measurement. Extra grants may be required. Setup: `docs/guides/database-monitor-setup.md`; semantics: `docs/guides/database-capacity-presentation.md`. |
| `s3` | stdlib `net/http` + in-tree SigV4 | `provider`, `endpoint`, `region`, `bucket`, `path_style`, `access_key`, `secret_key`, `session_token`, `health_check` (`head_bucket`\|`head_object`\|`get_object`), `object_key` | Health only. Bucket names may contain `-` and `_`; `_` is not a DNS label and forces path-style. No usage/quota probe (S3 API has no cheap size call). Redirects are not followed. Setup: `docs/guides/s3-monitor-setup.md`. |

### K8s extensions hook (not a monitor type)

Operators can register a same-host dashboard, a programmatic API, or both. Each extension manages its own backend credentials.

`PHOENIX_EXTENSIONS` contains the deployed id, title, path, icon and optional private gateway coordinates. Empty or unset
serves `GET /api/extensions` as `[]`. `AccessService.ExtensionLevels` returns
the visible deployed entries and their effective `view`, `read` or `write` level.
An exact grant overrides the wildcard. Admins implicitly hold `write` on all
deployed extensions. The user-permissions screen replaces the account's explicit
grants atomically, recording who changed each one. Undeployed entries stay in
the administrative list. The compatibility migration maps `can_view_extensions`
to wildcard `view`, preserving discovery for existing accounts.
`icon` is a same-origin path the plugin image serves (default `{path}/icon.svg`);
Helm cannot extract files from a container. Helm-only keys (`image`,
`secretName`, credentials) are never echoed. The chart loops `extensions[]`
into a Deployment, Service, NetworkPolicy, and an Ingress Prefix path
inserted before `/`. Default is off; Compose / single-binary / SQLite-laptop
still boot and get an empty list. The extension enforces authorization on direct Ingress traffic.

Extension `path` values are clean same-origin paths without query strings,
fragments, backslashes, or parent traversal. Both Helm validation and the
runtime catalog parser reject unsafe forms before they can reach a redirect.

The admin UI iframes `GET /api/extensions/:id/frame` after authentication and a
per-extension view check; the endpoint redirects only to `{path}` and never includes an
extension credential. The retired Helm `uiToken` field is rejected because a
durable shared secret in a browser-visible URL remains usable after Phoenix
access is revoked. Private extension paths must enforce their own user-aware
authentication and authorization. Operators can enable a one-use, 60-second launch ticket for a compatible receiver.
The [dashboard launch reference](reference/extension-launch-tickets.md) describes the HTTPS exchange, grant checks, receiver keys and five-minute dashboard session.

For an entry with `api.enabled`, Phoenix exposes its versioned REST API and optional MCP endpoint at `/api/extensions/:id/call/*`. The gateway combines the live owner grant with the API key's extension scope. REST mutations require write access. A registered MCP endpoint accepts POST with a read identity because the receiver authorizes each tool. The scoped Phoenix session cookie works on GET and HEAD. Other methods require a header credential.

The gateway opens a direct connection to the chart-selected Kubernetes Service and signs a new HS256 identity for that extension and user on each request. Only versioned API paths and the configured MCP endpoint are eligible. The gateway strips incoming credentials and upstream cookies, enforces body limits and timeouts, streams JSON and SSE responses, and logs the principal, method, route, status and elapsed time. With Redis configured, replicas share the per-user, per-extension budgets. The public catalog publishes `api` and the same-origin `mcp` endpoint. The signing secret stays in the registered extension and Phoenix API pods.

### Example: HTTP Checker

```go
// internal/adapters/checker/http.go
package checker

import (
    "context"
    "fmt"
    "io"
    "net/http"
    "strings"
    "time"
    "github.com/tidwall/gjson"
    "github.com/fiztoz/uptime-phoenix/internal/core/domain"
    "github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

type HTTPChecker struct{}

func (HTTPChecker) Type() string { return "http" }

func (HTTPChecker) Validate(c map[string]any) error {
    if c["url"] == nil || c["url"] == "" {
        return fmt.Errorf("url is required")
    }
    return nil
}

func (HTTPChecker) Check(ctx context.Context, c map[string]any) (ports.CheckResult, error) {
    url := c["url"].(string)
    method := "GET"
    if m, ok := c["method"].(string); ok && m != "" { method = m }

    timeout := time.Duration(c["timeout"].(float64)) * time.Second
    ctx, cancel := context.WithTimeout(ctx, timeout)
    defer cancel()

    req, err := http.NewRequestWithContext(ctx, method, url, nil)
    if err != nil {
        return ports.CheckResult{Status: domain.StatusDown, Message: err.Error()}, nil
    }

    // Apply headers, auth, body from config...

    start := time.Now()
    resp, err := http.DefaultClient.Do(req)
    latency := time.Since(start).Milliseconds()

    if err != nil {
        return ports.CheckResult{Status: domain.StatusDown, LatencyMs: latency, Message: err.Error()}, nil
    }
    defer resp.Body.Close()

    body, _ := io.ReadAll(resp.Body)

    // 1. Status code assertion
    if !isAcceptedStatus(resp.StatusCode, c["accepted_statuscodes"]) {
        return ports.CheckResult{Status: domain.StatusDown, LatencyMs: latency,
            Message: fmt.Sprintf("unexpected status %d", resp.StatusCode)}, nil
    }

    // 2. Keyword assertion
    if kw, ok := c["keyword"].(string); ok && kw != "" {
        if !strings.Contains(string(body), kw) {
            return ports.CheckResult{Status: domain.StatusDown, LatencyMs: latency,
                Message: "keyword not found"}, nil
        }
    }

    // 3. JSON query assertion
    if jq, ok := c["json_query"].(string); ok && jq != "" {
        result := gjson.Get(string(body), jq)
        if !result.Exists() {
            return ports.CheckResult{Status: domain.StatusDown, LatencyMs: latency,
                Message: "json query path not found"}, nil
        }
    }

    // 4. TLS cert info extraction
    metadata := map[string]string{}
    if resp.TLS != nil && len(resp.TLS.PeerCertificates) > 0 {
        cert := resp.TLS.PeerCertificates[0]
        daysLeft := int(time.Until(cert.NotAfter).Hours() / 24)
        metadata["tls_days_remaining"] = fmt.Sprintf("%d", daysLeft)
        metadata["tls_issuer"] = cert.Issuer.CommonName
    }

    return ports.CheckResult{Status: domain.StatusUp, LatencyMs: latency,
        Message: "OK", Metadata: metadata}, nil
}
```

---

## 8. Notification Providers (Sender Adapters)

Each notification provider is a single file implementing `ports.NotificationSender`.

### Registry

```go
// internal/adapters/notifier/registry.go
package notifier

import "github.com/fiztoz/uptime-phoenix/internal/core/ports"

var registry = map[string]ports.NotificationSender{}

func Register(s ports.NotificationSender) { registry[s.Type()] = s }
func Get(t string) (ports.NotificationSender, bool) { s, ok := registry[t]; return s, ok }

func init() {
    Register(TelegramSender{})
    Register(DiscordSender{})
    Register(SlackSender{})
    Register(SMTPSender{})
    Register(WebhookSender{})
    Register(TeamsSender{})
    Register(MattermostSender{})
    Register(GotifySender{})
    Register(BarkSender{})
    Register(FeishuSender{})
    Register(LineSender{})
}
```

Actual registration is driven by per-file `init()` + `registry.go` (same one-file plugin convention as checkers). Do **not** reintroduce ntfy/Pushover/PagerDuty/OpsGenie without explicit approval — they are not in the tree.

### Reusable Message Templates

Discord, SMTP, Webhook, and LINE can select an install-wide reusable message
template. `notifications.template_id` is nullable and uses `ON DELETE SET NULL`,
so deleting a template restores the provider's built-in layout instead of
breaking delivery. The provider on a template is immutable after creation, and
`NotificationService` rejects cross-provider assignments.

Templates use Uptime Phoenix placeholders such as `{{ monitor.name }}`, `{{ status }}`,
`{{ message }}`, `{{ check_output }}`, `{{ timestamp }}`, and `{{ ack_url }}`.
Generic `alert.*` placeholders resolve against either a monitor or a group;
explicit `monitor.*` and `group.*` placeholders expose scope-specific metadata.
`{{ status.emoji }}`, `{{ started_at.unix }}`, and `{{ timestamp.unix }}` support
Discord-native titles and `<t:UNIX:F>` / `<t:UNIX:R>` timestamp markup.
Webhook layouts may prefix any variable with `json.` (for example
`{{ json.message }}`) to emit a JSON-encoded value. The renderer rejects unknown
or malformed placeholders before persistence. `NotificationService` resolves
the selected template per delivery and passes it through `AlertContext`; only
the four supported sender adapters render it. Notifications with no template
retain their existing provider-specific output exactly.

Optional lifecycle variables fail empty rather than inventing values. Monitor
status alerts take `started_at` and `duration` from the persisted alert row, so
DOWN resends and recovery messages retain the original outage start; monitor
`tags` are resolved through `TagService`. Groups have no persisted outage
lifecycle or tags, so their lifecycle/tag variables are empty. `ack_url` is
present only for monitor DOWN alerts when `PUBLIC_URL` is configured and the
channel has `include_ack_url` enabled (off by default). Discord renders it as a
Link button; other providers append `Acknowledge: …` to the message. Group
alerts, recovery alerts, and channels with the toggle off leave it empty.
Every acknowledgement capability expires 24 hours after issuance, independent
of the outage lifetime. A later escalation step that carries an acknowledgement
link atomically rotates the token and starts a fresh 24-hour window, and so does a
reminder that is sent after the link has expired; unknown,
replaced, expired, and resolved tokens all return the same not-found response.
The monitor target shown in sender layouts and `{{ monitor.target }}` is gated
by the per-link `include_target` flag on `monitor_notification` (on by default).
Two monitors sharing one channel can therefore differ: setting the link flag off
blanks `MonitorTarget` at dispatch, so no provider or template leaks the
URL/host for that monitor — and Discord's field renderer drops the empty Target
embed field.
Discord webhooks also accept extra Link buttons (`label` + `url` templates) on
the channel or on a reusable Discord template. Plain rendering emits an empty string for an
unknown optional value, while the corresponding `json.*` timestamp emits null.

Discord templates additionally persist a structured embed configuration in the
`notification_templates.config` JSON column (migration `028`). Operators can
customize the title link, footer, timestamp, status-specific colors, and up to
25 ordered fields. Field names and values are templates; a field whose rendered
name or value is empty is omitted, allowing monitor-only fields such as Target
and group-only fields such as Condition to coexist in one reusable layout.
Rendered payloads enforce Discord's per-field and 6,000-character aggregate
limits before sending.

SMTP templates use the same provider-specific `config` column without another
schema migration. A missing SMTP config means `plain`, preserving templates
created before HTML email support. HTML mode stores an additional
`html_body_template` while `body_template` remains the required plain-text
fallback. The SMTP adapter renders variables context-safely, sends both bodies
as `multipart/alternative`, and keeps the existing CR/LF stripping and length
limit on the subject. The admin composer previews the result inside a sandboxed
email frame; its content-security policy blocks scripts, forms, navigation, and
remote resources so previewing operator-authored markup cannot execute it in
Uptime Phoenix or leak the operator's address to tracking pixels.

### Severity Mapping

Shared formatting lives in `alert_format.go`. Providers map Uptime Phoenix status onto channel-native fields (examples below; see each `*_test.go` for exact payloads).

| Uptime Phoenix Status | Telegram / text | Discord embed | Slack | Webhook JSON | Teams / Mattermost / Gotify / Bark / Feishu / Line |
|---|---|---|---|---|---|
| UP (resolve) | normal text | color `0x00FF00` | `:white_check_mark:` | `severity: "UP"` | channel-specific success styling |
| DOWN (alert) | ⚠️ in text | color `0xFF0000` | `:x:` + `danger` | `severity: "DOWN"` | channel-specific alert styling |
| PENDING | normal | color `0xFFA500` | `:warning:` | `severity: "PENDING"` | warning styling where supported |
| MAINTENANCE | quiet | color `0x808080` | `:tools:` | `severity: "MAINTENANCE"` | muted / suppressed styling |

### Shared Rate-Limit Middleware

```go
// internal/adapters/notifier/ratelimit.go
package notifier

import (
    "net/http"
    "strconv"
    "time"
)

type RateLimitInfo struct {
    RateLimited bool
    RetryAfter  time.Duration
}

func extractRateLimit(resp *http.Response) RateLimitInfo {
    info := RateLimitInfo{}
    if resp.StatusCode == 429 {
        info.RateLimited = true
        if ra := resp.Header.Get("Retry-After"); ra != "" {
            if secs, err := strconv.Atoi(ra); err == nil {
                info.RetryAfter = time.Duration(secs) * time.Second
            }
        }
    }
    return info
}
```

### Example: Telegram Sender

```go
// internal/adapters/notifier/telegram.go
package notifier

import (
    "bytes"
    "context"
    "encoding/json"
    "fmt"
    "net/http"
    "github.com/fiztoz/uptime-phoenix/internal/core/domain"
    "github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

type TelegramSender struct{}

func (TelegramSender) Type() string { return "telegram" }

func (TelegramSender) Validate(c map[string]any) error {
    if c["bot_token"] == nil || c["chat_id"] == nil {
        return fmt.Errorf("bot_token and chat_id are required")
    }
    return nil
}

func (TelegramSender) Send(ctx context.Context, c map[string]any, a domain.AlertContext) error {
    botToken := c["bot_token"].(string)
    chatID := c["chat_id"].(string)

    emoji := "✅"
    if a.Status == domain.StatusDown { emoji = "🔴" }
    if a.Status == domain.StatusMaintenance { emoji = "🔧" }

    // No parse_mode: Telegram refuses a message with a single _ or * in a name.
    // The sender marks its bold parts with "entities" instead.
    text := fmt.Sprintf("%s %s is %s\n%s", emoji, a.MonitorName, a.Status, a.Message)

    body, _ := json.Marshal(map[string]any{
        "chat_id": chatID,
        "text":    text,
    })

    url := fmt.Sprintf("https://api.telegram.org/bot%s/sendMessage", botToken)
    req, _ := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(body))
    req.Header.Set("Content-Type", "application/json")

    resp, err := http.DefaultClient.Do(req)
    if err != nil { return err }
    defer resp.Body.Close()

    if rl := extractRateLimit(resp); rl.RateLimited {
        time.Sleep(rl.RetryAfter)
        // retry once...
    }

    if resp.StatusCode != 200 {
        return fmt.Errorf("telegram: unexpected status %d", resp.StatusCode)
    }
    return nil
}
```

---

## 9. Real-time Layer (WebSocket + EventBus)

### EventBus (Port + Adapters)

```go
// internal/adapters/eventbus/memory.go (Phase 1 default)
package eventbus

import "github.com/fiztoz/uptime-phoenix/internal/core/ports"

type MemoryBus struct {
    subscribers map[string][]chan ports.Event
}

func NewMemoryBus() *MemoryBus {
    return &MemoryBus{subscribers: make(map[string][]chan ports.Event)}
}

func (b *MemoryBus) Publish(ctx context.Context, event ports.Event) error {
    for _, ch := range b.subscribers[event.Type] {
        select {
        case ch <- event:
        default: // drop if subscriber is slow
        }
    }
    return nil
}

func (b *MemoryBus) Subscribe(eventType string) <-chan ports.Event {
    ch := make(chan ports.Event, 100)
    b.subscribers[eventType] = append(b.subscribers[eventType], ch)
    return ch
}
```

```go
// internal/adapters/eventbus/redis.go (Phase 2 opt-in)
// Uses go-redis/v9 PubSub; selected when REDIS_URL env is set
```

### WebSocket Hub

```go
// internal/adapters/ws/hub.go
package ws

import (
    "context"
    "sync"
    "github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

type Hub struct {
    mu      sync.RWMutex
    clients map[*Client]bool
    bus     ports.EventBus
}

func NewHub(bus ports.EventBus) *Hub {
    h := &Hub{
        clients: make(map[*Client]bool),
        bus:     bus,
    }
    go h.listen()  // subscribe to EventBus, fan-out to clients
    return h
}

func (h *Hub) listen() {
    // Subscribe to all event types
    heartbeatCh := h.bus.Subscribe("heartbeat")
    statusCh := h.bus.Subscribe("status.change")
    monitorCh := h.bus.Subscribe("monitor.update")

    for {
        select {
        case ev := <-heartbeatCh:
            h.broadcast(ev)
        case ev := <-statusCh:
            h.broadcast(ev)
        case ev := <-monitorCh:
            h.broadcast(ev)
        }
    }
}

func (h *Hub) broadcast(event ports.Event) {
    h.mu.RLock()
    defer h.mu.RUnlock()
    for client := range h.clients {
        client.send(event)
    }
}
```

### Event Types

| Event | Payload | Trigger |
|---|---|---|
| `heartbeat` | `{monitor_id, status, time, ping, msg}` | Every monitor check completes |
| `status.change` | `{monitor_id, old_status, new_status, duration}` | Monitor transitions UP↔DOWN |
| `condition.update` | `{monitor_id, kind, state, used, limit, percent, threshold, unit, resource, scope, source, message, observed_at, stale_after}` | Latest auxiliary condition is persisted or its notification cursor changes |
| `condition.delete` | `{monitor_id, kind}` | A capacity check is disabled and live clients must remove its latest condition |
| `monitor.update` | `{monitor}` | Monitor config changed via CRUD |
| `monitor.list` | `{monitors: [...]}` | Initial rehydration on WS connect |
| `incident.create` | `{incident}` | New incident on status page |
| `incident.resolve` | `{id}` | Incident resolved |

### Client Connection Lifecycle

1. Client sends its normal Bearer session to `POST /api/auth/ws-session`; the
   server returns a 60-second, HttpOnly, SameSite cookie scoped to `/ws` and
   marked Secure under HTTPS
2. Client opens `wss://host/ws` without URL credentials; the server reads the
   scoped cookie and validates its JWT through the normal session verifier
3. Server starts read/write pumps, creates `Client`, and adds it to `Hub`
4. Server emits `monitor.list` with full state for rehydration. This frame waits
   for a send-buffer slot (it is not drop-on-full). The dashboard also hydrates
   from `GET /api/monitors` so first paint does not depend on that single frame.
5. Client subscribes to events; Svelte 5 runes update the DOM
6. On disconnect: client removed from Hub; reconnection obtains a fresh scoped
   cookie before retrying

---

## 10. Frontend Architecture (Svelte 5)

### Route Groups

```
src/routes/
├── (admin)/               # SPA mode — ssr=false, csr=true
│   ├── +layout.ts         # export const ssr = false;
│   ├── dashboard/
│   ├── monitors/
│   ├── settings/
│   └── incidents/
├── (public)/              # SSG mode — prerender=true
│   ├── [domain]/
│   │   └── +page.ts       # export const prerender = true;
│   └── [domain]/history/
└── api/
    └── ws/                # WebSocket upgrade (if using SvelteKit server)
```

### Runes-based WebSocket Store

```typescript
// web/src/lib/stores/ws.svelte.ts

type WsStatus = 'connecting' | 'connected' | 'disconnected' | 'reconnecting';

type WsEvent = {
  type: string;
  payload: any;
};

function createWsStore(url: string) {
  let status = $state<WsStatus>('disconnected');
  let monitors = $state<Monitor[]>([]);
  let heartbeats = $state<Map<number, Heartbeat>>(new Map());
  let reconnectAttempt = $state(0);

  let isConnected = $derived(status === 'connected');

  let ws: WebSocket | null = null;
  let reconnectTimer: ReturnType<typeof setTimeout> | null = null;

  function connect() {
    status = 'connecting';
    ws = new WebSocket(url);

    ws.onopen = () => {
      status = 'connected';
      reconnectAttempt = 0;
    };

    ws.onmessage = (e) => {
      const event: WsEvent = JSON.parse(e.data);
      handleEvent(event);
    };

    ws.onclose = (e) => {
      status = 'disconnected';
      if (e.code !== 1000) scheduleReconnect();
    };
  }

  function scheduleReconnect() {
    status = 'reconnecting';
    const delay = Math.min(1000 * 2 ** reconnectAttempt, 30_000);
    reconnectTimer = setTimeout(() => {
      reconnectAttempt++;
      connect();
    }, delay);
  }

  function handleEvent(event: WsEvent) {
    switch (event.type) {
      case 'monitor.list':
        monitors = event.payload;
        break;
      case 'heartbeat':
        heartbeats.set(event.payload.monitor_id, event.payload);
        heartbeats = new Map(heartbeats); // trigger reactivity
        break;
      case 'status.change':
        // update monitor status
        break;
    }
  }

  return {
    get status() { return status; },
    get isConnected() { return isConnected; },
    get monitors() { return monitors; },
    get heartbeats() { return heartbeats; },
    connect,
  };
}

export const realtime = createWsStore(`${location.protocol === 'https:' ? 'wss' : 'ws'}://${location.host}/ws`);
```

### Component Example: Dashboard

```svelte
<!-- web/src/routes/(admin)/dashboard/+page.svelte -->
<script lang="ts">
  import { realtime } from '$lib/stores/ws.svelte';
  import { onMount } from 'svelte';
  import MonitorCard from '$lib/components/MonitorCard.svelte';

  onMount(() => realtime.connect());
</script>

{#if !realtime.isConnected}
  <div class="banner disconnected">Reconnecting…</div>
{/if}

<div class="grid">
  {#each realtime.monitors as monitor (monitor.id)}
    <MonitorCard {monitor} heartbeat={realtime.heartbeats.get(monitor.id)} />
  {/each}
</div>
```

### Tech Stack

| Concern | Library | Why |
|---|---|---|
| Framework | Svelte 5 + SvelteKit | Runes = fine-grained reactivity; no VDOM |
| Build | Vite 5 | Standard |
| Adapter | `@sveltejs/adapter-node` | Prerender status pages + SPA admin in one build |
| i18n | `inlang/paraglide-js` v2 | Type-safe, tree-shakable, no runtime |
| UI primitives | `shadcn-svelte` (wraps `bits-ui`) | Owned, accessible, Tailwind-styled |
| Icons | `lucide-svelte` | Tree-shakable |
| Toasts | `svelte-sonner` | Modern, no flash |
| Forms | `sveltekit-superforms` + `zod` | Type-safe validation |
| Charts | `LayerCake` + D3 scales | Svelte-native, reactive, tiny (~8 KB) |
| CSS | Tailwind CSS v4 | Utility-first, consistent |

---

## 11. Authentication & 2FA

### Flow

1. **Login:** `POST /api/auth/login` with username + password → returns JWT
2. **2FA challenge (if enabled):** `POST /api/auth/verify-2fa` with TOTP token → returns JWT
3. **Passkey login:** `POST /api/auth/webauthn/login/{begin,finish}` → returns JWT
4. **OIDC SSO (opt-in):** `GET /api/auth/oidc/login` → IdP → `GET /api/auth/oidc/callback`
   → redirect to SPA with session JWT in the URL fragment. Identities are keyed by
   immutable `(issuer, subject)` (migration `019`). Group claims map onto existing
   `is_admin`, capability flags (including `can_view_all_monitors` via
   `OIDC_CAP_VIEW_ALL_MONITORS_GROUPS`), and scoped grants via env
   `OIDC_GRANT_MAP` — see service tests under
   `internal/core/services/auth_oidc*_test.go` (local agent contracts:
   `docs/local/F5-S13-OIDC-CONTRACTS.md`, gitignored).
   Local password + TOTP/passkey remain available for break-glass when OIDC is on.
   A later admin UI for Keycloak/OIDC **group** grants (DB-persisted, DB-first
   over env unless an init/env flag says otherwise) is queued after v0.5 / v0.6
   — see `docs/ROADMAP.md` Backlog. Do not implement before then.
5. **JWT verification:** Protected HTTP middleware and WebSocket admission call
   `AuthService.VerifyToken`, which verifies the JWT and loads its current user.
   Missing or inactive accounts are rejected even if the token has not expired;
   principal-storage failures fail closed. Session tokens and pending 2FA tickets also
   carry a keyed digest of the password hash they were issued under, so setting a new
   password ends them on the next request; tokens without it, issued by older versions,
   end when the account row next changes. WebSocket sessions retain the signed
   expiry and close at that deadline. They also revalidate periodically and when
   `access.invalidate` reports a user change, so deactivation, deletion or a new password closes
   an already-open connection while ordinary grant changes refresh its snapshot.
6. **API keys:** `GET /metrics` and external API access use API keys (hashed in DB, shown once at creation).
   A request accepted with a key (active, unexpired, active owner, required scope) records
   `last_used_at`, in UTC whole seconds, at most once per `domain.APIKeyActivityInterval` (one minute).
   The middleware skips the write when the value it just read is recent; `RecordUse` re-checks the
   interval in its `UPDATE`, so replicas with skewed clocks never move it backward. A refused request
   records nothing. The write is bookkeeping: a failure is logged and the authorized request proceeds.
   Keys used before this was added show no recorded use until their next request.

### External MCP authorization

**Opt-in.** With `MCP_OAUTH_ENABLED=true`, Phoenix is an OAuth authorization
server for operator-registered MCP apps and accepts their access tokens at
`/api/mcp`. Otherwise none of it is mounted (see Enablement below). Existing OIDC login makes Phoenix a
relying party. It and passkeys establish a Phoenix browser session, not an
external application's grant. Unattended API keys remain a separate path.

`MCPOAuthPolicy` implements the initial validation rules:

- A public client is either registered by the operator or known to Phoenix.
  A registered client has one exact callback and a trusted display name. No
  dynamic registration, wildcards, client-supplied branding, query or fragment.
  Callbacks require HTTPS, except for fixed-port HTTP on `localhost`,
  `127.0.0.1` or `[::1]`.
- Known apps (`mcp_oauth_known_apps.go`) identify themselves with the URL of
  their Client ID Metadata Document, which discovery then advertises as
  supported. Phoenix ships a reviewed copy of each identity and never fetches the
  URL: no internet access is needed, a request cannot make the hub call out, and
  any other URL is refused. Their loopback callbacks may use any port, as RFC 8252
  §7.3 requires; the presented port is sealed in the handoff cookie, stored with
  the grant and matched exactly at exchange. They are allowed when no client is
  registered, or with `MCP_OAUTH_KNOWN_APPS=true`, so upgrading never widens an
  operator's list. To add one, copy its published name and callbacks and add its
  command to `web/src/lib/oauth/connect.ts`.
- The audience is the configured public origin plus `/api/mcp`, never an
  inbound Host or forwarded header. Require that exact resource at both
  authorization and exchange. The only permitted scope is `mcp:read`, even
  for administrators. No REST, extension, regional or write scopes.
- Require the code flow and S256 PKCE. Return no redirect on validation
  failure. At exchange, match the original server-stored client, callback,
  resource and challenge against both the request and current registration.
  Never persist or log a verifier. No browser JWT or API key is exchanged.

**Browser request and review.** The initial profile
requires the eight singleton fields `client_id`, `redirect_uri`, `resource`,
`scope`, `response_type`, `code_challenge`, `code_challenge_method` and
`state` (1–512 printable ASCII bytes). Reject malformed, extra or repeated
fields, even if percent-encoded. Require the configured HTTPS origin and
accept forwarded HTTPS only from an explicitly trusted direct peer. The
loopback exception for a client callback does not apply to Phoenix here.

`MCPOAuthBrowser` encrypts an unapproved request in a ten-minute Secure,
HttpOnly, SameSite=Lax host-only cookie. Replicas use a domain-separated
installation key, randomized AES-GCM and the MCP audience as associated
data. Pin the exact registration, including the trusted display name.
Redirect only to `/oauth/consent`, never to user input. The SPA must resume
only that fixed path after sign-in, not carry client parameters through login.
The same-origin, session-only review POST accepts no query or body. It
returns the subject, trusted client and grant details, plus an HMAC review
ID bound to that cookie, subject and exact session credential. A new request
replaces the cookie and invalidates a stale tab's review ID for that browser.
It also returns `expires_in`: the whole seconds left on the request (1–600),
relative so the page never trusts the browser's clock. An expired request
fails review like any other unusable one.

**Consent page (`web/src/routes/oauth/consent`).** Sign-in has exactly one
continuation: `/login?continue=oauth-consent` returns to `/oauth/consent`,
and every other login still lands on `/dashboard`. There is no return-URL
parameter. Single sign-on (SSO) through OIDC carries the continuation across
the identity provider as a ten-minute `sessionStorage` marker, never in the
URL. A session that expires on the consent page signs in again to the same
continuation. The page shows the signed-in account, client name and ID,
exact callback, resource, scope and the request's remaining time. It
re-checks the session before deciding. It locks after one click, and treats
an account change in another tab as a reason to review again, not to decide.
An expired, replaced, rejected or unclear decision is a final page with no
automatic retry. An unclear one (any 5xx or network failure) offers no retry
at all, because the decision may already have committed. A successful
decision navigates only to a `redirect_uri` that starts with the reviewed
callback followed by `?`.

**Review can repeat; it is not consent.**
`POST /api/auth/mcp-consent/decision` accepts one JSON object (at most
512 bytes) containing exactly `review_id` and `decision` (`allow` or
`deny`). Require the same HTTPS, exact Origin, single handoff cookie and
session-only middleware as review. Reopen the sealed request against current
policy and compare the session-bound review ID in constant time. Neither
the subject nor any OAuth parameters come from the JSON body.

After a successful one-use commit, expire the cookie and return only a
no-store JSON `redirect_uri` for the SPA to navigate to, never an HTTP
redirect followed by a credentialed fetch. The exact registered callback
gets the original opaque `state`, the trusted origin as `iss`, and either
a code or `error=access_denied`. Invalid decisions, replay and storage
errors return no callback. The SPA must never retry an ambiguous decision.
Do not log request queries, cookies, review IDs or authorization responses
at any layer.

`MCPOAuthCodes` starts **after** browser consent. Migration 102 (MariaDB)
or 103 (SQLite) adds `mcp_oauth_grants`. One pending row records the subject,
binding, code digest and a 60-second deadline. No token exists until an
exchange commits. The repository locks the user before its first transaction
read, checks the active owner and re-reads the binding. One conditional
update consumes the unexpired code and stores both credential digests, with
a 10-minute access lifetime and a 30-day absolute grant lifetime. All
deadlines use database UTC epoch seconds. Codes and both token types have
distinct prefixes and 32 random bytes each; only SHA-256 digests cross the
storage boundary.

A failed activation rolls back without spending the code. Presenting the
same code with the correct client, redirect, resource and PKCE proof again
revokes the issued grant, even if the first response was lost. The denial
is returned **after** that revocation commits. Incorrect proof does not
revoke a grant. Owner deletion cascades to pending and issued rows.

#### Refresh and retention limits

MariaDB 104 and SQLite 105 add a persisted refresh schedule. Each grant
can rotate three times in a burst, then once every five minutes. Successful
rotation advances the schedule from the later of its current value and DB
time. Invalid bindings never spend a slot. A rate-limited current token
remains usable after the returned retry delay. A spent token with valid
binding still revokes the grant even when its budget is exhausted. The
schedule, both digests and refresh history commit or roll back together.
This limits successful writes across replicas, **not** incoming requests:
the eventual HTTP endpoints still need admission limits.

**One-use browser decisions.** Migration 105 (MariaDB) or
106 (SQLite) adds `mcp_oauth_decisions`. After verifying the session,
explicit choice, registration and review, the caller must pass the SHA-256
digest of the original sealed request, its original issuance second and the
session subject to `MCPOAuthStore.ConsumeDecision`. Never key the decision
by user, review ID or client state. Switching accounts or reviewing again
must not create a new opportunity to approve the same request.

Both choices lock the active owner and claim the globally unique request
digest. Approval inserts the pending code in that transaction; denial
inserts no code. Check database time after waiting for locks: the request
must be at least zero and strictly less than 600 seconds old. A failed
insert or invalid deadline rolls back both writes. Return credentials only
after commit; a lost response requires a fresh request. No separate call
to `CreatePending` belongs in that browser flow.

The decision row contains only a surrogate ID, digest and expiry. It has
no cascading link to a user or grant: code cleanup, account deletion and
grant revocation must not erase a live replay guard. Before downgrading
this migration, disable the flow on every replica and let outstanding
requests expire; dropping the table discards replay history.

One `MCPOAuthStore.PruneExpired` call removes up to 128 expired decisions,
128 expired pending codes and four grants past their absolute deadline. The smaller issued batch
accounts for cascading refresh history. Each delete rechecks state and
database time. Expired access, a spent code, and revocation are not
shortcuts for deleting issued grants. Schedule cleanup only with the
OAuth runtime, not as a new always-on worker.

Refresh rotation adds a per-grant digest history (MariaDB 103, SQLite 104).
It includes the initial refresh token and every replacement. Only the digest
on the grant itself is current. A refresh must match the client, configured
redirect, resource and read-only grant. An omitted scope retains that grant.
An expired access token is not a barrier to refresh, but revocation, an
inactive owner or the original 30-day deadline is. Rotation replaces both
digests and inserts the history entry in one transaction. The new access
deadline is the earlier of ten minutes from now or the grant deadline.

Reusing any earlier refresh token with the correct binding revokes only
its grant, including the latest pair. Concurrent refreshes can therefore
yield one successful response whose credentials have already been revoked.
Clients must serialize refresh and reauthorize after a lost response rather
than retrying. Never prune individual entries from a live grant. Deleting a
grant cascades to its history. Upgrade indexes pre-existing refresh digests;
downgrade revokes rotated grants before discarding their replay history.

**Token endpoint.** `POST /oauth/token` serves
public clients: `authorization_code` with S256 PKCE, and
`refresh_token` rotation. It requires HTTPS on the configured host, as the
browser routes do; otherwise it answers 403 with no body. The body must be
`application/x-www-form-urlencoded` (an optional `charset=utf-8` only), at
most 4 KiB and 16 parameters, with no query string and no content encoding.
Every parameter appears at most once, including after percent-decoding its
name; unrecognized ones are ignored, as RFC 6749 requires. An empty value
counts as omitted. Public clients do not authenticate: an `Authorization`
header, `client_secret` or client assertion is `invalid_request`. The code
grant requires `code`, `redirect_uri`, `client_id`, `code_verifier` and
`resource`. Refresh requires `refresh_token`, `client_id` and `resource`,
and an omitted `scope` keeps the grant's scope.

Success returns exactly `access_token`, `token_type: Bearer` and
`refresh_token`. `expires_in` is omitted, because access ends at the
earlier of ten minutes or the grant's deadline, which the response does not
know; `scope` is omitted because it is always the one requested. Errors are
RFC 6749 objects with no description: `invalid_request`,
`unsupported_grant_type`, `invalid_grant` (wrong binding, proof, a spent or
unknown credential, and replays, which also revoke) or
`temporarily_unavailable`. A refresh over its rotation budget answers 429
with `Retry-After`; that token stays current. A storage failure is 503.
Responses, including the limiter's 429, carry `Cache-Control: no-store`.
There is no CORS: browser-based clients are out of this profile.

`middleware.MCPOAuthTokenAdmission` admits 30 token requests a minute per
client IP, as derived by the router's trusted-proxy extractor, before any
body is read. Every request counts. Redis shares the budget across
replicas; a Redis failure falls back to a per-replica limit.
`middleware.MCPOAuthAuthorizeAdmission` gives `GET /oauth/authorize` its
own budget of 30 a minute per client IP. Starting a request stores nothing,
but each consent decision needs the request cookie it issues, so this also
bounds decisions. Both 429s carry `Cache-Control: no-store` and
`Referrer-Policy: no-referrer`.

**Discovery.** `MCPOAuthDiscoveryHandlers` serves RFC 9728
protected-resource metadata, meant for both
`/.well-known/oauth-protected-resource/api/mcp` (which MCP clients try
first) and `/.well-known/oauth-protected-resource`. It also serves RFC 8414
authorization-server metadata at `/.well-known/oauth-authorization-server`.
Both are built once from the policy, never from the request's `Host` or
forwarding headers, and cached by clients for five minutes. They advertise
only what is implemented:
- the issuer and `authorization_servers` are the configured origin
- `resource` is the one MCP audience
- `mcp:read` is the only scope
- bearer tokens in the header only
- the `code` response type in query mode, and authorization-code and
  refresh grants
- token-endpoint authentication `none` (public clients)
- S256 PKCE only
- `authorization_response_iss_parameter_supported`, since the callback
  always carries `iss`

There is no registration, revocation, OpenID or client-metadata-document
endpoint. The route paths are exported constants, because the metadata
names them. Discovery is mounted only together with the routes it names,
so no client is pointed at a flow it cannot complete. With OAuth off, the
three metadata paths, `GET /oauth/authorize` and `POST /oauth/token` answer
a bare 404 from their own routes, not the SPA shell's HTML and 200.

`MCPOAuthAccess.Authenticate` accepts only the access credential type. It
resolves the current digest, issued grant, both unexpired deadlines and
active owner in one database statement, then validates the stored binding
against the configured client and MCP audience. The resulting identity
contains only user ID, grant ID, client ID and scope. For each
MCP request, authenticate anew and invoke the returned check before
releasing evidence. Checking only the grant ID would miss rotation.

**Bearer access at `/api/mcp`.** With
`RouterOptions.MCPOAuth` set, `middleware.MCPCredential` sends an
`Authorization: Bearer mcpa_…` request to `MCPOAuthAccess.Authenticate` and
nowhere else: such a value is never tried as a session token or API key.
It must be the request's only credential, or the answer is 400
`invalid_request`. A browser request that `http.CrossOriginProtection`
rejects gets 403 before authentication, so it never counts as use. A
refused token gets 401 `invalid_token`; a storage failure gets 503. The
caller is stored under `handlers.ContextMCPOAuthKey` as an
`MCPOAuthCaller`; `ContextUserIDKey` and `ContextAPIKeyKey` stay unset,
and the MCP handler refuses a request that carries both kinds. Every 401
from `/api/mcp`, session and key failures included, carries
`WWW-Authenticate: Bearer resource_metadata="<origin>/.well-known/oauth-protected-resource/api/mcp", scope="mcp:read"`.
With `MCPOAuth` nil the route is exactly `SessionOrAPIKey(…, "mcp")`.

The OAuth principal is a third kind beside session and API key, not a
session with a missing key. It gets the read tools that resolve visibility
through `AccessService` on each call: monitors, health, investigation,
alerts and maintenance. An admin owner therefore reads everything they can
see, the same as in the UI. The consent page's promises are kept by tool
set, since `AccessService` has no separate read-only admin view.
`phoenix_whoami` reports kind `oauth`, the `client_id` and the granted
scopes, with empty extension maps. Each tool call's audit line adds
`grant_id` and `client_id`.

**Consented permissions.** An app may ask only for `mcp:read`. The owner can
add `regional:read` (regional health and the incident list) and `mcp` (pause,
resume, acknowledge, create maintenance) on the consent page. The review
response lists what this account may add in `options`: both for an
administrator, nothing for anyone else. The decision may carry the chosen
`scope`; without one, an approval is read-only. `Decide` checks the owner's
role again, so a stale page cannot grant more. `domain.MCPOAuthPermissions`
owns the four valid spellings, in one fixed order, which fit the existing
`scope VARCHAR(32)` column. The token response always names the granted scope
(RFC 6749 §5.1), and it always contains `mcp:read`, the one the app asked for.
A refresh may name the granted scope or a part of it; the grant keeps what was
consented. A release before this one refuses a grant with a wider scope.

Consent bounds an app and never grants its owner anything. The administrator
flag is read live before the extra tools are listed and before each one runs,
so a demoted owner's app is read-only on its next request. A change also
reruns the token check first, because a held response cannot undo a change.
Extensions, federation, proposals and `phoenix_set_extension_access` stay
unavailable to apps.

The SDK runs in stateless JSON mode, so each request produces one complete
body. For an OAuth request the handler holds that body, runs the caller's
recheck, and releases it only if the token is still current: a refresh or
revocation during the call gets 401 `invalid_token` instead of the answer.
A failed recheck that is not a refusal gets 503 and nothing else.

**Connected Applications.** A Phoenix session can list
its own issued, unrevoked grants before their absolute expiry with
`GET /api/auth/connected-applications`. This includes grants whose access
token expired but excludes pending codes. Each connection is separate, even
for the same client. Order by descending grant ID; return up to 50 in
`applications`. When present, send `next_before_id` as the next exclusive
`before_id`. IDs are decimal strings to avoid rounding a revoke target in JS.

Each item has `grant_id`, `client_id`, `client_name`, `effective_scope`,
`issued_at`, `expires_at` and `last_used_at`. Dates are UTC. The first two
describe the grant; `last_used_at` is `null` until the grant is used (see
below). Names come from operator configuration. If the original binding
no longer matches current policy, the name and effective scope are null;
the owner can still disconnect it. Never expose a callback, challenge,
digest or raw credential. Do not infer activity from a token deadline.

**Grant activity.** MariaDB 106 and SQLite 107 add a nullable
`last_used_at` (database UTC epoch seconds) to each grant. The only event
that sets it is `MCPOAuthAccess.Authenticate` accepting the grant's
current, unexpired access token for an active owner. Code issuance,
exchange, refresh, expiry, revocation, a refused or superseded token, and
the in-flight recheck never record use. The upgrade does not backfill:
`null` means no use was recorded, not that the grant was never used before
the upgrade. A value is written only when the stored one is at least 60
seconds old (`MCPOAuthActivityIntervalSeconds`), so it may trail the latest
use by up to a minute and never moves backward if the database clock does.
Recording locks the owner row before writing the grant, the order used by
redemption, rotation and revocation. Updating the grant row first
deadlocks InnoDB against a concurrent refresh (`Error 1213`). A read-only
check skips the transaction when no write is due. If the write fails,
`Authenticate` denies the call instead of leaving an accepted credential
unrecorded. With OAuth off, nothing calls `Authenticate`.

`DELETE /api/auth/connected-applications/:id` requires the exact trusted
Origin. Both operations require session-only middleware and HTTPS on the
configured host, never a bearer OAuth token or API key. A successful delete
returns 204; foreign, missing or already revoked grants return 404.

`RevokeOwned` takes a **session-derived** owner and an issued grant ID.
It serializes with rotation on the same user row. Even an admin cannot use
this operation on another user's grant. Revocation does not require a
working client registration or unexpired access token.

**Connected apps settings section.** Settings probes the list endpoint once
and renders the section, and its jump-nav entry, only when the endpoint
exists. A 404 or 405 (OAuth off) hides both, so nothing links to a
disabled feature and enabling the backend needs no UI change.
Every user sees only their own connections; admin status adds nothing.
Pages load only on an explicit "Show more". The client rejects a page
unless IDs strictly decrease below the requested cursor and any next cursor
equals the last ID of a full 50-item page, so a bad answer cannot repeat
rows or page forever. A connection whose registration no longer matches
shows its client ID and a "no longer configured" label, and stays
disconnectable. Each disconnect needs its own confirmation and sends one
DELETE. An unclear answer keeps the row and reports the failure; nothing is
resent automatically. A manual retry is safe, because a repeat returns 404
and the row is then removed as already disconnected.

**Configuration (opt-in).** OAuth for external MCP
clients is off unless `MCP_OAUTH_ENABLED=true`. `MCP_OAUTH_CLIENTS` is the
operator's client registry: empty for the known apps, or exactly one JSON array of at most 64 objects,
each with exactly `id`, `name` and `redirect_uri`, under 64 KiB. Startup
validates it through `MCPOAuthPolicy` whenever it is set, even while
disabled, so a mistake shows up before anyone depends on it. It requires
`PUBLIC_URL` to be an `https` origin with no path, query, fragment or
credentials. That origin, with its host lowercased and a default `:443`
dropped, is the issuer, the MCP audience and the only host the OAuth routes
answer on. The browser handoff's installation key is `JWT_SECRET`,
domain-separated by HMAC; rotating it voids in-flight consent requests
(ten minutes at most), not issued grants. Phoenix does not terminate TLS,
and every OAuth route requires HTTPS, which it can see only through a
trusted proxy's `X-Forwarded-Proto`. So startup **refuses**
`MCP_OAUTH_ENABLED=true` unless `TRUSTED_PROXY_CIDRS` lists that proxy.

On the enabled path only, `run.go` starts `mcpOAuthCleanupLoop`, which
calls `PruneExpired` once a minute until shutdown. Each replica may run it.
A failed pass is logged and retried on the next tick. Disabled
installations run no OAuth worker at all.

**Enablement.** On the enabled path, `newMCPOAuthRuntime` builds one
policy and one store, and from them both `RouterOptions.MCPOAuth` (the
bearer check at `/api/mcp`) and `RouterOptions.MCPOAuthRoutes`. NewRouter
mounts the routes only when both are set, so Phoenix never issues tokens
that `/api/mcp` would refuse:

| Route | Guard |
| --- | --- |
| `GET /.well-known/oauth-protected-resource[/api/mcp]`, `GET /.well-known/oauth-authorization-server` | none; built from configuration |
| `GET /oauth/authorize` | `MCPOAuthAuthorizeAdmission`; HTTPS on the configured origin |
| `POST /oauth/token` | `MCPOAuthTokenAdmission`; HTTPS on the configured origin |
| `POST /api/auth/mcp-consent/review`, `/decision` | session-only `AuthMiddleware`; HTTPS, exact Origin, handoff cookie |
| `GET /api/auth/connected-applications`, `DELETE …/:id` | session-only `AuthMiddleware`; HTTPS; exact Origin on DELETE |

The global per-IP rate limit applies to all of them as well. API keys and
OAuth tokens are refused on the session routes by the handlers too. The
consent page and the Connected apps section need no flag: they appear
once their APIs answer. Helm exposes `mcpOAuth.enabled` and
`mcpOAuth.clients` and renders them only into the pods that serve the API,
with the same prerequisites checked at render time. Turning OAuth off
unmounts everything and stops `/api/mcp` accepting the tokens; grants stay
stored and work again if it is turned back on before they expire. Removing
a client from `MCP_OAUTH_CLIENTS` invalidates its grants, because each
token is checked against the current registration.

Keep resource authorization in `AccessService`; do not infer rights
from the owner's login or carry cached owner privileges across calls.
Login and app consent are not approval for a sensitive operation.

References: [MCP authorization (2025-11-25)](https://modelcontextprotocol.io/specification/2025-11-25/basic/authorization),
[RFC 7636](https://www.rfc-editor.org/rfc/rfc7636.txt) and
[RFC 9700](https://www.rfc-editor.org/rfc/rfc9700.txt).

### MCP key automation storage (P02, unused)

MariaDB 107 and SQLite 108 add storage for the ratified P01 enrollment
model (`advisor-plans/001-api-mcp-webmcp.md`, sections 5 and 7). No route,
tool or service calls it yet, so no credential gains a power from it.

- `users.privilege_revision` changes whenever `active`, `is_admin` or any
  capability flag changes (`domain.SamePrivileges`), including the legacy
  extension view flag set by a grant replacement. User updates never write
  it directly. The bump commits with the change and, in the same
  transaction, revokes the user's enrollments and invalidates their pending
  plans, so a demotion followed by re-promotion revives nothing.
- `automation_enrollments` holds one enrollment per key, created by its
  owner (`enrolled_by = owner_id`), with a canonical sorted action list,
  explicit monitor and group targets in `automation_enrollment_targets` and
  epoch-second times from the database clock. `AutomationStore` accepts only
  an active, never-used key of the owner with `mcp` or `write`, a matching
  privilege revision and an expiry within 30 days and before the key's own.
  Deleting the key cascades to its enrollment.
- `automation_operations` is the plan journal. `Prepare` locks the owner
  first, rechecks the live enrollment, revision, action and target, and
  stores a pending plan that expires after five minutes of database time,
  never after its enrollment. The same owner, key, action and request ID
  returns the stored plan for 24 hours (different content is a conflict).
  The intent digest identifies a replay; the plan digest also covers the
  opaque operation ID and expiry and is what a confirmation will have to
  name. A pending plan past its expiry reads as expired; `Sweep` records it
  at its own deadline and deletes settled plans past the replay retention.
  Key and enrollment IDs have no foreign keys, so a plan's record outlives
  a deleted key until then. No proof, session or secret is stored.

- `automation_challenges` (MariaDB 108, SQLite 109) holds single-use
  approval challenges. Each binds one pending plan by its digest (which
  covers action, owner, original key and revisions and expiry) to one
  signed-in session by the SHA-256 of its token, and lasts at most 60
  seconds, never past the plan. Issuing a new one replaces an unspent one.
  Spending is a conditional update under the owner lock, so exactly one
  replica wins; `consumeAutomationChallenge` also runs inside a caller's
  transaction so the applying commit can spend it with its effect. Only
  digests are stored. Which human proof may answer a challenge is still an
  open decision; WebAuthn ceremony state today lives in one process's
  memory, so a proof flow must bind its challenge here instead.

**Approval proof (passkey only, ratified 2026-12-20).** `AutomationApproval`
is the only way to answer a challenge. `BeginApproval` loads the active
owner, their pending plan and their passkeys (none means they add a passkey
first; there is no password, TOTP or login fallback), asks the WebAuthn
adapter for assertion options with user verification required and stores the
challenge's digest bound to the plan and session. `VerifyApproval` reads the
challenge the answer claims, verifies the signature, user-verified flag and
credential ownership against it on any replica (the adapter rebuilds the
library's session from a fresh template plus the stored challenge, so no
ceremony state lives in a process), records the passkey's use and returns
the binding. It spends nothing: the applying commit must spend that binding
in the same transaction as its effect, which is what makes a login or
factor-management assertion useless here (it has no stored approval
challenge). No route calls the service yet.

**Applying a plan (MariaDB 109, SQLite 110).** The only command a plan can
apply is a paused, local HTTP monitor create (`domain.AutomationHTTPCreate`):
an explicit allowlist of name, description, URL, GET or HEAD, interval,
timeout, retries and accepted codes. A URL with user info, a query string or
a fragment is refused, as is any other field, because nothing that can carry
a secret goes through a plan (maintainer decision, 2026-12-21). `AutomationApproval.ApproveAndApply` verifies
the passkey answer and calls `AutomationStore.ApplyAutomationCreate`, one
transaction that locks the owner row, then the local probe row, then writes
the new rows. It rechecks the owner (active, admin under the pilot, same
privilege revision), the plan (pending, same digest), the enrollment and the
key (active, unexpired, full scope), spends the challenge, inserts the
monitor with `active = false`, its local assignment, the owner's active
default notification links and the creator grant, settles the plan as
`applied` with a receipt and inserts an `automation_audit` row (owner,
approver, key, enrollment and revisions, target group, created monitor,
digest, time). The audit table has no foreign keys and is never pruned. Any
failure, including the audit write, rolls everything back, leaving the plan
pending and the challenge unspent. The `monitor.update` event and the access
cache refresh happen only after the commit. A lost response is answered by
reading the plan's receipt; a repeated approval is a conflict.

No route, MCP tool or review page calls this yet, and nothing activates the
monitor. Recovery and restart tests are a separate P02 slice.

### Factor-management step-up

An ordinary session may list its passkeys, but it cannot add or delete a
passkey or set up/rotate TOTP. Before those mutations the client obtains a
five-minute factor-management ticket through one of two proofs:

- the current password plus a current, replay-protected TOTP code when TOTP is
  enabled; or
- a WebAuthn assertion from an already registered passkey.

Tickets use a `phx_fm_` opaque random value and are stored only as SHA-256
hashes in `factor_management_tickets`. The row is bound to one user and is
atomically deleted when consumed, so a ticket is purpose-specific, single-use,
and shared safely by multiple hub replicas. Expired, reused, cross-user, and
session JWT values are refused. TOTP setup and passkey deletion consume the
ticket at the mutation boundary; passkey registration consumes it before
creating the short-lived registration challenge, which then carries that
authorization through the existing one-use WebAuthn ceremony.

Password, login-assertion, registration, and factor-management WebAuthn
ceremonies have explicit distinct purposes in server-side challenge state.
An OIDC-created account with an unusable local password must use an existing
passkey or have an administrator set a local password before first-factor
enrollment.

### TOTP replay protection (#123)

A TOTP code authorizes at most one action. `TwoFactor.MatchToken` checks the code
against the previous, current and next 30-second step (`TOTPSkewSteps = 1`) at the
service clock and returns the step that matched (the latest, if several do). The
service then consumes that step in the database with one compare-and-update
(`users.totp_last_step`, migration `090`):

- The update succeeds only while the account is active, the credential is in the
  expected state (pending for `EnableTOTP`, enabled for `Complete2FALogin`,
  `LoginWith2FA` and `DisableTOTP`), its `totp_generation` still equals the one the service read, and
  the stored step is **lower** than the matched step. Steps only move forward, so a
  code is refused once it, or any later code, has been used. Two hubs sharing the
  database, or one hub before and after a restart, see the same state.
- A session is issued (or 2FA enabled) only after the update wins. A storage error
  returns `ErrTOTPUnavailable` (HTTP 503) and issues nothing; a wrong, reused or
  superseded code returns `ErrTOTPInvalid` (HTTP 401). Neither the secret nor the
  code is logged.
- A 401 that refuses a password, code or passkey carries `"code":
  "credential_rejected"`. The session of the request is still good; a 401 without
  that code ends it.
- `SetupTOTP` and `DisableTOTP` replace the credential in one statement that bumps
  `totp_generation` and resets `totp_last_step`, so a request that read the old
  credential cannot consume a step for the new one.
- Disabling 2FA (`POST /api/auth/disable-2fa`) needs the current password **and**
  a current code. The handler checks the password first (a wrong password never
  burns the code), then `DisableTOTP` consumes the code through the same
  conditional update as a login (enabled credential, same generation, higher
  step) before it replaces the credential. A code already used for a login,
  enrolment or an earlier disable is refused with 401; a missing code is 400.
  Concurrent disables with one code have a single winner. A pending (never
  confirmed) credential protects nothing and is cleared by the service without
  a code.
- Generic `UserRepository.Update` never writes `totp_secret`, `totp_enabled` or
  `totp_generation`, and no model writes `totp_last_step`, so profile/admin updates
  from a stale snapshot cannot turn 2FA off or reset replay state. Replay state is
  not part of any user view or the configuration backup.

**Restore semantics:** the configuration backup does not contain users, so a JSON
restore never touches TOTP state. A database-level restore rewinds `totp_last_step`
to the snapshot. A code consumed after the snapshot can be accepted once more only
while it is still inside the ±1-step window (about 90 seconds after it was shown),
so the exposure ends within that window after the restore.

### Client-IP trust and Echo v4 security

Every production Echo constructor explicitly sets `IPExtractor`; the legacy nil
fallback trusts caller-supplied forwarding headers. The hub defaults to the socket
peer, including private, loopback and link-local peers. To retain per-client rate
limits behind an Ingress, set `TRUSTED_PROXY_CIDRS` to a comma-separated allow-list
of **only the actual forwarding proxies** (IPv4/IPv6 CIDRs). The hub scans
`X-Forwarded-For` right-to-left and stops at the nearest non-proxy address; it never
uses `X-Real-IP` as client authority. A proxy must overwrite the incoming XFF or
append its actual client address. Private networks are not implicitly trusted.
Invalid, empty-list elements, IPv4-mapped IPv6 prefixes and catch-all `/0` entries
fail startup before external I/O. Empty/unset configuration trusts no proxy.

**Upgrade action:** previous hub releases implicitly trusted all private,
loopback and link-local addresses. Ingress operators must explicitly configure
this allow-list before deploying the change, otherwise clients share the proxy's
rate-limit bucket. Prefer exact `/32` or `/128` proxy addresses, or a dedicated
proxy-only subnet with network isolation; never allow an entire client/workload
network merely because it uses RFC1918 addresses. The direct, pinned-TLS probe
server always uses the socket peer and ignores forwarding headers.

Echo 4.16.3 (and later, including the current 4.16.6) fixes **GHSA-246p-cpwv-v3jq** (`GO-2026-6872`) and **GHSA-99jh-6h7p-pp36** (`GO-2026-6875`) upstream:
an unset `IPExtractor` uses the socket peer, and the proxy middleware derives
`X-Real-IP` itself. Phoenix keeps the explicit extractors above as the primary
control. `vuln.go.dev` recorded the v4.16.3 fix on 2026-11-24, so the dated
`osv-scanner.toml` exceptions for those advisories were removed. Behavioral
regressions (which also fail on a downgrade) and a constructor
inventory guard their scope; see [the testing guide](TESTING.md#echo-v4-client-ip-security).
No reverse-proxy middleware is installed by the production application.

### Libraries

| Concern | Library |
|---|---|
| Password hashing | `golang.org/x/crypto/bcrypt` |
| JWT | `golang-jwt/jwt/v5` |
| TOTP | `pquerna/otp/totp` |
| WebAuthn / passkeys | `go-webauthn/webauthn` |
| OIDC SSO | `coreos/go-oidc/v3` + `golang.org/x/oauth2` |
| API key | Custom (SHA-256 hash, constant-time compare) |

### Auth Port Interface

```go
type Authenticator interface {
    Login(ctx context.Context, username, password string) (token string, err error)
    VerifyToken(ctx context.Context, token string) (userID int64, err error)
    HashPassword(password string) (string, error)
    VerifyPassword(hashed, password string) error
    IssueSession(ctx context.Context, userID int64) (token string, err error)
    IssuePending2FATicket(ctx context.Context, userID int64) (ticket string, err error)
    VerifyPending2FATicket(ctx context.Context, ticket string) (userID int64, err error)
}

type TwoFactor interface {
    GenerateSecret(issuer, username string) (secret string, qrURL string, err error)
    VerifyToken(secret, token string) bool
}

// OIDCAuthenticator — discovery, Auth Code exchange, ID-token validation.
// OIDCIdentityRepository — (issuer, subject) → user_id links.
// See internal/core/ports/oidc.go and auth_oidc*_test.go.
```

---

## 12. Status Pages

### Architecture

- **SvelteKit SSG** — status pages are prerendered at build time for SEO and speed
- **Runtime hydration** — the prerendered HTML hydrates with live data via a public REST endpoint (`GET /api/status/:slug`)
- **Custom domain routing** — `hooks.server.ts` resolves the incoming hostname to a status page slug

```typescript
// web/src/hooks.server.ts
import type { Handle } from '@sveltejs/kit';

export const handle: Handle = async ({ event, resolve }) => {
  const hostname = event.url.hostname;

  // Check if hostname matches a custom status page domain
  if (hostname !== 'admin.phoenix.io' && hostname !== 'localhost') {
    const slug = await resolveDomainToSlug(hostname); // calls /api/status/resolve?domain=...
    if (slug) {
      event.url.pathname = `/${slug}${event.url.pathname}`;
    }
  }

  return resolve(event);
};
```

### Status Page Features

- Multiple status pages per install
- Custom domain + CNAME aliases
- Incident management (create, pin, resolve, auto-resolve)
- Public status pages render monitors before a compact active-only incident
  section. Resolved incidents remain in the authenticated incident history;
  admins may permanently delete them only after resolution.
- 90-day uptime bar (LayerCake)
- Public `/{slug}/history` page with newest-first 12-month and 4-quarter component tables.
  Summaries come from UTC `heartbeat_1d` rollups; planned maintenance is excluded and periods
  without effective checks serialize `uptime_percent: null` rather than fabricated uptime.
- Optional per-page SLA target (`status_pages.sla_target`, migration `018`). The public history
  page compares measured periods only when configured; `0` on update clears the target.
- Optional password protection through the `PasswordHasher` port (8–72-byte
  access codes, five verification attempts per client/page per minute, counted
  together for the page, its feeds and its sign-up form; Redis shares the
  limiter across API pods when configured)
- Protected Atom and iCalendar subscriptions use a purpose-bound, page-scoped
  feed capability minted only after access-code verification. Feed tokens are
  bound to the current bcrypt hash, so changing the page code revokes existing
  subscriptions; human access codes are never accepted from query strings and
  remain available to capable clients through `X-Access-Code`.
- Unknown uptime is serialized as `null`; the public UI never converts missing
  observations or repository failures into 100% uptime
- Custom CSS (added to the page as a text-only stylesheet; `.status-page` is its
  outermost element) + footer text
- An open page loads its data again every 60 seconds while its tab is visible. A
  page with an access code does so every 5 minutes, because each request spends
  one of the five access-code attempts per minute. A failed refresh keeps the
  last data on screen
- Monitor tags (name, value and color) when `show_tags` is on
- Light/dark theme
- Per-page dashboard style (`full`, `grid`, or compact `pills`)
- Multi-language (paraglide-js)
- **Email subscriptions (Sprint C):** double opt-in via purpose-bound JWTs
  (`SubscriberTokenCodec`), one active SMTP notification channel per page
  (`status_page_subscription_channels`), confirmation + unsubscribe tokens (no
  plaintext secrets at rest). Requires absolute `PUBLIC_URL`. Legacy webhook
  subscriber rows live in `status_page_subscribers_legacy_webhook` after
  migration `014`.
- **Public TLS expiry:** when `TLSInfo` is cached, public monitor payloads may
  include `cert_expiry_date` / `cert_days_left` (never invented zeros).
- **Server-rendered OG/unfurls:** embedded Go SPA fallback injects escaped
  per-page Open Graph / Twitter tags into `index.html` only (`status_meta.go`);
  assets remain byte-identical. Adapter-static `hooks.server.ts` is not used by
  the embedded binary.

### Certificate-expiry alerts (Sprint C)

- Opt-in per monitor: `cert_expiry_notify` (default false; migration `013`).
- HTTP checker emits exact `tls_not_after` (RFC3339) plus days/issuer.
- `CertificateAlertService` runs in the owning heartbeat worker (not EventBus)
  and alerts once when the cert first enters the most urgent of 30/14/7 days;
  last threshold + NotAfter are persisted inside `tls_info.info_json`.
- A threshold counts as sent once a channel has accepted the alert. The check sends the
  first try itself, so a channel that hangs can hold up that check. If the try fails, the
  next check that still finds the alert due asks for another one, then after waits that
  grow from 15 seconds to 30 minutes. These later tries run outside of the checks, one at
  a time and the longest waiting first: a channel that hangs holds up no further check,
  and an alert for another channel still gets its turn. A later try that is already
  waiting for its turn still goes out if the monitor is paused in the meantime.
- Maintenance windows suppress send **and** do not mark the threshold sent.
- `AlertContext.EventKind = certificate_expiry` so all 11 notifiers render
  cert-specific copy (webhook payload includes event kind + cert fields).

### Outages, maintenance windows and escalation steps

- During a window the stored status is MAINTENANCE, and after it PENDING while a failure is
  being confirmed. Neither ends an outage. A confirmed UP does, whatever the status was right
  before: it resolves the open alert, sends the recovery and resolves the incidents on status
  pages with auto-resolve.
- If a monitor is still down after a window, a hub without remote probes alerts it again,
  unless somebody acknowledged the alert. A hub with remote probes sends it only to channels
  that never got it.
- An open alert is a leftover if the monitor has been confirmed UP since then. A leftover is
  closed without a message, a minute after the monitor came up or when the next outage begins.
  Earlier versions left such alerts open when a site was repaired during a window.
- An escalation step waits during a window, and after it until a check has confirmed that the
  monitor is still down. It also waits while the monitor is paused. This is for hubs without
  remote probes. With them, the queue decides right before the send.
- More retries apply from the next outage on. A monitor that is already DOWN stays DOWN, on the
  hub and on a probe.
- Auto-resolve closes the incidents of a status page when a monitor recovers and no other
  active monitor of the page is down. An incident does not say which monitor it is about.
- A paused monitor does not count for the status and the alerts of its folder.
- A check that is cut off because the hub or worker stops is not stored. One that runs into the
  timeout of its monitor is.
- Without remote probes, each step has 30 seconds. The steps for one channel go out one after
  the other, those for different channels at the same time. A worker claims a step right before
  it sends it, so a channel that hangs keeps no other step waiting.

### Database capacity conditions

- Primary availability stays four-state: DOWN / UP / PENDING / MAINTENANCE.
  Connect/auth/ping/fixed `SELECT 1` decide it. Capacity never introduces a
  fifth heartbeat status.
- Optional fixed engine queries emit typed `session_pool` and `storage`
  observations only after the primary probe succeeds. Query or privilege
  failures become condition `error`, never a silent skip and never fake DOWN.
- `MonitorConditionService` persists the latest state in migration `029`.
  `state` is the confirmed/stable value; `consecutive_state`/`count` is the
  candidate. Warning/error/recovery promote after two consecutive candidate
  samples. Recovery hysteresis is evaluated against the stable warning state
  (an 80% warning stays latched until two samples below 75%). The first-ever
  warning/error is unconfirmed until the second sample. Capacity queries run
  on every primary check. The UI derives `stale` after three monitor intervals
  (minimum three minutes).
- `CheckResult.LatencyMs` ends after primary ping/select;
  `CheckResult.DurationMs` includes capacity queries. Heartbeat `ping` and
  `duration` therefore retain distinct meanings.
- `AlertContext.EventKind = capacity_condition`. All 11 providers render
  warning/error/recovery copy; webhook and reusable templates expose
  `condition.kind`, `condition.state`, `condition.previous_state`, measurements,
  semantic labels, source, and observation time.
- Maintenance suppresses delivery without advancing the cursor. Two normal
  samples emit recovery. One coarse per-condition delivery cursor is persisted;
  a per-channel ledger is a documented follow-up.
- If every channel fails, later checks try again after waits that grow from 15 seconds to 30
  minutes; the first retry comes with the next check. The waits are kept in memory, so a
  restart begins them again. The cursor remembers a failed first try, because a channel can
  deliver a message and still answer with an error. So the recovery message is sent then too.
- `GET /api/monitor-conditions` and `condition.update` / `condition.delete`
  frames are scoped through
  `AccessService`. REST/WS use explicit snake-case views and never expose
  lifecycle cursor fields.
- Capacity chips feed dashboard Needs attention and monitor detail only.
  Confirmed warning/error/stale conditions count as attention on active
  monitors; paused and maintenance monitors do not. Availability Insights,
  uptime/SLA, badges, folders, and public status pages remain
  reachability-only. Unconfirmed first-ever warning/error rows stay off
  REST and WebSocket until the second sample.

### Maintenance timezone (Sprint C)

- `MaintenanceWindow.Timezone` is an IANA name (default/empty → UTC).
- Cron windows evaluate via `CronEvaluator.IsWindowActive(..., loc)` in that
  location; fixed single windows remain absolute UTC instants.
- Active interval is half-open `[start, end)`.

### Adoption tooling

- **`cmd/kuma-import`:** read-only converter from Uptime Kuma **SQLite file** or
  **MariaDB/MySQL DSN** (Kuma v2) → Uptime Phoenix `BackupDocument` JSON → admin backup
  import. See `docs/KUMA-IMPORT.md`.
- **Release dry-run / publish:** local via `scripts/release/dry-run.sh` and CI via
  `.github/workflows/release.yml` (dry-run always; publish owner-gated). See
  `docs/RELEASING.md`. PR/main gate is `.github/workflows/ci.yml` (restored
  2026-07-28). `LICENSE` (MIT) is present.

---

## 13. Scheduler & Heartbeat Lifecycle

### Scheduler (Phase 1 — in-process)

```go
// internal/adapters/scheduler/local.go
package scheduler

import (
    "context"
    "time"
    "github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

type LocalScheduler struct {
    monitorRepo ports.MonitorRepository
    checkerRegistry func(string) (ports.Checker, bool)
    heartbeatSvc *services.HeartbeatService
    clock ports.Clock
}

func (s *LocalScheduler) Run(ctx context.Context) {
    ticker := time.NewTicker(1 * time.Second)
    defer ticker.Stop()

    for {
        select {
        case <-ctx.Done():
            return
        case <-ticker.C:
            s.tick(ctx)
        }
    }
}

func (s *LocalScheduler) tick(ctx context.Context) {
    monitors, _ := s.monitorRepo.ListActive(ctx)
    now := s.clock.Now()

    for _, m := range monitors {
        // Check if it's time to run this monitor
        if !s.shouldRun(m, now) { continue }

        go s.runCheck(ctx, m)  // concurrent per-monitor
    }
}

func (s *LocalScheduler) runCheck(ctx context.Context, m *domain.Monitor) {
    checker, ok := s.checkerRegistry(m.Type)
    if !ok { return }

    result, err := checker.Check(ctx, m.Config)
    if err != nil {
        result = ports.CheckResult{Status: domain.StatusDown, Message: err.Error()}
    }

    // Apply upside-down mode
    if m.UpsideDown {
        if result.Status == domain.StatusUp { result.Status = domain.StatusDown }
        if result.Status == domain.StatusDown { result.Status = domain.StatusUp }
    }

    // Save heartbeat, publish event, evaluate status change
    s.heartbeatSvc.Record(ctx, m, result)
}
```

### Check cadence

`services.NextCheckDelay` decides the wait before the next check for the hub
schedulers and the remote probe scheduler alike:

- **PENDING** (a failure inside the retry window) waits `retry_interval` when it
  is set, whether that is shorter or longer than `interval`. UP, DOWN and
  MAINTENANCE wait `interval`. A retry counts from the end of the previous
  check, so it never overlaps a slow one.
- **Rate limits.** A failed HTTP check that gets a 429, or a 503 with
  `Retry-After`, sets `CheckResult.RateLimit`. The next check then never comes
  sooner than `interval`, even while PENDING. A longer `Retry-After` is honored
  up to twice the longer of `interval` and `retry_interval`, which stays inside
  the freshness window, so backing off never turns the monitor UNKNOWN. A
  monitor that accepts the status code keeps its configured pace.
- Push monitors have no active check: their deadline is evaluated every
  `interval`.

### Sharded worker authority

Migration `075_monitor_lease_epoch` adds a lease-instance epoch to `monitors`
on both engines. `ClaimBatch` increments it for a fresh claim, takeover, or
same-worker reacquisition after expiry; ordinary renewal keeps it unchanged.
`RefreshLease(ctx, workerID, leaseTTL)` extends only still-live leases. Both
operations classify expiry using UTC time sampled **after** acquiring their
storage locks, so a lock wait cannot revive an expired instance.

`ListByWorker` returns monitor data and lease identity together. The sharded
scheduler captures `{worker_id, lease_epoch, lease_ttl}` at queue time and
carries it through `CheckResult` into `LocalHeartbeatCommit`. The recorder
locks the monitor after the local sequence allocator and before the assignment
set, then validates stored owner, epoch and expiry in the same transaction as
all heartbeat effects. `ErrStaleLease` rolls back the sequence, history, state,
incident and delivery writes and is not retried as an evaluation-state race.
Local scheduler and push ingestion deliberately carry no worker fence. A
fenced result on the legacy non-transactional save path fails closed.

MariaDB lease claim, refresh and release retry a typed InnoDB deadlock (1213)
immediately, up to four attempts in total. Claim and refresh open a fresh
transaction, reacquire their locks and read the clock again on every attempt.
Only the committed attempt supplies candidates or affected-row counts. Release
retries its single atomic statement. Cancellation stops further attempts and
preserves both the context error and the deadlock. Other errors, including
ambiguous commit outcomes, return to the caller.

Do not rely on this fencing during a mixed-version rollout while old sharded
workers can still write unfenced results; drain/stop those workers first.

### Heartbeat Service

```go
// internal/core/services/heartbeat_service.go
func (s *HeartbeatService) Record(ctx context.Context, monitor *domain.Monitor, result ports.CheckResult) error {
    hb := &domain.Heartbeat{
        MonitorID: monitor.ID,
        Status:    result.Status,
        Time:      s.clock.Now(),
        Msg:       result.Message,
        Ping:      int(result.LatencyMs),
        Duration:  int(result.DurationMs),
    }

    // 1. Save heartbeat
    if err := s.heartbeats.Save(ctx, hb); err != nil { return err }

    // 2. Publish heartbeat event (WS clients get it)
    s.bus.Publish(ctx, ports.Event{Type: "heartbeat", Payload: hb})

    // 3. Check for status transition
    latest, _ := s.heartbeats.GetLatest(ctx, monitor.ID)
    if latest != nil && latest.Status != result.Status {
        s.bus.Publish(ctx, ports.Event{
            Type: "status.change",
            Payload: map[string]any{
                "monitor_id":  monitor.ID,
                "old_status":  latest.Status,
                "new_status":  result.Status,
            },
        })

        // 4. Fire notifications on transition
        s.notificationSvc.Notify(ctx, monitor, result.Status, latest.Status)
    }

    // 5. Save TLS info if available
    if days, ok := result.Metadata["tls_days_remaining"]; ok {
        s.tlsInfoRepo.Save(ctx, monitor.ID, result.Metadata)
    }

    // 6. Persist and evaluate auxiliary conditions independently. This does
    // not rewrite hb.Status and failures never suppress the saved heartbeat.
    s.conditionSvc.OnCheck(ctx, monitor, result.Conditions)

    return nil
}
```

The real service fetches the previous heartbeat before saving (with the
deterministic `time DESC, id DESC` tie-break), applies retry/PENDING semantics,
then runs TLS and condition side channels in the owning worker. Status-change
notifications and condition notifications therefore cannot be duplicated by
Redis EventBus fan-out.

### Aggregate Rollup

A periodic job (every minute) computes `heartbeat_1m` from raw heartbeats:

```sql
INSERT INTO heartbeat_1m (monitor_id, bucket, up_count, down_count, ...)
SELECT
    monitor_id,
    DATE_FORMAT(time, '%Y-%m-%d %H:%i:00') AS bucket,
    SUM(CASE WHEN status = 1 THEN 1 ELSE 0 END) AS up_count,
    SUM(CASE WHEN status = 0 THEN 1 ELSE 0 END) AS down_count,
    AVG(ping) AS avg_ping,
    COUNT(*) AS total_checks
FROM heartbeats
WHERE time >= NOW() - INTERVAL 2 MINUTE AND time < NOW() - INTERVAL 1 MINUTE
GROUP BY monitor_id, DATE_FORMAT(time, '%Y-%m-%d %H:%i:00')
ON DUPLICATE KEY UPDATE
    up_count = VALUES(up_count),
    down_count = VALUES(down_count),
    ...;
```

---

### Insights read path

`InsightsService` resolves visibility through `AccessService` on every request,
then intersects the monitor allowlist, type and resolved descendant group IDs
in the monitor repository. An empty restricted monitor or group set returns no
rows. The stored overall history (`monitor_health_history`) is read first. It
answers for a monitor completely, so only monitors without it in the window go
on to the heartbeat path: status changes cost one table row each, which adds up
over 30 days. There, the transition, leading-state and hourly/daily aggregate
reads run concurrently with the same UTC window; a failed read cancels its
siblings.
SQLite retains its single-connection pool, so this read concurrency primarily
benefits MariaDB.

Each API process caches computed Insights rows for 20 seconds from their window
end, with at most 64 entries and 50,000 retained rows. The key includes user,
period, type, selected group and a fingerprint of the freshly selected monitors
(IDs, names, types, groups and intervals). Permission changes, new/deleted
monitors and relevant monitor edits therefore affect the next request without
waiting for cache expiry. Authorization and monitor queries are never cached.
The response preserves the cached `from`/`to` timestamps.

Concurrent identical calculations share a result. Cancellation of one waiting
request does not cancel the leader; if the leader is canceled, surviving waiters
elect a new leader. Errors are never cached. Ranking is applied to an independent
copy per response, so metric changes reuse the same computed data. All state is
local and bounded; Redis is not required. There are no schema changes.

`ports.InsightsObserver` connects this service to the existing Prometheus adapter.
`phoenix_insights_stage_duration_seconds{stage}` records `visibility`, `groups`,
`monitors`, `overall`, `transitions`, `leading`, `aggregates`, `calculate`, `sort`
and `total`. `transitions` to `calculate` appear only for the heartbeat path.
Read timings include connection-pool wait; `total` covers the service call, not
HTTP serialization. `phoenix_insights_cache_total{outcome}` counts `hit`, `miss`
and `shared`. Labels never contain user IDs, monitor IDs or request filters.
See [INSIGHTS-PERFORMANCE.md](INSIGHTS-PERFORMANCE.md) for validation and remaining
database profiling work.

## 14. Observability

### Metrics (`/metrics` endpoint)

Exposed via `prometheus/client_golang` to an administrator's API key with the
`metrics` scope (`Authorization: ApiKey <key>`, or the key as Basic Auth user name):

| Metric | Type | Labels |
|---|---|---|
| `phoenix_monitor_status` | Gauge | `monitor_id`, `monitor_name`, `type` |
| `phoenix_monitor_latency_ms` | Gauge | `monitor_id`, `monitor_name` |
| `phoenix_monitor_cert_days_remaining` | Gauge | `monitor_id`, `monitor_name` |
| `phoenix_heartbeats_total` | Counter | `monitor_id`, `status` |
| `phoenix_notifications_sent_total` | Counter | `provider`, `status` |
| `phoenix_ws_connections_active` | Gauge | — (used by HPA) |
| `phoenix_monitors_active` | Gauge | — |

`phoenix_notifications_sent_total` is registered but not filled yet.

The per-monitor series are built on each scrape from the database
(`services.MonitorMetricsService`), for active monitors only. So they survive a
restart, and a paused, deleted or renamed monitor leaves no series behind. The
heartbeat counter is the exception: each process counts the `heartbeat` events of
the bus from its start.

The process with the HTTP API exposes them: the single pod, or in split mode every
API replica. Workers have no HTTP server. Replicas expose the same monitors, so
queries must take `max by (job, monitor_id, …)` and not the sum.

### Logging

`log/slog` JSON to stdout. Every log entry includes: `time`, `level`, `msg`, `module`, `request_id` (for HTTP), `monitor_id` (for checks).

### Health Endpoints

| Endpoint | Purpose | K8s Probe |
|---|---|---|
| `GET /api/health/live` | Process is alive | livenessProbe |
| `GET /api/health/ready` | DB connected + can serve | readinessProbe |
| `GET /api/health` | Alias of `/api/health/ready` for external uptime checkers | — |

### Tracing (Phase 3)

OpenTelemetry SDK spans: API → WS → worker → checker → notification. Exported to Jaeger/Tempo via OTLP.

---

## 15. Deployment (K8s + Helm)

The optional public-host SSH installer (`probes.sshInstall.enabled`) adds two
API/all-only init containers. One copies the operator's signing seed to private
tmpfs; a separate digest-pinned curl image downloads size- and SHA-256-pinned
release artifacts into per-Pod storage without mounting that seed. Neither is
part of normal hub, worker, or default single-Pod startup. See the
[chart's operator guide](../charts/uptime-phoenix/README.md#prepare-a-public-linux-x86_64-probe-over-ssh-optional).

### Helm Chart Structure

```
charts/uptime-phoenix/
├── Chart.yaml
├── Chart.lock              # pinned optional subchart dependencies
├── charts/
│   └── valkey-*.tgz       # vendored official Valkey subchart
├── values.yaml              # default: single-pod, MariaDB on PVC, embedded frontend
└── templates/
    ├── deployment.yaml      # single pod by default; split when scaling.mode=multi
    ├── service.yaml
    ├── ingress.yaml         # TLS, WS-friendly timeouts
    ├── pvc.yaml             # 10Gi for MariaDB data
    ├── secret.yaml          # DB password, JWT key
    ├── configmap.yaml       # non-secret config
    ├── pdb.yaml             # minAvailable: 1
    ├── _helpers.tpl
    └── tests/
        └── test-connection.yaml
```

### Default `values.yaml`

```yaml
# Default: minimal-dependency, single pod
image:
  repository: ghcr.io/fiztoz/uptime-phoenix
  tag: ""               # empty → Chart.AppVersion
  pullPolicy: IfNotPresent

# Single pod by default
scaling:
  mode: single          # single | multi | sharded

# In-release MariaDB (opt-in). enabled=true deploys a 1-replica, PVC-backed
# MariaDB StatefulSet + Service named <release>-mariadb in this release and
# points DB_DSN at it. Requires database.engine=mariadb, and is mutually
# exclusive with mariadbExternal.host.
# Set enabled=false (and fill mariadbExternal) to use an operator-managed server.
mariadb:
  enabled: false
  auth:
    database: phoenix
    username: phoenix
    password: ""          # empty → reuses rootPassword
  config:
    characterSet: utf8mb4
    collation: utf8mb4_unicode_ci   # the migrations emit no per-table charset
    maxConnections: 200
    innodbBufferPoolSize: 256M
  persistence:
    enabled: true
    size: 10Gi
    storageClass: ""
  rootPassword: ""        # generated + retained via lookup; set it for GitOps

# External MariaDB (when mariadb.enabled=false)
mariadbExternal:
  host: ""
  port: 3306
  database: phoenix
  username: phoenix
  password: ""

# External Redis EventBus (opt-in, only needed for multi-pod modes)
redis:
  enabled: false
  existingSecret: ""       # full redis:// or rediss:// URL
  existingSecretKey: redis-url
  host: ""
  port: 6379
  password: ""

# Official Valkey subchart in this release (also opt-in)
valkey:
  enabled: false
  auth:
    enabled: true
    managedSecret: true
    password: ""           # generated and retained when empty
    usersExistingSecret: "{{ .Release.Name }}-vk-auth"
    aclUsers:
      default:
        permissions: "~* &* +@all"
        passwordKey: default
  dataStorage:
    enabled: true
    requestedSize: 1Gi
  replica:
    enabled: false
    replicas: 2
    persistence:
      size: 1Gi
  networkPolicy:
    ingress:
      - from:
          - podSelector: {}

# Frontend delivery
web:
  split: false           # false = embedded in Go binary; true = separate Deployment

# Ingress
ingress:
  enabled: true
  className: nginx
  host: phoenix.example.com
  tls: true

# Resource limits
resources:
  requests:
    cpu: 100m
    memory: 128Mi
  limits:
    cpu: 1000m
    memory: 512Mi

# Security
podSecurityContext:
  runAsNonRoot: true
  runAsUser: 65532
  readOnlyRootFilesystem: true
  allowPrivilegeEscalation: false

# PDB
podDisruptionBudget:
  minAvailable: 1
```

The optional in-release dependency is the project-owned official Valkey chart.
It uses the official Valkey image, is pinned by `Chart.lock`, and is vendored
into the parent chart so local rendering, packaged releases, and Argo CD do not
need to resolve a dependency at render time. Phoenix generates and retains the
default ACL user's password Secret and wires the Valkey primary Service into
`REDIS_URL`. Standalone and primary-plus-replica modes are supported. An
external Redis-compatible server remains available through `redis.enabled`,
with either host/port/password values or a Secret containing the complete URL.
The two paths are mutually exclusive and both remain disabled by default. GitOps
deployments use `valkey.auth.managedSecret=false` with a pre-created Secret
because offline manifest rendering cannot retain a password through `lookup`.

Config and secrets are injected as env (`configMapKeyRef` / `secretKeyRef`).
The API, worker, and all-in-one Deployments stamp the pod template with
`checksum/config` (hash of the rendered ConfigMap) and `checksum/secret` (hash
of the values that become Secrets — not the rendered Secret templates, which
call `lookup` + `randAlphaNum` and are unstable under Argo CD). Changing those
inputs changes the annotations, so the next Helm/Argo apply rolls the pods.
The optional web Deployment hashes the nginx ConfigMap; cloudflared hashes the
tunnel token. Secrets referenced only via `*.existingSecret` are outside this
mechanism.

### Deployment Commands

```bash
# Default install — zero external dependencies
helm install uptime-phoenix ./charts/uptime-phoenix

# With external MariaDB
helm install uptime-phoenix ./charts/uptime-phoenix \
  --set mariadb.enabled=false \
  --set mariadbExternal.host=mariadb.internal \
  --set mariadbExternal.password=secret

# Scale to multi-pod with the in-release official Valkey subchart
helm upgrade uptime-phoenix ./charts/uptime-phoenix \
  --set mode=split \
  --set database.engine=mariadb \
  --set mariadb.enabled=true \
  --set valkey.enabled=true \
  --set web.split=true

# Use SQLite instead of MariaDB (single-node edge)
helm install uptime-phoenix ./charts/uptime-phoenix \
  --set mariadb.enabled=false \
  --set database.engine=sqlite
```

### Dockerfile (Go binary, CGO-free, embedded frontend)

```dockerfile
# Stage 1: Build frontend
FROM node:22-alpine AS web-builder
WORKDIR /app/web
COPY web/package*.json ./
RUN npm ci
COPY web/ ./
RUN npm run build

# Stage 2: Build Go binary
FROM golang:1.23-alpine AS go-builder
WORKDIR /app
COPY go.* ./
RUN go mod download
COPY . .
COPY --from=web-builder /app/web/dist ./web/dist
RUN CGO_ENABLED=0 GOOS=linux go build -ldflags="-s -w" -o /phoenix ./cmd/app

# Stage 3: Final image (distroless, ~25 MB)
FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=go-builder /phoenix /phoenix
EXPOSE 3000
USER 65532
ENTRYPOINT ["/uptime-phoenix"]
```

### Graceful Shutdown

```go
// cmd/app/main.go
ctx, stop := signal.NotifyContext(context.Background(),
    syscall.SIGINT, syscall.SIGTERM)
defer stop()

go func() {
    if err := e.Start(":3000"); err != nil && !errors.Is(err, http.ErrServerClosed) {
        log.Fatal(err)
    }
}()

<-ctx.Done()
log.Info("shutdown signal received")

// 1. Stop scheduler (no new checks)
// 2. Close WS connections gracefully
// 3. Flush pending events
// 4. Close DB pool
shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
defer cancel()
e.Shutdown(shutdownCtx)
```

---

## Appendix: Go Dependency Manifest

```go.mod (selected)
module phoenix
go 1.23

require (
    github.com/labstack/echo/v4 v4.16.6       // HTTP framework
    github.com/coder/websocket v1.8.13         // WebSocket
    github.com/uptrace/bun v1.2.11             // SQL query builder (MariaDB + SQLite)
    github.com/go-sql-driver/mysql v1.9.0      // MariaDB driver
    modernc.org/sqlite v1.34.0                 // SQLite driver (CGO-free)
    github.com/redis/go-redis/v9 v9.7.0        // Redis (opt-in Phase 2)
    github.com/golang-jwt/jwt/v5 v5.2.1        // JWT auth
    golang.org/x/crypto/bcrypt                 // Password hashing
    github.com/pquerna/otp v1.4.0              // TOTP 2FA
    github.com/coreos/go-oidc/v3 v3.20.0       // OIDC discovery + ID token verify
    golang.org/x/oauth2 v0.36.0                // OIDC Authorization Code flow
    github.com/prometheus-community/pro-bing v0.4.0 // ICMP ping
    github.com/miekg/dns v1.1.63               // DNS queries
    github.com/eclipse/paho.mqtt.golang v1.5.0  // MQTT
    github.com/rabbitmq/amqp091-go v1.10.0       // RabbitMQ AMQP 0-9-1
    github.com/gosnmp/gosnmp v1.39.0           // SNMP
    github.com/docker/docker v27.3.1           // Docker API
    google.golang.org/grpc v1.67.1             // gRPC health
    github.com/tidwall/gjson v1.18.0           // JSON query for HTTP monitors
    github.com/prometheus/client_golang v1.20.0 // /metrics endpoint
    github.com/robfig/cron/v3 v3.0.1           // Cron scheduling
    github.com/caarlos0/env/v11 v11.3.0        // Config from env
    github.com/google/uuid v1.6.0              // UUID generation
    go.mongodb.org/mongo-driver/v2 v2.1.0      // MongoDB connect ping
    github.com/jackc/pgx/v5 v5.7.0             // PostgreSQL connect ping
    github.com/microsoft/go-mssqldb v1.10.0    // SQL Server (MSSQL) connect ping (CGO-free)
    gopkg.in/mail.v2 v2.3.1                    // SMTP email notifications
    github.com/nicksnyder/go-i18n/v2 v2.4.0    // (optional) server-side i18n
)
```

All libraries are **CGO-free** (except MongoDB's optional CSE, which we don't use). The final binary is a single static executable that cross-compiles for `linux/amd64`, `linux/arm64`, and `linux/arm/v7`.

The optional [M8 SSH preflight](multi-region/M8_SSH_PREFLIGHT.md) uses `ssh` and
`ssh/knownhosts` from the already-pinned `golang.org/x/crypto` module (CGO-free;
no new dependency). It implements the discovery-only `ProbeHostInspector` port
and is available through the explicit operator CLI or the default-disabled
[asynchronous admin preflight API](multi-region/M8_ASYNC_PREFLIGHT.md).
`PROBE_SSH_PREFLIGHT_ENABLED` requires `PROBES_ENABLED`; only API/all processes
execute locally admitted jobs. Migration 083 stores secret-free discovery
receipts, never private keys. Database-clock owner/state/deadline fences and
joined cancellation apply; no takeover or automatic credential replay exists.
Compatibility supports Linux amd64/arm64; this does not change other binaries'
cross-compilation targets or implement SSH installation.
The default-disabled [asynchronous admin installer API](multi-region/M8_INSTALL_API.md)
(`PROBE_SSH_INSTALL_ENABLED`, requiring `PROBES_ENABLED`,
`PROBE_STAGE_AUTHORITY_KEY_FILE` and `PROBE_INSTALL_ARTIFACT_DIR`) drives the same
`x/crypto/ssh` sender through one-shot DB admissions (migrations 085/086) and Ed25519
grants verified on the host. It adds no dependency and stores no private key.
The [pinned binary preparation seam](multi-region/M8_PINNED_BINARY_ARTIFACTS.md)
uses only Go stdlib (streaming SHA-256, private files, ELF/build-info readers).
`ProbeBinaryPreparer` returns a private copied snapshot through a port; the
DB-independent `verify-artifact` CLI disposes it before reporting verification.
Version provenance is an explicit trusted operator pin, not inferred linker flags
(which release `-trimpath` builds omit). No download, execution or installer is
introduced. The [Docker metadata prerequisite](multi-region/M8_DIGEST_PINNED_IMAGES.md)
adds the stdlib-only `ProbeImagePreparer` port and DB-independent `verify-image`
CLI: exact trusted index → unique Linux platform manifest → image config digest
binding, with an immutable platform reference. It checks the Dockerfile startup
contract and digest-bound version label, not layer bytes or runtime version.
No registry, Docker daemon, pull or execution is introduced.
The [internal install-intent/resource journal](multi-region/M8_INSTALL_JOURNAL.md)
adds two small ports and a use-case facade over migration 084 on both engines.
Immutable operation/owner/artifact intent and a canonical resource graph use a
fixed 15-minute DB-clock lifetime; one committed attempt per resource requires
committed predecessors. Unknown effects remain unknown; cancellation intent
precedes joined cancellation, and guarded downgrade preserves held/owned work.
`resources_ready` is nonterminal: no installed/success state, executor, endpoint,
cleanup authority, new dependency or feature activation is introduced. Actual
remote installation and authenticated enrollment/config activation remain open.
The [one-shot resource coordinator](multi-region/M8_INSTALL_RUNNER.md) now reuses
this facade for acknowledged Begin/reserve→joined executor→record sequencing,
with bounded durable-state observation and independent completion contexts.
It adds one small executor port, no concrete remote adapter, dependency,
startup/HTTP wiring or installed-success outcome.
The [offline image content verifier](multi-region/M8_IMAGE_CONTENT.md) separately
binds supplied raw/gzip layer bytes and bounded uncompressed diff IDs to the
existing trusted metadata chain. It adds a small port and local
`verify-image-content` command, reusing the metadata and source-opening policy.
It retains/extracts/executes nothing; zstd content refuses without a new dependency.
Digest binding is not rootfs safety, publisher/runtime proof or transferable
verified-byte authority. The separate [local built-image gate](multi-region/M8_IMAGE_CORRESPONDENCE.md)
uses approved public pulls, pinned base references and bounded local OCI exports;
it reuses all three artifact CLIs and checks the actual copied ELF platform.
Its real builds exposed and corrected TARGETARCH defaults overriding BuildKit.
Local build/export evidence does not prove publisher/registry/runtime identity,
merged rootfs safety, remote delivery, installation or activation.
The [private image snapshot seam](multi-region/M8_IMAGE_SNAPSHOT.md) now copies
supplied metadata/ordered compressed layers into trusted local 0700/0400 storage,
then re-runs the same verifier over the private copies. Descriptor-rooted,
context-bound readers expose one bounded bundle; joined disposal refuses
replacement/unknown contents and never recursively removes them. This uses
stdlib `os.Root` with the locked Go toolchain, adds no dependency or network
client, and is neither a complete multiarch OCI layout nor remote transfer or
cleanup authority. Existing verification-only CLIs still retain no content.
The subsequent [closed single-platform archive](multi-region/M8_IMAGE_ARCHIVE.md)
borrows that snapshot, re-verifies its original pinned graph, and streams unique
unchanged blobs into deterministic USTAR. Its generated one-target OCI root has
separate hash/size fields from the original trusted index. Sealed private output
is independently hashed before context-bound reading; this adds no daemon loader,
registry client, remote transfer, publisher/runtime proof or installation wiring.
The [read-only binary staging inspection](multi-region/M8_BINARY_STAGE_INSPECTION.md)
adds a separate systemd intent/marker observation port. Its SSH adapter uses only a
fixed SFTP-v3 read-only subset, numeric destination policy, public-key pins,
client-side bounded size/hash checks and joined local cancellation. It neither
uploads nor executes/deletes files. A `content_matches` observation is not an
atomic snapshot, closed directory graph, host fence, DB grant or cleanup token;
there is no executor, endpoint or startup wiring.
The subsequent [fresh-only local binary writer](multi-region/M8_LOCAL_BINARY_STAGE.md)
materializes verified bytes and the canonical marker beneath a borrowed trusted
parent descriptor, using exclusive creation and fd-relative no-follow operations.
It re-verifies sealed local files and retains all partial effects on uncertainty;
no overwrite, adoption or cleanup. The seal does not assert that the parent is
`/opt`, the identity host, current DB authority, or a host fence. This local effect
is not SSH delivery and remains separate from the resource executor.
Inspection and local writing are locally committed as `ce6e106` (not pushed).
The next [exact-stream receive composition](multi-region/M8_BINARY_STAGE_RECEIVE.md)
prepares raw input for a typed intent, requires unambiguous real outer EOF, closes
and joins the input, then calls that writer once. It adds no framing/identity
codec, new port, process helper or SSH transport. Prepared snapshots are disposed;
post-stage cancellation/cleanup failure is Unknown, never a seal or installed success.
That receive checkpoint is locally committed as `eb0dd00` (not pushed).
The separate [one-shot local process helper](multi-region/M8_BINARY_STAGE_HELPER.md)
adds the config-free `phoenix-probe-admin stage-binary` verb, a strict bounded
14-field frame and inherited trusted directory fd 3. It reuses Receive unchanged,
requires real stdin EOF and joined closure, then closes its parent duplicate before
acknowledging a bounded relative receipt. Pipe input has an owned pollable duplicate
and restored status flags; a two-minute context is not a hard kernel-stop bound.
It accepts no parent pathname/command, never resolves the identity's `/opt` target
or opens the DB, and grants no host/current-resource authority. Preparation uses
the launcher's OS temporary directory, separate from the fd-relative stage. Remote deployment/launch, fencing and installation
remain separate; ordinary SSH invocation does not supply this trusted fd contract.
The inherited-fd helper is locally committed as `718e3b8` (not pushed).
A separate [fixed Linux host-local launcher](multi-region/M8_BINARY_STAGE_HOST_LAUNCHER.md)
adds `stage-binary-host`: effective uid0, retained `/` then literal no-follow `opt`,
live root-owned non-writable directory checks, and owned parent close before receipt.
Its isolated Linux namespace evidence selects a local `/opt` graph, not physical/SSH
host identity, current DB authority, ownership fencing or an applied/installed resource.
That host-local checkpoint is locally committed as `ac9c126` (not pushed).
The subsequent [one-shot pinned SSH sender](multi-region/M8_BINARY_STAGE_SSH_DELIVERY.md)
now delivers the unchanged frame and exact prepared bytes to the trusted,
preinstalled `/usr/local/bin/phoenix-probe-admin stage-binary-host` command.
It borrows the snapshot, owns one reader, checks real EOF/hash/size and closes
that reader before normal channel EOF. A strict intent-bound receipt plus normal
exit0, joined local resources and live context is only an adapter acknowledgment.
All failures from the exec-attempt boundary are Unknown; disconnect can itself
complete remote stdin and cause staging. The sender does not retry, reap remotely,
install the helper or wire into the runner/HTTP/startup. Actual isolated Linux/arm64
OpenSSH effects are verified separately from native race tests. Trusted helper,
root shell/account authorization and current-host fencing remain external or
future requirements; host-key authentication does not establish them.
A subsequent [restricted-key OpenSSH fixture](multi-region/M8_BINARY_STAGE_SSH_AUTHORIZATION.md)
uses native `restrict,command=...` policy with generated controls, not a new wrapper
or production policy installer. Real exec/shell/subsystem replacement, direct TCP
forwarding refusal and privileged-monitor root denial are tested separately from
current DB/host authority. Key possession permits the fixed fresh-staging action;
it does not bind an intent to a live reservation or grant an applied resource.

> **Staged extension:** [M3 completion acceptance](multi-region/M3_COMPLETION_ACCEPTANCE.md) records verified optional probes, atomic configuration, ordered replay/current state, watchdogs, commands/rotation/reset, storage bounds and bounded shutdown. M4 adds supported pull-checker and existing-feature compatibility. [M5 completion](multi-region/M5_COMPLETION.md) adds fleet and regional UI, durable revocation, source ACK and authorized browser events, with overall public coverage. [Implementation status](multi-region/IMPLEMENTATION_STATUS.md) tracks the remaining M6 release validation and controlled activation. Single-pod defaults remain unchanged.
