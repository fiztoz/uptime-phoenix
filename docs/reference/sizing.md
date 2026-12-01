# Hub and MariaDB sizing

This page is for operators who run Uptime Phoenix on MariaDB. It covers when the
defaults are enough, when to raise `innodb_buffer_pool_size`, and which disk
IOPS limits matter.

A small deployment — on the order of 60–100 monitors and a couple of probes in
one environment — does not need the large-fleet host used in production-readiness
testing. It does still need a MariaDB buffer pool well above the engine default
once heartbeat and observation tables grow.

## When the small-deployment path is enough

Use the ordinary all-in-one Compose stack or the in-release MariaDB Helm overlay
(`values-internal-mariadb.yaml` / `make helm-install-mariadb`) when:

- You have about 60–100 monitors, one or two probes, and a single environment.
- You are not running a large assignment set (the readiness tests used 1,000
  assignments across 10 probes at a configured 20 s interval; the observed
  cadence was 20.25 s, arrival 49.4 rows/s).
- You can accept a short outage for upgrades and backups.

In that shape, raise the buffer pool as described below, bind MariaDB to
localhost if you use Compose, and follow [Upgrade from v0.6.2](../how-to/upgrade-from-0.6.2.md)
for the backup-and-rollback path. You do not need provisioned disk IOPS above
the volume baseline unless tables have already grown large or you are planning
for a long hub outage.

## When the large-fleet limits matter

Raise host RAM, the buffer pool, and disk IOPS together when any of these is
true:

- Assignment counts or probe counts approach the 1,000-assignment / 10-probe
  readiness test.
- Observation or outbox tables have grown to millions of rows (a 24 h
  partition in that test queued 3,869,688 rows; about 41 % of the 512 MiB probe
  telemetry cap).
- You need the hub to drain a backlog at least 5× faster than live arrival
  while checks continue.

The default MariaDB buffer pool is 128 MiB. In the 24 h backlog-and-drain test,
that default made about 81 % of hub disk I/O into 16 KiB page reads, pinned a
gp3 volume at its 3,000 IOPS baseline, and limited drain to 4.59× arrival
against a 5× target. After the drain finished, the hub stayed at about 3,000
IOPS under the same 49.4 rows/s load for the 33 minutes observed. That result
was accepted as a known gap; the fix for operators is to size the buffer pool
and the disk, not to lower the drain target.

## MariaDB buffer pool

> [!WARNING]
> Leave `innodb_buffer_pool_size` well above MariaDB's 128 MiB default. A
> practical starting point is about 50–60 % of the RAM available to MariaDB.
> On a shared 4 GiB hub that also runs the app, use about 2 GiB for the pool
> (the conservative end of the 2–2.5 GiB range) so roughly 2 GiB remains for
> the OS, MariaDB overhead, and the application. Restart MariaDB after
> changing it.

The in-release Helm chart already exposes this as
`mariadb.config.innodbBufferPoolSize`. The chart default is `256M`, which is
above the engine default but is **not** 50–60 % of a 4 GiB host, and it sits
under a default MariaDB memory limit of `1Gi`. If you raise the pool above
`256M`, raise `mariadb.resources.limits.memory` above `1Gi` first or the Pod
will be killed.

The repository Compose files pass no server flags, so Compose uses the 128 MiB
engine default until you add one of the snippets below.

### Compose (custom `my.cnf`)

Create `mariadb/99-buffer-pool.cnf` next to `docker-compose.yml`:

```ini
[mysqld]
# Shared 4 GiB hub (app + MariaDB): conservative 2G pool.
innodb_buffer_pool_size = 2G
```

Mount it in the `mariadb` service (both `docker-compose.yml` and
`docker-compose.split.yml` use this service name):

```yaml
services:
  mariadb:
    image: mariadb:11
    volumes:
      - mariadb_data:/var/lib/mysql
      - ./mariadb/99-buffer-pool.cnf:/etc/mysql/conf.d/99-buffer-pool.cnf:ro
```

Equivalent, using a server flag instead of a file:

```yaml
services:
  mariadb:
    image: mariadb:11
    command:
      - --innodb-buffer-pool-size=2G
```

Then recycle only the database (the app will reconnect):

```bash
docker compose up -d mariadb
# or, for the split file:
docker compose -f docker-compose.split.yml up -d mariadb
```

Confirm the value:

```bash
docker compose exec mariadb mariadb -u root -p -e "SHOW VARIABLES LIKE 'innodb_buffer_pool_size';"
# or, for the split file:
docker compose -f docker-compose.split.yml exec mariadb mariadb -u root -p -e "SHOW VARIABLES LIKE 'innodb_buffer_pool_size';"
```

### Helm (in-release MariaDB)

The chart renders `--innodb-buffer-pool-size` from
`mariadb.config.innodbBufferPoolSize` (`charts/uptime-phoenix/templates/_helpers.tpl`).
A change of `mariadb.config` rolls the single MariaDB StatefulSet Pod.

A shared 4 GiB node (app + in-release MariaDB) must keep the MariaDB memory
limit under 4 GiB so the application still fits. The 2G pool is the same
conservative shared-hub value as the Compose example:

```yaml
# custom-values-shared.yaml — 4 GiB node shared with the app
mariadb:
  enabled: true
  config:
    innodbBufferPoolSize: 2G
  resources:
    requests:
      memory: 2.5Gi
    limits:
      memory: 3Gi
```

On a dedicated database node (at least 4 GiB reserved for MariaDB), use a 2G
pool and a 4Gi memory limit:

```yaml
# custom-values-dedicated.yaml — dedicated DB node
mariadb:
  enabled: true
  config:
    innodbBufferPoolSize: 2G
  resources:
    requests:
      memory: 3Gi
    limits:
      memory: 4Gi
```

```bash
# Same release and namespace as `make helm-install-mariadb`.
export NAMESPACE=uptime-phoenix
export RELEASE=uptime-phoenix
helm upgrade "$RELEASE" ./charts/uptime-phoenix \
  --namespace "$NAMESPACE" \
  --reuse-values \
  -f custom-values-shared.yaml
```

Or, on a first install with the in-release overlay (shared-node example):

```bash
helm upgrade --install "$RELEASE" ./charts/uptime-phoenix \
  --namespace "$NAMESPACE" --create-namespace \
  -f charts/uptime-phoenix/values-internal-mariadb.yaml \
  --set mariadb.config.innodbBufferPoolSize=2G \
  --set mariadb.resources.requests.memory=2.5Gi \
  --set mariadb.resources.limits.memory=3Gi
```

If MariaDB is external to the chart, set `innodb_buffer_pool_size` on that
server the same way you would for any MariaDB 11 instance. The chart cannot
tune an external server.

## Disk IOPS and instance limits

Size the hub disk and the instance's EBS (or equivalent) allowance as separate
caps. In the drain test the binding limit was the volume, not the instance:

| Limit | Ceiling in the test | Observed during the 24 h drain | Binding? |
|---|---|---|---|
| gp3 volume IOPS (baseline) | 3,000 | Flat at 3,000–3,010 IOPS for about 6 h, disk idle about 0.2 % | Yes |
| gp3 volume throughput (baseline) | 125 MB/s | 54–57 MB/s (about 45 %) | No |
| Instance EBS baseline (2 vCPU, 4 GiB class used in the test) | 3,600 IOPS / 78.75 MB/s | Demand stayed below baseline (I/O credit balances at 99 %) | No, but this is the next cap |
| Hub CPU | 2 vCPU | Mean about 40 % during the drain; 5-minute max 89.1 % | Not sustained |

Raising only the volume IOPS without raising the instance allowance, or
raising the instance size without raising the 128 MiB buffer pool, does not
remove the cap. Throughput headroom on gp3 was not the problem.

> [!NOTE]
> These ceilings come from one AWS gp3 volume at the 3,000 IOPS / 125 MB/s
> baseline, attached to a 2 vCPU / 4 GiB hub. Other clouds and disk types have
> different baseline IOPS. The operator question is the same: after the working
> set no longer fits in the buffer pool, ingest becomes random 16 KiB reads and
> will sit at whatever IOPS ceiling you actually have.

## Known limitations

The v0.6.4 production-readiness campaign accepted the following as known gaps
(the numeric targets were not changed). See also the Known limitations section
in [CHANGELOG.md](../../CHANGELOG.md).

| Item | Target | Result |
|---|---|---|
| 24 h backlog drain rate | ≥ 5× arrival | 4.59× (226.6 rows/s vs arrival 49.4 rows/s), limited by the 3,000 IOPS volume plus the 128 MiB pool |
| Regional DOWN detection (one of four probes) | ≤ 44 s | 45.6 s. The monitors were configured at a 20 s interval; the observed cadence was 20.25 s. With that cadence and a 4 s timeout, the worst case from check phase alone is 2×(20.25+4) = 48.5 s |
| WebSocket p95 during a 1 h drain | < 1 s | 6.71 s |
| Control API p95 / assignment.replace p95 / WebSocket p95 during a 20 min drain | < 1 s for control and WebSocket; assignment.replace was measured at 4.42 s | 2.68 s / 4.42 s / 7.06 s |
| Hub CPU during the 1 h drain | < 70 % | 70.8 % |

The drain-time latency and CPU figures were measured at the 1,000-assignment
scale, not on a 60-monitor deployment. The 45.6 s detection miss is a check-phase
effect and can appear on a small regional deployment with a similar cadence and
timeout.

A connected 1,000-assignment window on the same hub passed: completeness 100 %,
ingest p95 0.38 s, control p95 45.8 ms, WebSocket p95 0.829 s, hub CPU 55.7 %.
