# Uptime Phoenix Helm Chart

A self-hosted, K8s-native, minimal-dependency monitoring tool. The default `helm install` produces a single-pod deployment with SQLite, embedded frontend, and zero external services.

> **Install guides:** [Helm & Argo CD](../../docs/guides/helm-and-argocd.md) ·
> [Docker / GHCR](../../docs/guides/docker-ghcr.md) · [binaries](../../docs/guides/binaries.md)

## Quick Start

### From GHCR

```bash
helm upgrade --install uptime-phoenix \
  oci://ghcr.io/fiztoz/charts/uptime-phoenix \
  --version 0.5.0 \
  --namespace uptime-phoenix --create-namespace
```

### From a git checkout

```bash
helm install uptime-phoenix ./charts/uptime-phoenix
helm install uptime-phoenix ./charts/uptime-phoenix -f my-values.yaml
helm upgrade uptime-phoenix ./charts/uptime-phoenix
```

## Configuration

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| `image.tag` | string | `""` (`.Chart.AppVersion`) | App image tag (mode=all). Empty uses the chart's `appVersion` |
| `api.image.repository` | string | `ghcr.io/fiztoz/uptime-phoenix-api` | Truly-split API image (mode=api/split). Empty falls back to `image.repository` |
| `api.image.tag` | string | `""` (`image.tag` → `.Chart.AppVersion`) | API image tag. Empty falls back to `image.tag`, then the chart's `appVersion` |
| `api.image.pullPolicy` | string | `""` (`image.pullPolicy`) | API pull policy. Empty falls back to `image.pullPolicy` |
| `worker.image.repository` | string | `ghcr.io/fiztoz/uptime-phoenix-worker` | Truly-split worker image (mode=worker/split). Empty falls back to `image.repository` |
| `worker.image.tag` | string | `""` (`image.tag` → `.Chart.AppVersion`) | Worker image tag. Empty falls back to `image.tag`, then the chart's `appVersion` |
| `worker.image.pullPolicy` | string | `""` (`image.pullPolicy`) | Worker pull policy. Empty falls back to `image.pullPolicy` |
| `web.image.tag` | string | `""` (`.Chart.AppVersion`) | Split-web image tag. Empty uses the chart's `appVersion` |
| `outbound.allowedCIDRs` | list | `[]` | `OUTBOUND_ALLOWED_CIDRS`: internal CIDRs/IPs that monitors and notifications owned by **non-admin** users may reach. Admin-owned ones need no entry; link-local and cloud metadata stay blocked for everyone. See docs/RUNBOOK.md "Outbound guard" |
| `database.engine` | string | `sqlite` | `sqlite` (default, zero-dep) or `mariadb` |
| `database.pool.maxOpenConns` | int | `10` | MariaDB max open connections **per process** (`DB_MAX_OPEN_CONNS`; ignored for SQLite) |
| `database.pool.maxIdleConns` | int | `2` | MariaDB idle connections kept in the pool (`DB_MAX_IDLE_CONNS`) |
| `database.pool.connMaxIdleSeconds` | int | `30` | Close idle MariaDB connections after this many seconds (`DB_CONN_MAX_IDLE_SECONDS`) |
| `database.pool.connMaxLifetimeSeconds` | int | `300` | Recycle MariaDB connections after this many seconds (`DB_CONN_MAX_LIFETIME_SECONDS`) |
| `database.persistence.enabled` | bool | `true` | Enable PVC for `/data` in `mode: all` (SQLite DB file); API/worker/split modes use their configured database and do not create this claim |
| `database.persistence.size` | string | `1Gi` | PVC size for all-in-one data |
| `mariadb.enabled` | bool | `false` | Deploy an in-release, PVC-backed MariaDB (StatefulSet + Service). Requires `database.engine=mariadb` and is mutually exclusive with `mariadbExternal.host` |
| `mariadb.rootPassword` | string | `""` | Root password. Empty generates one and retains it across upgrades via the release Secret; **must** be set for render-only GitOps |
| `mariadb.auth.database` / `mariadb.auth.username` | string | `phoenix` / `phoenix` | Database and user the image bootstraps and that the Phoenix DSN connects as |
| `mariadb.persistence.enabled` | bool | `true` | PVC-backed data directory. `false` requires `mariadb.allowEphemeralData=true` and loses all data on every Pod restart |
| `mariadb.persistence.size` | string | `10Gi` | MariaDB PVC size |
| `mariadb.persistence.storageClass` | string | `""` | StorageClass for the MariaDB PVC (e.g. `longhorn`) |
| `mariadb.persistence.resourcePolicy` | string | `keep` | `keep` adds `helm.sh/resource-policy` so `helm uninstall` leaves the database claim behind; `delete` restores the destructive default |
| `mariadb.config.collation` | string | `utf8mb4_unicode_ci` | Server collation — the migrations emit no per-table charset, so this is what every table gets |
| `mariadb.config.maxConnections` | int | `200` | Server `max-connections`; keep above the sum of every Phoenix process pool |
| `mariadb.service.port` | int | `3306` | In-release MariaDB port (also used by the DSN and NetworkPolicy) |
| `scaling.mode` | string | `single` | `single` \| `multi` \| `sharded` |
| `hpa.enabled` | bool | `false` | Create the API HPA (CPU via metrics-server). Ignored when `mode=worker`. |
| `hpa.wsConnections.enabled` | bool | `false` | Add `phoenix_ws_connections_active` (needs `custom.metrics.k8s.io` / prometheus-adapter) |
| `config.env` | list | `[]` | More env vars for Phoenix. In `split` mode the worker gets them too, except those that only the web API uses (listed in `values.yaml`) |
| `prometheus.podMonitor.enabled` | bool | `false` | Scrape `/metrics` of the pods with the API through the Prometheus Operator |
| `prometheus.apiKey` | string | `""` | API key for that scrape: created by an administrator, with the `metrics` scope |
| `redis.enabled` | bool | `false` | Connect Phoenix to an external Redis-compatible server |
| `redis.existingSecret` | string | `""` | Secret containing a complete `redis://` or `rediss://` URL |
| `redis.existingSecretKey` | string | `redis-url` | Key containing the URL in `redis.existingSecret` |
| `redis.host` | string | `""` | External Redis hostname when no existing Secret is used |
| `redis.port` | int | `6379` | External Redis port |
| `redis.password` | string | `""` | External Redis password |
| `valkey.enabled` | bool | `false` | Deploy the official Valkey subchart and wire Phoenix to it |
| `valkey.auth.enabled` | bool | `true` | Enable Valkey ACL authentication |
| `valkey.auth.managedSecret` | bool | `true` | Generate and retain the Valkey password Secret |
| `valkey.dataStorage.requestedSize` | string | `1Gi` | Standalone Valkey PVC size |
| `valkey.replica.enabled` | bool | `false` | Enable a primary plus persistent Valkey replicas |
| `probes.enabled` | bool | `false` | Remote-probe hub mode: renders `PROBES_ENABLED` + `PROBE_SECRET_KEY_FILE` on API and worker roles (`MODE` still limits background work to workers). Off by default — no probe wiring is rendered at all |
| `probes.secretName` | string | `""` | Existing Secret holding the installation key. **Required** when `probes.enabled=true`; the render fails without it. The chart never generates or stores the key |
| `probes.secretKey` | string | `installation-key` | Key inside that Secret; it becomes the mounted file name at `/etc/uptime-phoenix/probe-key/` |
| `web.split` | bool | `false` | Split frontend to separate Deployment (opt-in) |
| `ingress.enabled` | bool | `true` | Enable Ingress with nginx WS timeout annotations |
| `cloudflareTunnel.enabled` | bool | `false` | Run a `cloudflared` Deployment to expose Uptime Phoenix via a Cloudflare named tunnel (no inbound ingress) |
| `cloudflareTunnel.image.repository` | string | `cloudflare/cloudflared` | cloudflared image |
| `cloudflareTunnel.image.tag` | string | `2024.12.2` | Pinned cloudflared tag |
| `cloudflareTunnel.replicas` | int | `2` | Connector replicas (2 = HA; Cloudflare load-balances) |
| `cloudflareTunnel.token` | string | `""` | Inline connector token (templated into a Secret by the chart) |
| `cloudflareTunnel.existingSecret` | string | `""` | Reference an existing Secret holding the token instead of `token` |
| `cloudflareTunnel.secretKey` | string | `token` | Key within the Secret holding the token |
| `cloudflareTunnel.extraArgs` | list | `[]` | Extra flags for `cloudflared tunnel run` |
| `cloudflareTunnel.resources` | object | requests/limits | CPU/memory for the connector |
| `resources` | object | requests/limits | CPU/memory requests and limits |
| `podSecurityContext` | object | nonroot + readOnlyRootFS | Security settings (enforced) |
| `config.logLevel` | string | `info` | Log level |
| `config.host` | string | `0.0.0.0` | Listen host |
| `config.port` | int | `3000` | Listen port |
| `config.jwtExpireHours` | int | `24` | JWT expiration |
| `secret.jwt` | string | `""` | Stable signing key (≥32 bytes, e.g. `openssl rand -base64 48`) supplied directly through protected values; mutually exclusive with `secret.existingSecret` |
| `secret.existingSecret` | string | `""` | Stable pre-created JWT signing Secret; safer alternative to an inline value for GitOps flows |
| `secret.existingSecretKey` | string | `jwt-secret` | Key within `secret.existingSecret` |
| `config.totpIssuer` | string | `Phoenix` | TOTP issuer name |
| `extensions` | list | `[]` | Optional iframe plugins. Empty = no extra Deployments, catalogue is `[]` |
| `extensions[].id` | string | — | DNS-1123 label (required) |
| `extensions[].title` | string | — | Sidebar label (required) |
| `extensions[].path` | string | — | Clean same-origin Ingress path + iframe `src`; must start with one `/`, contain no query or fragment, and not collide with Phoenix routes |
| `extensions[].image` | string | — | Operator-supplied plugin image (required) |
| `extensions[].pullPolicy` | string | `IfNotPresent` | Image pull policy |
| `extensions[].port` | int | `80` | Container / Service port |
| `extensions[].replicas` | int | `1` | Replica count |
| `extensions[].resources` | object | `{}` | Optional CPU/memory |
| `extensions[].api.enabled` | bool | `false` | Enable signed programmatic access through the release's extension Service |
| `extensions[].api.mcpPath` | string | `""` | Optional MCP route within the extension, such as `/mcp` |
| `extensions[].api.maxRequestBytes` | integer | `10485760` | Maximum request body from 1 byte to 64 MiB |
| `extensions[].identityExistingSecret` | string | `""` | Pre-created Secret containing this extension's signing key |
| `extensions[].identitySecretKey` | string | `ext-<id>-identity-secret` | Key inside the pre-created Secret |
| `extensions[].identitySecret` | string | `""` | Explicit chart-managed signing key, at least 32 bytes |
| `extensions[].env` | list | `[]` | Extra env vars |
| `extensions[].envFromSecret` | string | `""` | Optional Secret; all keys injected as env |
| `extensions[].database.secretName` | string | `""` | Optional Secret mounted as `DATABASE_DSN` (never Phoenix's `DB_DSN`) |
| `extensions[].database.secretKey` | string | `dsn` | Key within `database.secretName` |

Env vars exposed to container: `DB_ENGINE`, `DB_DSN`, `JWT_SECRET` (auto-generated for Helm CLI, supplied by `secret.jwt`, or read from `secret.existingSecret`), `JWT_EXPIRE_HOURS`, `TOTP_ISSUER`, `HOST`, `PORT`, `LOG_LEVEL`, `PHOENIX_EXTENSIONS` (internal JSON catalogue of sidebar metadata and opt-in gateway coordinates, sourced from the managed Secret), and optional `REDIS_URL`. `DB_DSN` is read from the chart-managed Secret's `db-dsn` key, **not** a ConfigMap; chart upgrades remove the old ConfigMap field. Protect the GitOps values and Helm release records too: a Secret reference in the Pod does not erase credentials supplied as inline values upstream.

## Usage Examples

### Default single-pod SQLite (recommended for Phase 1)

```bash
helm install uptime-phoenix ./charts/uptime-phoenix
# Results in: 1 Deployment, 1 PVC (/data), embedded SPA, in-process EventBus
```

### MariaDB mode (opt-in)

Two ways to run on MariaDB. Either way Phoenix needs a server that already has
the database and user — the app runs migrations but never `CREATE DATABASE`.

**In-release MariaDB** — the chart deploys a single-replica, PVC-backed
MariaDB next to Phoenix and wires the DSN to it automatically:

```bash
helm install uptime-phoenix ./charts/uptime-phoenix \
  --set database.engine=mariadb \
  --set mariadb.enabled=true \
  --set mariadb.persistence.storageClass=longhorn
# Results in: + 1 StatefulSet, 1 Service, 1 PVC (10Gi), all owned by this release
```

What you get:

- `<release>-mariadb:3306` Service + a 1-replica StatefulSet (the data dir lives
  on an RWO volume, so exactly one Pod may own it).
- A dedicated PVC (`<release>-mariadb`) rather than a `volumeClaimTemplate`, so
  `helm uninstall` cannot silently delete your monitoring history and a chart
  upgrade never orphans the claim.
- First-boot bootstrap of the `phoenix` database and user via the image's
  `MARIADB_DATABASE` / `MARIADB_USER` / `MARIADB_PASSWORD` entrypoint vars.
- Server flags that match what the migrations expect: `utf8mb4` /
  `utf8mb4_unicode_ci`, `--default-time-zone=+00:00` (AGENTS.md rule 6 —
  `heartbeats.time` is a second-precision TIMESTAMP and Phoenix stores UTC
  wall-clock), `--skip-name-resolve`, and `--max-connections`.
- `mariadb.config.innodbBufferPoolSize` (default `256M`) is passed as
  `--innodb-buffer-pool-size`. That is above MariaDB's 128 MiB engine default
  but is not 50–60 % of a typical hub's RAM. If you raise the pool above
  `256M`, also raise `mariadb.resources.limits.memory` above the default
  `1Gi`, or the MariaDB Pod will be killed. See
  [Hub and MariaDB sizing](../../docs/reference/sizing.md).
- `healthcheck.sh --connect --innodb_initialized` for readiness and a
  `startupProbe` that covers cold start (datadir init + 94 migrations).
- Every Phoenix Pod (all-in-one, api, worker) gates on an **authenticated**
  `SELECT 1` against the database before starting — see the caveat below.

Password handling: with `mariadb.rootPassword` empty, the chart generates one,
stores it in the release Secret (`mariadb-root-password`, `mariadb-password`)
and reuses it on every `helm upgrade` via `lookup`. That retention is critical:
MariaDB creates its user table **only on an empty data directory**, so a
re-generated password would never reach the running datadir and Phoenix would
fail to authenticate. Render-only GitOps controllers (Argo CD `helm template`)
have no `lookup`, so they **must** provide `mariadb.rootPassword` from a
protected values source.

Backups and maintenance become local: `cronJobs.backup.enabled=true`,
`cronJobs.partition.enabled=true` and `cronJobs.rollup.enabled=true` all
connect as root through the release Secret. (They resolve `mariadb-dump` vs
`mysqldump` at runtime — `mariadb:11` ships only the new names, so the old
hardcoded `mysqldump` produced an empty backup and a `Complete` Job.)

The partition job keeps a partition for each of the next three months and drops
months older than `cronJobs.partition.retentionMonths`. The schema brings
partitions up to June 2027. Enable the job before July 2027: later checks go to
the open last partition, and the first run then has to copy them, which blocks
writes until it is done. Without the job nothing fails, but that partition grows
until `HEARTBEAT_RETENTION_DAYS` limits it.

The hub computes the rollups itself. `cronJobs.rollup` is optional and writes the
same values for the last three whole minutes, hours and days.

`mariadb.persistence.resourcePolicy=keep` (default) puts
`helm.sh/resource-policy: keep` on the claim, so `helm uninstall` removes the
workloads but **not** the database. Reinstalling then needs the original
credential, because the Secret was deleted while the datadir kept it: pass
`mariadb.rootPassword` explicitly, or delete the claim first for a clean slate.

**External MariaDB** — leave `mariadb.enabled=false` and point at a
operator-managed server:

```bash
helm install uptime-phoenix ./charts/uptime-phoenix \
  --set database.engine=mariadb \
  --set mariadbExternal.host=mariadb.example.com \
  --set mariadbExternal.username=phoenix \
  --set mariadbExternal.database=phoenix \
  --set mariadbExternal.password='<password>'
```

### Upgrading a release that already used `mariadb.enabled=true`

Before this feature, `mariadb.enabled=true` rendered a PVC and a DSN pointing at
`<release>-mariadb`, but **no MariaDB existed** — Phoenix crash-looped. The flag
now deploys the server. Two consequences when you upgrade such a release:

- The Phoenix Pod no longer mounts the MariaDB PVC (it was an unused volume
  that would have contended for the RWO volume during a rollout).
- If you had also set `mariadbExternal.host`, the render now fails: choose
  either in-release or external, not both.

### Multi-pod scaling with in-release Valkey

A checked-in production overlay enables split API + sharded workers + Valkey.
By default it expects an **external** shared MariaDB (`mariadbExternal.*`); set
`mariadb.enabled=true` with `mariadbExternal.host` empty to let the chart run
MariaDB inside the release instead.

```bash
helm upgrade --install uptime-phoenix ./charts/uptime-phoenix \
  -n uptime-phoenix --create-namespace \
  -f charts/uptime-phoenix/values-production-split.yaml \
  --set ingress.host=uptime.example.com \
  --set config.publicUrl=https://uptime.example.com \
  --set mariadbExternal.host=mariadb.example.svc.cluster.local \
  --set mariadbExternal.password='<app-user-password>'
```

Minimal `--set` form of the same topology:

```bash
helm upgrade --install uptime-phoenix ./charts/uptime-phoenix \
  --set mode=split \
  --set database.engine=mariadb \
  --set mariadbExternal.host=mariadb.example.svc.cluster.local \
  --set valkey.enabled=true \
  --set worker.replicas=3 \
  --set worker.shards.enabled=true
```

This deploys authenticated, persistent Valkey from the project-owned official
subchart. For standard Helm installs, Phoenix generates and retains an ACL
password Secret, and both the Valkey pod and Phoenix reference that Secret
without putting the password in a Deployment manifest. Customize the subchart
under `valkey.*`, for example `valkey.dataStorage.requestedSize=5Gi`. Set
`valkey.replica.enabled=true` for a primary plus replicas; Phoenix continues to
use the primary Service. The default Valkey NetworkPolicy allows clients from
the release namespace.

For GitOps rendering, use a pre-created or externally managed Secret so a
renderer without cluster `lookup` access cannot generate a new password. The
Secret must contain the default user's password under key `default`:

```yaml
valkey:
  enabled: true
  auth:
    managedSecret: false
    usersExistingSecret: phoenix-valkey-auth
```

To use an external Redis server instead, keep `valkey.enabled=false` and enable
the external path:

```bash
helm upgrade --install uptime-phoenix ./charts/uptime-phoenix \
  --set redis.enabled=true \
  --set redis.host=redis.example.internal \
  --set redis.password='<password>'
```

For production credentials, prefer a pre-created Secret containing the full
URL so the password does not appear in Helm arguments or values:

```bash
kubectl create secret generic phoenix-redis \
  --from-literal=redis-url='rediss://default:<password>@redis.example.internal:6379/0'
helm upgrade --install uptime-phoenix ./charts/uptime-phoenix \
  --set redis.enabled=true \
  --set redis.existingSecret=phoenix-redis
```

`valkey.enabled` and `redis.enabled` are mutually exclusive.

### Ingress with custom host

The chart includes `nginx.ingress.kubernetes.io/proxy-read-timeout: "3600"` for long-lived WebSocket connections.

### Expose Uptime Phoenix via Cloudflare Tunnel

Run a `cloudflared` connector that dials out to Cloudflare and tunnels traffic to
the in-cluster Uptime Phoenix Service — no public Ingress controller, LoadBalancer, or
inbound ports required. Cloudflare terminates TLS, so you normally disable the
chart's Ingress.

1. **Create a named tunnel** in the Cloudflare Zero Trust dashboard
   (*Networks → Tunnels → Create a tunnel → Cloudflared*), or via CLI:

   ```bash
   cloudflared tunnel login
   cloudflared tunnel create phoenix
   ```

2. **Add a Public Hostname route** pointing at the Uptime Phoenix Service, e.g.
   service `http://<release>-api:3000` (split mode) or `http://<release>:3000`
   (single-pod mode). The dashboard then shows the connector **token**.

3. **Set values and install/upgrade:**

   ```bash
   helm upgrade --install uptime-phoenix ./charts/uptime-phoenix \
     --set ingress.enabled=false \
     --set cloudflareTunnel.enabled=true \
     --set cloudflareTunnel.token='<your-connector-token>'
   ```

   Prefer a pre-created Secret? Skip `token` and reference it:

   ```bash
   kubectl create secret generic my-cf-tunnel --from-literal=token='<token>'
   helm upgrade --install uptime-phoenix ./charts/uptime-phoenix \
     --set ingress.enabled=false \
     --set cloudflareTunnel.enabled=true \
     --set cloudflareTunnel.existingSecret=my-cf-tunnel
   ```

The connector reads the token via the `TUNNEL_TOKEN` env var; no certificates or
config files are mounted. Set `cloudflareTunnel.replicas=2` (the default) for HA.

### Sidebar extensions (optional)

`extensions: []` by default — no extra Deployments and an empty `PHOENIX_EXTENSIONS`
catalogue. Each item is a separate Deployment + ClusterIP Service + Ingress
`Prefix` path (inserted after `/api` and `/ws`, before `/`).

Phoenix gates the sidebar entries and the `GET /api/extensions` catalog behind the
per-user **View extensions** capability (`Settings → Users → Access`; admins always
see extensions). The iframe launches through `GET /api/extensions/:id/frame`
(same gates), which redirects into the plugin path.

Set `extensions[].api.enabled: true` only for a receiver that validates Phoenix
identity tokens. Phoenix derives its destination from the chart's Service name,
release namespace, extension port and base path. A gateway-enabled extension
receives `PHOENIX_IDENTITY_SECRET` and its own `PHOENIX_EXTENSION_ID`.
The Phoenix API or all-in-one container receives the same key through
`PHOENIX_EXT_IDENTITY_<ID>` (uppercase, hyphens converted to underscores).
Keep independent keys per extension. The worker and split web workloads have
no signing-key references. With NetworkPolicy enabled, a nonstandard gateway
port is opened only from Phoenix API pods to that extension's pods.

**Key management and rotation.** Helm CLI generates a random 48-character
key on first install and retains the existing Secret key on upgrade. Supply
a versioned `identityExistingSecret` when rendering offline, including Argo CD,
because Helm's `lookup` has no cluster connection there. Each external key
must contain at least 32 bytes. Rotating an explicit `identitySecret`, or
changing the external Secret name or key, rolls the API and the affected
extension. If you update an external Secret's bytes in place, restart both
Deployments to reload their environment. Allow for a brief authentication
failure while the two workloads switch keys. Keep independent values for
browser launch tickets and programmatic identity tokens.

Phoenix never puts an extension credential in the `/frame` redirect. The retired
`extensions[].uiToken` field is rejected because a durable shared secret in a
browser-visible URL can be retained after Phoenix access is revoked. The plugin's
direct Ingress path is served by its own Deployment, not proxied through Phoenix,
so private plugins must enforce their own user-aware authentication and
authorization at that path.

The plugin **image is operator-supplied**. This chart does not ship plugin
images, does not run `CREATE USER` / SQL, and does not mount Phoenix's `DB_DSN`.
Provision any dedicated database user and Secret yourself, then point
`database.secretName` at it (`DATABASE_DSN`).

Readiness defaults to `GET /health/ready` on the plugin port. Override with
`readinessPath` if the image serves a different probe.

The sidebar icon is **not** extracted from the container image (Helm cannot
do that). The plugin must serve a same-origin file. Default is
`GET {path}/icon.svg` (for `path: /storage` that is `/storage/icon.svg`).
Override with `icon` if the image uses another path (`/storage/favicon.ico`).
If the file is missing, the admin UI falls back to a generic plug icon.

```yaml
extensions:
  - id: ecs-usage
    title: Storage
    path: /storage
    image: ghcr.io/myteam/ecs-usage:1.2.3
    port: 80
    database:
      secretName: ecs-usage-dsn
      secretKey: dsn
```

Paths must not equal or nest under reserved Phoenix routes (`/api`, `/ws`,
`/dashboard`, `/insights`, `/monitors`, `/alerts`, `/notifications`,
`/escalation-policies`, `/maintenance`, `/status-pages`, `/incidents`,
`/backup`, `/settings`, `/login`, `/docs`, `/extensions`). Duplicate `id` or
`path` values fail the render.

Cloudflare Tunnel users must add each extension path (e.g. `/storage`) as a
Public Hostname route themselves — the chart only wires cluster Ingress.

### Remote probes (multi-region hub)

Off by default. Enabling renders the probe configuration and shared
installation key on API and worker roles. API replicas need it for fleet
management and enrollment; only `worker`/`all` processes own background
connector sessions.

```bash
# The installation key is operator-owned; the chart never generates it.
# See docs/multi-region/KEY_PROVISIONING.md for provisioning and permissions.
kubectl create secret generic phx-probe-key \
  --from-file=installation-key=/path/to/installation.key

helm upgrade uptime-phoenix ./charts/uptime-phoenix --reuse-values \
  --set probes.enabled=true \
  --set probes.secretName=phx-probe-key
```

- Enabling without `probes.secretName` **fails the render loudly** — the
  process refuses to boot with `PROBES_ENABLED` and no `PROBE_SECRET_KEY_FILE`.
- The key mounts read-only at `/etc/uptime-phoenix/probe-key/installation-key`
  (`probes.secretKey` changes the file name).
- Registration, enrollment and recovery stay operator actions; see
  `docs/multi-region/M2_OPERATOR_GUIDE.md` and
  `docs/multi-region/M4_DEPLOYMENT_COMPAT.md`. The same assertions run in
  `make helm-validate` (`scripts/helm-probes-check.sh`).

#### Prepare a public Linux x86_64 probe over SSH (optional)

**Use a chart revision containing this feature. The already published chart 0.6.4
does not implement it.** Keep your working Helm values; add
[`values-probe-ssh-public-amd64.yaml`](values-probe-ssh-public-amd64.yaml) as
the **last** values file (in Argo CD: `spec.source.helm.valueFiles`, relative
to the chart). Chart **0.6.9** defaults to the verified **v0.6.8 Linux amd64** helper
and probe pins; omit the `release` block unless overriding both artifacts.
You do not need a PVC or another Secret for artifacts.

1. In the release namespace, keep the original `phx-probe-key` /
   `installation-key`. Supply a separate existing `phx-probe-stage` Secret with
   `stage.key` (exactly 32 raw bytes). The chart never creates or rotates either.
   Back them up securely; do not paste key material into values.
2. Remove manual probe installer / policy entries from `config.env`. Do **not**
   set `PROBE_ENDPOINT_POLICY_FILE`: the public-only default is intentional.
   Permit API Pod HTTPS egress to GitHub Releases (including release-asset
   redirects), API → target SSH (normally TCP 22) and hub → target probe listener
   (normally TCP 8443). If using egress NetworkPolicies, add destination-specific
   allows; this overlay does not broaden them.
3. Render with your real base values followed by the overlay, review the diff,
   then sync. API/all Pods privately copy the stage key to tmpfs and download
   the two pinned release files into a per-Pod emptyDir (~96 MiB for this profile).
   Allow for that ephemeral storage on **each** API replica. Failure of HTTPS,
   size or SHA-256 verification stops the init container; a Pod will not
   start an API with unverified files. The app mounts both directories read-only. Workers receive only the
   installation key; they never mount the signer or run the downloader.
4. With **chart 0.6.7 and app 0.6.7 or later**, wait for the API rollout to be
   Ready, then open **Probes → Set up probe**. The init container
   writes `setup-profile.json` only after verifying both downloads. The hub
   reads it from the read-only artifact mount, so the operator sees the actual
   versions and architecture and never types hashes or byte counts. Verify the
   SSH host fingerprint out of band on a trusted console, use a dedicated
   deployment key, then follow **Prepare host → Install runtime → Activate and enroll**.
   Use **Host already prepared** to skip the password step, or **Resume an install**
   with an operation ID to read an existing receipt without submitting it again.
   Activation creates the registration; do not create one separately.

   The published chart 0.6.5 and app 0.6.4 do not include this guided flow. Their
   independent pinned admin APIs remain supported. Skip the incomplete chart
   0.6.6 release: its matching application images were not published. See the
   [bootstrap contract](../../docs/multi-region/M8_HOST_BOOTSTRAP.md).

**Custom listen port.** With chart **0.6.9** and app **0.6.8**, Linux amd64
installs need no release overrides. If you pinned `probes.sshInstall.release`
to 0.6.4 in your own values, remove that override to inherit the defaults.
For a different **remote** architecture or an explicit version override, set
both `helper.{sha256,bytes}` and `probe.{sha256,bytes}` from the corresponding
published assets (example for 0.6.8, Linux amd64):

```sh
gh release view v0.6.8 --repo fiztoz/uptime-phoenix --json assets \
  --jq '.assets[] | select(.name == "phoenix-probe-admin_0.6.8_linux_amd64" or .name == "uptime-phoenix-probe_0.6.8_linux_amd64") | [.name, .size, .digest] | @tsv'
```

Use the 64 hex characters after `sha256:`. Wait for the API rollout, then use
**Prepare host** to install the matching helper before choosing the listen port.
An old helper rejects the custom-port request. Allow the hub to connect to that
port; upgrading the chart alone does not change an existing VM's listener.

Turning off `probes.sshInstall.enabled` removes installer wiring on rollout;
leave `probes.enabled` on to keep existing probe connections. Nothing uninstalls
a remote host. Private endpoint policy is outside this public profile.

#### Docker installation (opt-in)

In **Probes → Set up probe → Installation method**,
choose **Systemd service** (default) or **Docker container**. The hub never pulls
a mutable image or asks the browser for a digest. To enable Docker, set
`probes.sshInstall.dockerArtifactClaim` to an **existing**, readable PVC in the
same namespace. At the volume root, stage both:

- `uptime-phoenix-probe_<release.version>_oci/blobs/sha256/`, containing the
  pinned index blob and its manifest, config and layers for the remote Linux
  architecture; see the [Docker install contract](../../docs/multi-region/M8_DOCKER_INSTALL.md).
- `setup-docker.json`, a JSON object with `repository` (fully qualified,
  without a tag), `index_sha256` (64 lowercase hex digits from the trusted
  release), and `index_size` (exact positive integer byte count). Version and
  architecture come from the same staged setup profile as the helper.

The API pod mounts these inputs read-only. A rollout loads and verifies the image
before advertising it; install verifies it again. A configured but invalid Docker
profile fails startup rather than silently switching to systemd. The remote host needs Docker
Engine running and the configured host port reachable from the hub. Without the
optional profile, Docker is shown as unavailable and systemd still works. This
choice installs a new container; it does not replace or upgrade a running one.

### Application data claims when upgrading split deployments

Only `mode: all` mounts the application `<fullname>-data` claim at `/data`.
API, worker and split modes no longer render that unused claim, so a
`WaitForFirstConsumer` StorageClass can complete Helm readiness. The separate
MariaDB persistence settings still control its database claim.

Before upgrading an existing non-all release, inspect any old `-data` claim.
It may contain data retained from a previous all-in-one installation. Back it
up and preserve it with `helm.sh/resource-policy: keep` or the corresponding
GitOps retention policy before upgrading; otherwise Helm or a pruning
controller may remove a claim that disappears from the rendered manifest.
Changing the mode or database engine does not transfer SQLite data to MariaDB.

## Verification

```bash
helm lint charts/uptime-phoenix
helm template charts/uptime-phoenix --set scaling.mode=single
helm template charts/uptime-phoenix --set scaling.mode=multi \
  --set redis.enabled=true --set redis.host=redis.example.internal
helm template charts/uptime-phoenix --set mode=api --set hpa.enabled=true
helm template charts/uptime-phoenix --set valkey.enabled=true
helm template uptime-phoenix charts/uptime-phoenix \
  --set extensions[0].id=ecs-usage \
  --set extensions[0].title=Storage \
  --set extensions[0].path=/storage \
  --set extensions[0].image=example.com/ecs-usage:1
```

All produce valid Kubernetes manifests. Reserved extension paths (`/api`,
`/dashboard`, …) fail `helm template` at render time.

## Notes

- Default values satisfy the **Minimal-Dependency Principle**: `helm install` works with no external DB/Redis.
- The optional dependency is the project-owned
  [official Valkey chart](https://github.com/valkey-io/valkey-helm), pinned in
  `Chart.lock` and vendored for reproducible/offline rendering.
- `readOnlyRootFilesystem: true` + `emptyDir` for `/tmp` for Go runtime temps.
- PDB `minAvailable: 1` on the Deployment.
- Health probes: `/api/health/live` and `/api/health/ready`.
- API, worker, and all-in-one pod templates include `checksum/config` and
  `checksum/secret` so an Argo CD sync / `helm upgrade` that changes a
  chart-managed ConfigMap or Secret rolls those pods. See
  [Helm & Argo CD](../../docs/guides/helm-and-argocd.md#configmap--secret-changes-restart-api-and-worker).

## License

MIT — see the [LICENSE](../../LICENSE) file at the repository root.


### First multi-region upgrade from 0.4.x

Use matched candidate chart/API/worker/probe versions for the M6 rehearsal.
Before the first 0.5 schema upgrade, stop **all** old API/all-in-one and worker
pods (and pause GitOps reconciliation/HPA that would recreate them). Migration
050 copies the outbox; migration locking does not quiesce existing application
writers. Back up MariaDB and the installation key and verify restoration on a
disposable database before changing the live schema. Do not use a UI export as
an SQL downgrade or erase the migration ledger to retry an upgrade.

With old writers stopped, start one new API (or all-in-one) pod, observe successful
migration and authenticated API readiness, then scale the new API/worker fleet.
Each MariaDB startup holds a connection-scoped database lock through migration
and ledger commit, so concurrent new replicas wait and re-read committed state.
The `startupProbe` allows 180 checks at ten-second intervals (30 minutes) before
liveness takes over. Size this budget and the Helm/GitOps rollout timeout from
your measured populated rehearsal; exceeding it is an investigation signal.
After all workers run the candidate, activate one probe/monitor and verify the
canary before broader activation. See [operator requirements](../../docs/multi-region/M6_OPERATOR_REQUIREMENTS.md).
