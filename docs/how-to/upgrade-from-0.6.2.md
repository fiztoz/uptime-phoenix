# Upgrade from v0.6.2 to v0.6.4

This is the direct path from a running v0.6.2 install to v0.6.4, with a full
database backup and a restore-based rollback.

The production-readiness campaign included an in-place upgrade from published
v0.6.2 to the v0.6.4 candidate: the old process stopped, the new process reached
`/api/health/ready`, pending migrations were applied, and the monitor list and
pre-cut heartbeats were unchanged. Downtime in that test was 0.59 s on a small
data set (20 monitors, 717 heartbeats). A production-size migration rehearsal
on a production-like disk was not run. Treat 0.59 s as evidence that the jump is
straightforward on a small database, not as a promise for a large `heartbeats`
table.

> [!WARNING]
> The configuration export at `/api/backup/export` is **not** a disaster-recovery
> backup. It does not include users, API keys, sessions, raw heartbeats, or
> history. Rollback is: restore the pre-upgrade **database** backup as a unit,
> then start the v0.6.2 image again. Do not run `*.down.sql` files, and do not
> delete rows from `_migrations`.

Git tags include a leading `v` (`v0.6.2`, `v0.6.4`). Container images and the
Helm `image.tag` value do not: `ghcr.io/fiztoz/uptime-phoenix:0.6.4`. That
matches the release workflow (`scripts/release/image-tags.sh` prints
`<image>:<version>` from a version string without a leading `v`; the git tag
is `v<version>`). The `v0.6.4` git tag and the `0.6.4` GHCR images are
published with the release. Until they exist, `git checkout v0.6.4` and
`docker pull …:0.6.4` will fail; the tested candidate was `v0.6.4-rc.4`. This
page is written for the published v0.6.4 artifacts.

Helm examples use the release and namespace from `make helm-install-mariadb`.
Set them once and reuse them:

```bash
export NAMESPACE=uptime-phoenix
export RELEASE=uptime-phoenix
# Selects app Deployments only. The in-release MariaDB StatefulSet uses
# app.kubernetes.io/name=uptime-phoenix-mariadb (see phoenix.mariadb.selectorLabels
# in charts/uptime-phoenix/templates/_helpers.tpl).
export APP_SELECTOR="app.kubernetes.io/instance=${RELEASE},app.kubernetes.io/name=uptime-phoenix"
```

## 1. Before you start

1. Read the [v0.6.4 release notes](../../CHANGELOG.md) and the MariaDB
   migration files added after v0.6.2
   (`internal/adapters/repository/mariadb/migrations/`). The `v0.6.2` tag
   contains 89 `*.up.sql` files, ending at
   `089_probe_docker_host_actions.up.sql`. Current `main` and the `v0.6.4-rc.4`
   tag contain 94, adding these five files that a v0.6.4 process applies at
   startup, before it reports ready:

   - `090_totp_replay_state.up.sql`
   - `091_probe_last_contact.up.sql`
   - `092_probe_reported_queue.up.sql`
   - `093_alert_initial_notified.up.sql`
   - `094_settle_orphaned_aggregate_attempts.up.sql`
2. Take a **full MariaDB backup or storage snapshot** (next section). Optionally
   also export configuration as a second artifact, using [RUNBOOK §1](../RUNBOOK.md#1-configuration-backup-and-restore-drill).
3. Record readiness and the running version:

```bash
export PHOENIX_URL=https://phoenix.example.com   # or http://localhost:3000

curl --fail-with-body --silent --show-error "$PHOENIX_URL/api/health/ready"
curl --fail-with-body --silent --show-error "$PHOENIX_URL/api/health/live" | python3 -m json.tool
```

4. In split mode, check that MariaDB (and Redis) are healthy. Only one process
   may run migrations; the worker must stay behind the API readiness gate
   (`api-ready-gate` in `docker-compose.split.yml`, or the chart equivalent).
5. Stop the app **before** starting the new image. The migration runner is not
   concurrency-safe, and an `ALTER TABLE` on a large table can stall every
   reader and writer if an old process still holds a metadata lock. See
   [RUNBOOK §2.1](../RUNBOOK.md#21-before-the-rollout).

> [!NOTE]
> Monitoring pauses while the app is stopped. On a small deployment that is
> usually brief. SQLite upgrades always need this downtime; this page assumes
> MariaDB, which is what v0.6.2 production installs should already be using.

## 2. Full database backup

Pick the shape you actually run. All three recipes use the same dump flags as
the chart's backup CronJob: `mariadb-dump --single-transaction --routines --triggers`
(MariaDB 11 ships `mariadb-dump`; `mysqldump` may be absent).

### Compose (all-in-one or split)

The database service is named `mariadb` in both `docker-compose.yml` and
`docker-compose.split.yml`. The app service is `uptime-phoenix` (all-in-one) or
`uptime-phoenix-api` and `uptime-phoenix-worker` (split).

```bash
umask 077
# Stop the app so the dump is taken at a quiet point. Leave MariaDB running.
docker compose stop uptime-phoenix
# split: docker compose -f docker-compose.split.yml stop uptime-phoenix-api uptime-phoenix-worker

# Load Compose secrets if you keep them in .env next to the compose file.
# The repo gitignores `.env` and `.env.*`. The root password variable is
# MARIADB_ROOT_PASSWORD, as in docker-compose.yml.
set -a
[ -f .env ] && . ./.env
set +a

mkdir -p backups
ts=$(date -u +%Y%m%dT%H%M%SZ)
out="backups/phoenix-${ts}.sql.gz"
part="backups/.phoenix-${ts}.sql.part"

# MYSQL_PWD keeps the password out of the process argv. The official MariaDB 11
# client may require --skip-ssl against a Compose server that has no TLS.
docker compose exec -T -e MYSQL_PWD="$MARIADB_ROOT_PASSWORD" mariadb \
  mariadb-dump -u root --skip-ssl --single-transaction --routines --triggers phoenix \
  > "$part"

grep -q 'CREATE TABLE' "$part"
gzip -c "$part" > "$out"
gzip -t "$out"
rm -f "$part"
ls -l "$out"
```

For the split file, add `-f docker-compose.split.yml` to every `docker compose`
command.

### Helm (in-release MariaDB)

If `cronJobs.backup.enabled=true` (it is on in
`values-internal-mariadb.yaml`, off in the chart defaults), run a one-shot Job
from the CronJob:

```bash
# stop the app first; leave the in-release MariaDB StatefulSet running
kubectl scale deployment -n "$NAMESPACE" --selector="$APP_SELECTOR" --replicas=0
kubectl wait pod -n "$NAMESPACE" --selector="$APP_SELECTOR" --for=delete --timeout=5m

kubectl create job -n "$NAMESPACE" --from=cronjob/${RELEASE}-backup ${RELEASE}-backup-pre-upgrade
kubectl wait job/${RELEASE}-backup-pre-upgrade -n "$NAMESPACE" --for=condition=complete --timeout=30m
```

The Job writes `/backup/phoenix-<timestamp>.sql.gz` on the backup PVC and
refuses to keep a dump that contains no `CREATE TABLE`. Copy that file off the
cluster before you continue.

If the backup CronJob is not enabled, dump from the MariaDB Pod (the StatefulSet
sets `MARIADB_ROOT_PASSWORD` and `MARIADB_DATABASE`):

```bash
kubectl exec -n "$NAMESPACE" sts/${RELEASE}-mariadb -c mariadb -- \
  bash -lc 'export MYSQL_PWD="$MARIADB_ROOT_PASSWORD"
    mariadb-dump -u root --skip-ssl --single-transaction --routines --triggers "$MARIADB_DATABASE"' \
  > backups/phoenix-pre-upgrade.sql

grep -q 'CREATE TABLE' backups/phoenix-pre-upgrade.sql
gzip -c backups/phoenix-pre-upgrade.sql > backups/phoenix-pre-upgrade.sql.gz
gzip -t backups/phoenix-pre-upgrade.sql.gz
```

Adjust the StatefulSet name if you set `mariadb.fullnameOverride`.

### Optional: configuration export

Follow [RUNBOOK §1](../RUNBOOK.md#1-configuration-backup-and-restore-drill) to
write `phoenix-backup.json`. Keep it as a second artifact. Do not use import as
the rollback path: import is merge-only and creates new entities.

## 3. Deploy v0.6.4

### Compose, images from GHCR

The repository `docker-compose.yml` and `docker-compose.split.yml` files have a
`build:` key and no `image:` key, so `docker compose pull` will not fetch the
published GHCR image. Add an override that sets the image (and clears `build`
so `up` does not rebuild). See also [Docker images from GHCR](../guides/docker-ghcr.md).

> [!NOTE]
> That guide is still written around the 0.3.5 tags. Use the 0.6.4 override
> snippets below for this upgrade, not the image pins in the guide.

Keep the existing MariaDB volume (`mariadb_data`).

`compose.v0.6.4.yaml` (all-in-one):

```yaml
services:
  uptime-phoenix:
    image: ghcr.io/fiztoz/uptime-phoenix:0.6.4
    pull_policy: always
    build: !reset
```

```bash
docker compose -f docker-compose.yml -f compose.v0.6.4.yaml pull uptime-phoenix
docker compose -f docker-compose.yml -f compose.v0.6.4.yaml up -d uptime-phoenix
docker compose -f docker-compose.yml -f compose.v0.6.4.yaml logs --tail=100 uptime-phoenix
```

`compose.v0.6.4.split.yaml`:

```yaml
services:
  uptime-phoenix-api:
    image: ghcr.io/fiztoz/uptime-phoenix-api:0.6.4
    pull_policy: always
    build: !reset
  uptime-phoenix-worker:
    image: ghcr.io/fiztoz/uptime-phoenix-worker:0.6.4
    pull_policy: always
    build: !reset
```


```bash
docker compose -f docker-compose.split.yml -f compose.v0.6.4.split.yaml pull
docker compose -f docker-compose.split.yml -f compose.v0.6.4.split.yaml up -d uptime-phoenix-api
# the api-ready-gate service must complete before the worker starts
docker compose -f docker-compose.split.yml -f compose.v0.6.4.split.yaml up -d uptime-phoenix-worker
docker compose -f docker-compose.split.yml logs --tail=100 uptime-phoenix-api
```

### Compose, build from a git checkout

```bash
git fetch --tags
git checkout v0.6.4

docker compose build --pull uptime-phoenix
docker compose up -d uptime-phoenix
docker compose logs --tail=100 uptime-phoenix
```

> [!WARNING]
> The all-in-one Compose service is `uptime-phoenix`. There is no service named
> `phoenix`. See [RUNBOOK §2.2](../RUNBOOK.md#22-pull-and-deploy).

### Helm

Pull the immutable image first so a missing tag fails before the rollout, then
upgrade the release. This matches [RUNBOOK §2.2](../RUNBOOK.md#22-pull-and-deploy):

```bash
export PHOENIX_IMAGE=ghcr.io/fiztoz/uptime-phoenix
export PHOENIX_TAG=0.6.4
docker pull "$PHOENIX_IMAGE:$PHOENIX_TAG"

# charts/uptime-phoenix/Chart.yaml is still version/appVersion 0.6.2;
# --set image.tag=0.6.4 overrides the fallback and rolls the app onto 0.6.4.
helm upgrade "$RELEASE" ./charts/uptime-phoenix \
  --namespace "$NAMESPACE" \
  --reuse-values \
  --set image.repository="$PHOENIX_IMAGE" \
  --set image.tag="$PHOENIX_TAG" \
  --set image.pullPolicy=Always

# if you scaled to 0 in section 2, the upgrade recreates the workloads;
# confirm replica counts afterwards
kubectl rollout status deployment -n "$NAMESPACE" \
  --selector="$APP_SELECTOR" \
  --timeout=5m
```

Uptime Phoenix applies pending embedded migrations during startup, before it
reports ready. Do not start two new migration owners at the same time.

## 4. Verify

```bash
curl --fail-with-body --retry 30 --retry-delay 2 --retry-all-errors \
  "$PHOENIX_URL/api/health/ready"

curl --fail-with-body --silent --show-error \
  "$PHOENIX_URL/api/health/live" \
  -o phoenix-health-live.json

export PHOENIX_EXPECTED_VERSION="${PHOENIX_TAG:-0.6.4}"
python3 - "$PHOENIX_EXPECTED_VERSION" <<'LIVECHECK'
import json
import sys

with open("phoenix-health-live.json", encoding="utf-8") as source:
    live = json.load(source)
print(json.dumps(live, indent=2))
if live.get("status") != "alive":
    raise SystemExit("liveness status is not alive")
if live.get("version") != sys.argv[1]:
    raise SystemExit(
        f"version mismatch: expected {sys.argv[1]!r}, got {live.get('version')!r}"
    )
LIVECHECK
```

Set `PHOENIX_EXPECTED_VERSION` to the exact build stamp if it differs from the
image tag (an unstamped local build reports `"version": "dev"`). Then log in,
confirm the dashboard receives new heartbeats over WebSocket, and send one
known-good notification test.

If you use remote probes, they must still be able to enroll. A test upgrade had
to reissue probe tokens after the 10-minute token TTL expired during the
upgrade window; that is an operator-ordering issue, not a data-loss issue.

## 5. Rollback

The runtime applies `*.up.sql` only. It does not execute `*.down.sql`. Those
files are for development and are not the supported incident path
([RUNBOOK §3](../RUNBOOK.md#3-migration-rollback-policy)).

If the new process fails to become ready, or you need to go back to v0.6.2:

1. Stop every new-version process. Do not start more of them.
2. Keep the application and database logs. Note the last row in `_migrations`.
3. Restore the pre-upgrade database backup **as a unit** (next snippets).
4. Start the v0.6.2 image against that restored database.
5. Check `/api/health/ready`, `/api/health/live`, login, heartbeat recording,
   and live WebSocket updates before you reopen traffic.

> [!WARNING]
> Restore the pre-upgrade dump **before** starting v0.6.2. The downgrade guard
> that refuses to start when the schema is newer than the binary (`database
> schema is newer than this binary`, PR
> [#255](https://github.com/fiztoz/uptime-phoenix/pull/255), first shipped in
> `v0.6.4-rc.1`) is **not** in v0.6.2 or v0.6.3. Those older binaries will boot
> against the migrated schema. Only v0.6.4 and later refuse. Do not delete
> `_migrations` rows to get past the guard on a current build.

### Compose restore

Stop the app, restore the dump, then start the published v0.6.2 image with an
override so `up -d` does not rebuild from the current tree. Check out
`v0.6.2` and rebuild only if you are not using the GHCR image.

`compose.v0.6.2.yaml` (all-in-one):

```yaml
services:
  uptime-phoenix:
    image: ghcr.io/fiztoz/uptime-phoenix:0.6.2
    pull_policy: always
    build: !reset
```

`compose.v0.6.2.split.yaml`:

```yaml
services:
  uptime-phoenix-api:
    image: ghcr.io/fiztoz/uptime-phoenix-api:0.6.2
    pull_policy: always
    build: !reset
  uptime-phoenix-worker:
    image: ghcr.io/fiztoz/uptime-phoenix-worker:0.6.2
    pull_policy: always
    build: !reset
```

```bash
docker compose stop uptime-phoenix

set -a
[ -f .env ] && . ./.env
set +a

# General restore: drop and recreate the database, then load the dump.
# mariadb-dump also emits DROP TABLE IF EXISTS, so loading over the migrated
# schema is safe for this upgrade's 090–094 files, but DROP/CREATE is the
# reliable general step.
docker compose exec -T -e MYSQL_PWD="$MARIADB_ROOT_PASSWORD" mariadb \
  mariadb -u root --skip-ssl -e "DROP DATABASE IF EXISTS phoenix; CREATE DATABASE phoenix;"
gunzip -c backups/phoenix-YYYYMMDDThhmmssZ.sql.gz \
  | docker compose exec -T -e MYSQL_PWD="$MARIADB_ROOT_PASSWORD" mariadb \
      mariadb -u root --skip-ssl phoenix

docker compose -f docker-compose.yml -f compose.v0.6.2.yaml pull uptime-phoenix
docker compose -f docker-compose.yml -f compose.v0.6.2.yaml up -d uptime-phoenix
```

```bash
# split (Compose project name uptime-phoenix-split):
docker compose -f docker-compose.split.yml stop uptime-phoenix-api uptime-phoenix-worker

set -a
[ -f .env ] && . ./.env
set +a

docker compose -f docker-compose.split.yml exec -T -e MYSQL_PWD="$MARIADB_ROOT_PASSWORD" mariadb \
  mariadb -u root --skip-ssl -e "DROP DATABASE IF EXISTS phoenix; CREATE DATABASE phoenix;"
gunzip -c backups/phoenix-YYYYMMDDThhmmssZ.sql.gz \
  | docker compose -f docker-compose.split.yml exec -T -e MYSQL_PWD="$MARIADB_ROOT_PASSWORD" mariadb \
      mariadb -u root --skip-ssl phoenix

docker compose -f docker-compose.split.yml -f compose.v0.6.2.split.yaml pull
docker compose -f docker-compose.split.yml -f compose.v0.6.2.split.yaml up -d uptime-phoenix-api
# the api-ready-gate service must complete before the worker starts
docker compose -f docker-compose.split.yml -f compose.v0.6.2.split.yaml up -d uptime-phoenix-worker
```

If the dump was taken after you had already stopped the app, this is enough. If
you are unsure the dump is complete, restore a storage snapshot of the
`mariadb_data` volume instead.

### Helm restore

Stop the app, load the dump into the in-release MariaDB, then redeploy the
v0.6.2 image. There is no restore CronJob in the chart; use a client against
the existing MariaDB Service:

```bash
kubectl scale deployment -n "$NAMESPACE" --selector="$APP_SELECTOR" --replicas=0
kubectl wait pod -n "$NAMESPACE" --selector="$APP_SELECTOR" --for=delete --timeout=5m

kubectl exec -n "$NAMESPACE" sts/${RELEASE}-mariadb -c mariadb -- \
  bash -lc 'export MYSQL_PWD="$MARIADB_ROOT_PASSWORD"; mariadb -u root --skip-ssl -e "DROP DATABASE IF EXISTS $MARIADB_DATABASE; CREATE DATABASE $MARIADB_DATABASE;"'
gunzip -c backups/phoenix-pre-upgrade.sql.gz \
  | kubectl exec -n "$NAMESPACE" -i sts/${RELEASE}-mariadb -c mariadb -- \
      bash -lc 'export MYSQL_PWD="$MARIADB_ROOT_PASSWORD"; mariadb -u root --skip-ssl "$MARIADB_DATABASE"'

helm upgrade "$RELEASE" ./charts/uptime-phoenix \
  --namespace "$NAMESPACE" \
  --reuse-values \
  --set image.tag=0.6.2 \
  --set image.pullPolicy=Always
```

To rebuild from git instead of the published image, check out the `v0.6.2` tag.

> [!NOTE]
> Session JWTs are signed with `JWT_SECRET` and are not stored in the database.
> Restoring the database does not end existing sessions if the secret is
> unchanged. The restored database also brings back API keys as they were at
> backup time, including any you revoked later. If the rollback follows a
> suspected compromise, deploy a new `JWT_SECRET` and revoke keys again — see
> [RUNBOOK §1](../RUNBOOK.md#1-configuration-backup-and-restore-drill).

## 6. After a successful upgrade

- Keep the pre-upgrade dump until you are satisfied with v0.6.4.
- If you have not already, set `innodb_buffer_pool_size` as described in
  [Hub and MariaDB sizing](../reference/sizing.md). Compose still ships the
  128 MiB engine default; the Helm chart default is 256 MiB and should be
  raised on a host with more RAM (raising it above 256 MiB also requires a
  MariaDB memory limit above the chart's default `1Gi`).
- Read the known-limitations note in the [v0.6.4 release notes](../../CHANGELOG.md)
  (drain rate at the large-fleet IOPS cap, drain-time API/WebSocket latency,
  one regional DOWN detection at 45.6 s versus 44 s, and issue #256). Those do
  not block a 60–100 monitor upgrade from v0.6.2.
