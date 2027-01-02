# Uptime Phoenix Operations Runbook

This runbook covers the current all-in-one and split deployments. Commands use
`https://phoenix.example.com` and a Helm release named `phoenix`; replace them with the
real values. Read `docs/DEPLOYMENT_MODES.md` before changing deployment shape.

## 1. Configuration backup and restore drill

Uptime Phoenix's backup API exports restorable application configuration. It includes proxy
passwords, notification tokens/webhooks, push tokens, and status-page password hashes.
Treat the file as a credential bundle: create it on an encrypted operator workstation,
restrict its permissions, never commit it, and delete it according to the secret-handling
policy after the drill.

It is not a full disaster-recovery backup. It is scoped to configuration owned by the
authenticated administrator; it does not aggregate other users' configuration. With more
than one administrator, each of them exports their own file. Two kinds of items come along
whoever created them, because the exported monitors need them: the folders that hold them,
and the escalation policies assigned to them or to those folders. Notification channels and
proxies of another administrator hold credentials and are never in the file. The export
names them in `not_included`, together with status pages that show none of the exported
monitors and the number of monitors that belong to other users; the import returns the same
list.

The file does not contain users, API keys, passkey credentials, sessions, raw heartbeats,
aggregate history, email addresses of status page subscribers, the keys of config-as-code
items, or every install-wide record. Use a MariaDB backup/storage snapshot or a copy of the
SQLite database for full recovery.

**Multi-region installs:** since backup document version 2 the export also carries
remote probe identity metadata (never credentials) and each monitor's complete
assignment set. Restored probe identities are created **disabled pending
reenrollment** and an unrestorable assignment set is never silently rerouted to the
local scheduler — see [backup/config acceptance](multi-region/M4_BACKUP_CONFIG.md).
The alert channels and lost-connection settings of those probes are in the file too. They
are restored on the probe with the same key, also while it is disabled. A probe that
already has such settings keeps them, and a key that is not registered is reported.
When restoring a hub database rather than the JSON backup, follow the restored-hub
procedure in [lifecycle/recovery contracts](multi-region/M4_LIFECYCLE_RECOVERY.md),
including re-running clear history for monitors cleared after the backup's timestamp
and reconciling stream cursors before resuming workers.

**User sessions after a hub database restore.** Session JWTs are signed with
`JWT_SECRET` and are not stored in the database, so restoring the database does not
end them. If the restored hub runs with the same `JWT_SECRET`, which is the usual
case, a session issued before the restore stays valid until it expires
(`JWT_EXPIRE_HOURS`, 24 by default), as long as the restored account has the password
the session was opened under. The restored database also brings back the API
keys that existed at backup time, including any revoked after it.

If the restore follows a suspected compromise or credential leak:

1. Deploy a new `JWT_SECRET` (`openssl rand -base64 48`) to every hub process before
   it serves traffic. This ends every existing session; all users sign in again.
2. Revoke API keys again that were revoked after the backup was taken.

The first-user `setup_token` is derived from `JWT_SECRET`, so rotating the secret also
changes it. It only matters on an install with no users.

### 1.1 Acquire an admin session token

The backup routes require a session JWT for an administrator. The following avoids putting
the password directly in the `curl` command line:

```bash
umask 077
export PHOENIX_URL=https://phoenix.example.com
read -r -p 'Admin username: ' PHOENIX_ADMIN_USERNAME
read -r -s -p 'Admin password: ' PHOENIX_ADMIN_PASSWORD
python3 - "$PHOENIX_ADMIN_USERNAME" "$PHOENIX_ADMIN_PASSWORD" > phoenix-login-request.json <<'PY'
import json
import sys

json.dump({"username": sys.argv[1], "password": sys.argv[2]}, sys.stdout)
PY
unset PHOENIX_ADMIN_PASSWORD

curl --fail-with-body --silent --show-error \
  -H 'Content-Type: application/json' \
  --data-binary @phoenix-login-request.json \
  "$PHOENIX_URL/api/auth/login" \
  -o phoenix-login-response.json
```

For an account without TOTP, extract the token:

```bash
export PHOENIX_TOKEN="$(python3 -c 'import json; print(json.load(open("phoenix-login-response.json"))["token"])')"
```

If the response contains `"requires_2fa": true`, exchange its ticket for a token:

```bash
read -r -p 'TOTP code: ' PHOENIX_TOTP_CODE
python3 - "$PHOENIX_TOTP_CODE" > phoenix-2fa-request.json <<'PY'
import json
import sys

with open("phoenix-login-response.json", encoding="utf-8") as source:
    ticket = json.load(source)["ticket"]
json.dump({"ticket": ticket, "token": sys.argv[1]}, sys.stdout)
PY
unset PHOENIX_TOTP_CODE

curl --fail-with-body --silent --show-error \
  -H 'Content-Type: application/json' \
  --data-binary @phoenix-2fa-request.json \
  "$PHOENIX_URL/api/auth/verify-2fa" \
  -o phoenix-session.json

export PHOENIX_TOKEN="$(python3 -c 'import json; print(json.load(open("phoenix-session.json"))["token"])')"
```

Remove the temporary login documents after the token has been extracted:

```bash
rm -f phoenix-login-request.json phoenix-login-response.json phoenix-2fa-request.json phoenix-session.json
```

### 1.2 Export and inspect

```bash
umask 077
curl --fail-with-body --silent --show-error \
  -H "Authorization: Bearer $PHOENIX_TOKEN" \
  "$PHOENIX_URL/api/backup/export" \
  -o phoenix-backup.json

python3 -m json.tool phoenix-backup.json > /dev/null
python3 - phoenix-backup.json <<'PY'
import json
import sys

with open(sys.argv[1], encoding="utf-8") as source:
    document = json.load(source)
print("version:", document["version"])
for field in (
    "proxies",
    "notifications",
    "tags",
    "monitor_groups",
    "monitors",
    "status_pages",
    "incidents",
    "maintenance_windows",
    "escalation_policies",
    "probe_alert_channels",
    "probe_connection_alerts",
):
    print(f"{field}: {len(document.get(field, []))}")
for item in document.get("not_included", []):
    print(f"NOT INCLUDED {item['kind']}: {item.get('name') or item.get('count')}: {item['reason']}")
PY
```

Copy `phoenix-backup.json` to a fresh, isolated Uptime Phoenix installation running the same or a
newer compatible release. Do not drill by importing it back into production: import is
merge-only and creates new entities rather than overwriting or deleting existing ones.

### 1.3 Import into the drill target

Set `PHOENIX_URL` and acquire `PHOENIX_TOKEN` for an administrator on the isolated target,
then run:

```bash
curl --fail-with-body --silent --show-error \
  -X POST \
  -H "Authorization: Bearer $PHOENIX_TOKEN" \
  -H 'Content-Type: application/json' \
  --data-binary @phoenix-backup.json \
  "$PHOENIX_URL/api/backup/import" \
  -o phoenix-import-summary.json

python3 -m json.tool phoenix-import-summary.json
python3 - phoenix-import-summary.json <<'PY'
import json
import sys

with open(sys.argv[1], encoding="utf-8") as source:
    summary = json.load(source)
for item in summary.get("adjusted", []):
    print(f"CHANGED {item.get('kind')}: {item.get('name') or item.get('id') or '-'}: {item.get('reason')}")
skipped = summary.get("skipped", [])
if skipped:
    for item in skipped:
        print(
            f"SKIPPED {item.get('kind')}: "
            f"{item.get('name') or item.get('id') or '-'}: {item.get('reason')}"
        )
    raise SystemExit("restore drill incomplete: imported document contains skipped items")
print("restore drill import reported no skipped items")
PY
```

Open the target UI and effect-check at least one item of every exported kind: monitor target
and advanced fields, nested group placement, proxy credentials, monitor and folder
notification attachments, escalation policies and their assignments, tags, status-page
monitor order and access, incidents with their timelines, and maintenance assignments. A successful HTTP status alone does not prove the relationships
were restored.

Source IDs in the JSON are references, not stable destination IDs. Import creates fresh IDs
and remaps group parents, monitor groups/proxies, tags, notification links, status-page
links, incidents, and maintenance assignments. Tags may be reused by name and status-page
slugs may gain a suffix on collision. The status page's singular `custom_domain` field is
deliberately cleared on import to avoid uniqueness collisions; separately exported CNAME
aliases are recreated and may be reported as skipped. Compare content and relationships,
never numeric IDs. Review every entry in `skipped` before calling the drill successful.

One bad value does not stop a restore. Names that are too long, negative retry counts, an
unknown time zone and a proxy host saved as a URL are changed to the closest value that
works and listed in `adjusted`. An item without such a value, like a maintenance window that
can never start, is left out and listed in `skipped`. A monitor whose folder or proxy is
missing is still created, at the top level or without a proxy, and listed there as well.

## 2. Upgrade procedure

For a direct jump from v0.6.2 to v0.6.4, including a full database backup and
restore-based rollback, see [Upgrade from v0.6.2](how-to/upgrade-from-0.6.2.md).
The steps below are the general procedure for any release.

### 2.1 Before the rollout

1. Read the release notes and migration files between the deployed and target versions.
2. Take a full database backup or storage snapshot. The configuration export above is useful
   as a second artifact but is not a replacement for the database backup.
3. Record the current readiness and version:

```bash
export PHOENIX_URL=https://phoenix.example.com
curl --fail-with-body --silent --show-error "$PHOENIX_URL/api/health/ready"
curl --fail-with-body --silent --show-error "$PHOENIX_URL/api/health/live" | python3 -m json.tool
```

4. In split mode, verify MariaDB and Redis are healthy. Keep one migration-owning API pod
   during the schema transition; the migration runner is not concurrency-safe. Workers must
   remain behind the API readiness gate.
5. **Stop every old pod before an upgrade that alters a large table** (any release whose
   migrations `ALTER TABLE heartbeats` or another large table, such as `037`). An `ALTER TABLE`
   must wait until no other session holds the table's metadata lock. While it waits, MariaDB
   queues **every new reader and writer** of that table behind it. One long-running dashboard
   query or open transaction in an old pod therefore stalls all heartbeat reads and writes. In
   the local rehearsal, a 30 s held read stalled every heartbeat writer and reader for about 20 s.
   The chart's `RollingUpdate` (`maxUnavailable: 0`) keeps old pods serving during the new
   pod's migration, so scale them to 0 first:

```bash
# Same release and namespace as `make helm-install-mariadb`. The name label
# limits the wait to app pods; the in-release MariaDB StatefulSet uses
# app.kubernetes.io/name=uptime-phoenix-mariadb.
export NAMESPACE=uptime-phoenix
export RELEASE=uptime-phoenix
export APP_SELECTOR="app.kubernetes.io/instance=${RELEASE},app.kubernetes.io/name=uptime-phoenix"
kubectl scale deployment -n "$NAMESPACE" --selector="$APP_SELECTOR" --replicas=0
kubectl wait pod -n "$NAMESPACE" --selector="$APP_SELECTOR" --for=delete --timeout=5m
# then run the helm upgrade in 2.2, and check the replica counts after the rollout
```

   With Compose, `docker compose stop uptime-phoenix` (and any worker) before `up -d`. Expect downtime
   for the length of the migration. Monitoring pauses while the pods are down.

   As a safety net, the runner caps each lock wait at `DB_MIGRATION_LOCK_WAIT_SECONDS` (default
   10 s, maximum 300) and retries the statement up to `DB_MIGRATION_LOCK_ATTEMPTS` times
   (default 6, maximum 30, backoff 2 s → 30 s). Other sessions then queue for at most one cap
   at a time, not for as long as the blocker runs. If every attempt times out, startup fails
   with `migration lock wait exhausted` and the pod restarts. The cap does not replace this
   step. An online `ALTER` that has done its work still needs the lock at the end. If it times
   out there, MariaDB rolls the `ALTER` back and the retry repeats the whole table rebuild or
   index build.

   That cap applies only to statement lock waits (`lock_wait_timeout` and
   `innodb_lock_wait_timeout`) after the runner already holds the advisory migration lock.
   `GET_LOCK` itself can still wait up to 30 minutes for that advisory lock, so two migrators
   do not interleave. The 10 s cap does not shorten the `GET_LOCK` wait.

### 2.2 Pull and deploy

For Helm, pull the exact immutable image first so a missing tag fails before the rollout:

```bash
# Reuse NAMESPACE, RELEASE and APP_SELECTOR from §2.1, or set them here:
export NAMESPACE=${NAMESPACE:-uptime-phoenix}
export RELEASE=${RELEASE:-uptime-phoenix}
export APP_SELECTOR="${APP_SELECTOR:-app.kubernetes.io/instance=${RELEASE},app.kubernetes.io/name=uptime-phoenix}"
export PHOENIX_IMAGE=ghcr.io/fiztoz/uptime-phoenix
export PHOENIX_TAG=0.0.0
docker pull "$PHOENIX_IMAGE:$PHOENIX_TAG"

helm upgrade "$RELEASE" ./charts/uptime-phoenix \
  --namespace "$NAMESPACE" \
  --reuse-values \
  --set image.repository="$PHOENIX_IMAGE" \
  --set image.tag="$PHOENIX_TAG" \
  --set image.pullPolicy=Always

kubectl rollout status deployment -n "$NAMESPACE" \
  --selector="$APP_SELECTOR" \
  --timeout=5m
```

For the repository's build-based all-in-one Compose stack:

```bash
docker compose build --pull uptime-phoenix
docker compose up -d uptime-phoenix
docker compose logs --tail=100 uptime-phoenix
```

Uptime Phoenix applies every pending embedded `*.up.sql` migration during process startup, before
it reports ready. In the split Compose/Helm shape, start the API first; the worker readiness
gate waits for `/api/health/ready` before starting. Do not start multiple new migration
owners simultaneously.

### 2.3 Verify

```bash
curl --fail-with-body --retry 30 --retry-delay 2 --retry-all-errors \
  "$PHOENIX_URL/api/health/ready"

curl --fail-with-body --silent --show-error \
  "$PHOENIX_URL/api/health/live" \
  -o phoenix-health-live.json

export PHOENIX_EXPECTED_VERSION="${PHOENIX_TAG:-dev}"
python3 - "$PHOENIX_EXPECTED_VERSION" <<'PY'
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
PY
```

Set `PHOENIX_EXPECTED_VERSION` to the exact build stamp if it differs from the image tag.
An unstamped local build reports `"version": "dev"`; release images must be built with the
version ldflag. After the health checks, log in, verify the dashboard receives new
heartbeats over WebSocket, and run one known-good monitor and notification test-send.

### 2.4 Known limitations

**SQLite upgrades need downtime.** Stop the process before starting the new binary
(`kubectl scale` the deployment to 0, `docker compose stop`, or stop the single
binary). SQLite has no online `CREATE INDEX`, and the runner applies each
migration in one transaction, so a migration that builds an index on `heartbeats`
holds the single write lock for the whole build. Heartbeat writes are refused
until that finishes; reads stay available.

In a local rehearsal at 259 million heartbeat rows, writes were refused for
about 451 s during the `037` index rebuild and for another 30 s during `042`.
MariaDB was not affected: its `037` `ALTER` is online, and every write
succeeded. On comparable hardware, plan for a few seconds of write downtime per
million `heartbeats` rows. Monitoring does not record checks until migrations
finish and the process is ready. The evidence is in
[the local-scale migration rehearsal](multi-region/M6_LOCAL_SCALE_MIGRATION_REHEARSAL.md).

## 3. Migration rollback policy

Uptime Phoenix's runtime migration runner reads and applies sorted `*.up.sql` files and records
them in `_migrations`. It does not execute `*.down.sql`. Down files exist for development
and review, but the project does not continuously exercise the complete production
downgrade chain; they are not the supported incident rollback path.

If a migration or new binary fails:

1. Stop the rollout and prevent additional new-version processes from starting.
2. Preserve application and database logs and identify the last migration recorded in
   `_migrations`.
3. Restore the pre-upgrade database backup/snapshot as a unit.
4. Redeploy the previous known-good image against the restored database.
5. Verify readiness, the previous version field, login, heartbeat recording, and live
   WebSocket updates before reopening traffic.

Never run a `.down.sql` file manually against production, delete a row from `_migrations`,
or mix an old binary with a partially upgraded schema. A forward repair migration may be
chosen after incident review, but restore-from-backup is the supported rollback.

**Startup enforces the version order.** Before it applies anything, the runner compares the
numbers of the migrations recorded in `_migrations` with the newest migration built into the
binary. If the database holds a higher-numbered migration, the process logs the error below
and exits with status 1. It changes nothing, so a redeployed older image cannot silently run
against a newer schema:

```text
database schema is newer than this binary: the database has migration 096_example.up.sql
applied, but this binary only knows migrations up to 095_example.up.sql. Refusing to start. ...
```

The fix is step 3 and 4 above (restore the backup, then redeploy), or deploy the release that
applied the migration, or a newer one. Do not delete the `_migrations` row to get past it. An
unknown migration name whose number is not higher than the binary's newest is not treated as a
downgrade. The check exists from the release that adds it onward. A binary built before it
(for example v0.4.5) still starts against a newer schema without complaint, and the M6
rehearsal showed exactly that.

## 4. Split-mode scaling

| Concern | Operating rule |
|---|---|
| Process role | `MODE=all` runs HTTP/WS and workers together; `MODE=api` is HTTP/WS only; `MODE=worker` is scheduler/checker/notifier only. `cmd/api` and `cmd/worker` hard-code their roles. |
| Database | Split processes require the same MariaDB. SQLite is single-process only. Include `parseTime=true`, `loc=UTC`, and `multiStatements=true` in a MariaDB DSN. |
| Event bus | Set the same `REDIS_URL` on every API and worker. Without Redis, each process gets its own in-memory bus: heartbeats persist, but API WebSocket clients do not receive worker events. |
| API scaling | API replicas are stateless with respect to monitor data. Put them behind one Service/Ingress and retain WebSocket upgrade/timeouts. The rolling-restart soak is **validated** — see §4.1: clients reconnect using the frontend's normal backoff and lose no heartbeats, because the worker never stops writing to the DB while an API pod restarts. |
| Worker sharding | Give every worker a unique non-empty `WORKER_ID`. That selects the DB-leased scheduler. Set `SHARD_BATCH_SIZE`, `SHARD_LEASE_TTL`, and `SHARD_POLL_EVERY` consistently. Keep poll interval comfortably below lease TTL. |
| Share of a worker | A worker takes up to `SHARD_BATCH_SIZE` monitors. Monitors that stay free, because all workers are full or too few are running, are not left unchecked: a full worker takes more of them after three polls and logs a warning. It keeps them until it stops, so add workers or raise the value if you see this warning. |
| Lease failure | Graceful shutdown waits up to 10 seconds for running checks and then releases the worker's leases, so the others take over at their next poll. After a crash, another worker can claim them only after `SHARD_LEASE_TTL`; reduce TTL carefully because slow checks still need ownership stability. |
| Migration order | The API must migrate first. In the supplied split stack, `api-ready-gate` blocks workers; preserve that ordering in custom deployments. |

The Helm chart enables worker IDs and lease settings with:

```bash
helm upgrade uptime-phoenix ./charts/uptime-phoenix --reuse-values \
  --set mode=split \
  --set database.engine=mariadb \
  --set redis.enabled=true \
  --set worker.replicas=3 \
  --set worker.shards.enabled=true
```

Monitor lease distribution and check throughput before increasing replicas. More API pods
do not increase checker capacity; more sharded worker pods do.

### 4.1 Rolling-deploy WebSocket soak (Sprint D Track C, 2026-07-25)

This closes the "rolling deploy test" carried since Phase 3 Sprint 7 (see `docs/ROADMAP.md`)
and the Sprint B assurance backlog: prove that restarting `uptime-phoenix-api` while
`uptime-phoenix-worker` keeps running does not lose heartbeats and that WebSocket clients
reconnect and resume on their own. No production code changed for this — it is a
black-box soak against the existing binaries, run twice, with the durable heartbeat log
used as the ground truth.

**Why this definition of "no event loss":** the WebSocket hub is a *live push* channel,
not the system of record — heartbeats are written to MariaDB by the worker regardless of
whether any client is connected to receive them live. So "no event loss" is verified two
ways: (1) the heartbeat table has no gap or duplicate across the restart window (the
worker never stopped, so nothing is lost from the durable record), and (2) the WS client
reconnects on its own and its rehydrated state (`monitor.list` on connect, in
`internal/adapters/ws/hub.go`) matches that ground truth. An individual live *push* during
the socket's downtime cannot be redelivered after the fact (the socket didn't exist) —
that is physically unavoidable during any restart, on any system — but nothing is lost
from the record a client resyncs against.

**Reproducible procedure:**

1. Build `cmd/api` and `cmd/worker` (`go build -o bin/uptime-phoenix-api ./cmd/api`,
   `go build -o bin/uptime-phoenix-worker ./cmd/worker`).
2. Start a throwaway MariaDB + Redis (do **not** reuse the shared dev `phoenix` database
   or its containers):
   ```bash
   docker run -d --name phx-soak-mariadb \
     -e MARIADB_ROOT_PASSWORD=soak_root -e MARIADB_DATABASE=phoenix_soak \
     -e MARIADB_USER=phoenix_soak -e MARIADB_PASSWORD=soak_pw \
     -p 127.0.0.1:13406:3306 mariadb:11
   docker run -d --name phx-soak-redis -p 127.0.0.1:16380:6379 redis:7-alpine
   ```
3. Start the worker once and the API (both pointed at the same `DB_DSN` and
   `REDIS_URL=redis://127.0.0.1:16380/0`, `DB_ENGINE=mariadb`). The worker is never
   restarted for the rest of the soak — only the API is.
4. Create one fast-interval HTTP monitor (`interval=2`, `retry_interval=2`,
   `max_retries=1`) via `POST /api/monitors` so heartbeats and status changes are dense.
5. Before each connection, send the session JWT as a Bearer credential to
   `POST /api/auth/ws-session`, retain its `phoenix_ws_session` cookie, and connect
   to `GET /ws` with that cookie. This is the **same reconnect contract as the real
   frontend store** (`web/src/lib/stores/ws.svelte.ts`): on close, back off, obtain
   a fresh cookie, and retry (first attempt after 1s). Log every frame with a
   wall-clock timestamp and a running sequence number.
6. Send `SIGTERM` to the API process (graceful shutdown — matches a K8s rolling update)
   while the worker keeps running, then start a new API process on the same port.
7. After the soak window, fetch `GET /api/monitors/:id/heartbeats` and check the `id`
   sequence for gaps or duplicates across the restart window; check the client's log for
   dropped/duplicated/out-of-order sequence numbers and for a successful reconnect.

**Measured result (two trials, both split mode, MariaDB + Redis, one HTTP monitor
checking its own API's `/api/health/live` every 2s):**

| Trial | API downtime (port closed → new process listening) | Client-observed gap (WS close → WS reopen) | Heartbeat log | Client behavior |
|---|---|---|---|---|
| 1 — stress case (~21s manual outage between kill and restart) | ~21.1s | ~21.1s (client retried on a fixed 1s interval throughout) | **Continuous, no gaps**: ids 6→65 unbroken; correctly recorded `up`→`pending`→`down`×7→`up` (retry-confirm) for the whole outage | Reconnected on the first attempt once the port was live; `monitor.list` on reconnect correctly showed the monitor `down` (accurate as of that instant), then a fresh `up` heartbeat + `status.change` + `stats.update` arrived within 1.1s of the target becoming reachable again |
| 2 — realistic fast rolling restart (scripted, no manual gap) | **≈16ms** (`port free` → new process's `http server listening` log line) | **1001ms**, entirely the client's first backoff step (`Math.min(1000 * 2**0, 30000)`), not server unavailability | **Continuous, no gaps**: ids 82→111 unbroken, monitor never observed `down` (outage shorter than one 2s check interval) | Reconnected on the first attempt; live heartbeat stream resumed with no duplicate or missing sequence numbers |

**Conclusion:** the rolling-restart no-loss guarantee holds. The durable heartbeat record
never has a gap because the worker is untouched by an API restart (this is the entire
point of the split architecture); the frontend's existing exponential-backoff reconnect
(already shipped, unmodified) resumes the live view within about one second of the API
actually being reachable again, and rehydrates via the existing `sendMonitorList`
on-connect snapshot rather than requiring individual missed pushes to be replayed. Under
a normal, fast rolling update (trial 2), a user would perceive under 1.5 seconds of stale
dashboard data and zero missing history. Under an abnormally long outage (trial 1, ~21s,
well beyond any real deployment), the guarantee still holds — it only takes longer for the
client to notice, and it noticed within its own retry cadence.

**One finding reported, not fixed (Track C does not edit `internal/adapters/ws/` — that
code is owned by Track A, in flight concurrently):** every graceful API shutdown observed
in both trials logged 6–8 lines of `WARN ws hub: dropping event with no resolvable
monitor id type=""` in immediate succession around the `"shutdown signal received"` /
`"phoenix stopped gracefully"` log lines. This reproduced on every trial. It does not
appear to cause data loss — the hub's fail-closed drop behavior (`hub.go`'s `broadcast`)
is doing exactly what the hub's fail-closed drop path is designed to do — but it looks
like a handful of zero-value `ports.Event{}` structs are being pushed through the Redis
subscriber's channel as it closes during teardown, which is unnecessary log noise on
every single rolling restart and could mask a real warning in aggregated logs. Still
open noise; does not affect heartbeat continuity (see soak results above).

## 5. Environment variable reference

The following defaults are the `internal/bootstrap/config.go` struct-tag defaults.

| Variable | Default | Meaning / production rule |
|---|---|---|
| `PORT` | `3000` | HTTP listen port. |
| `HOST` | `0.0.0.0` | HTTP bind host. |
| `LOG_LEVEL` | `info` | Application log level. |
| `DB_ENGINE` | `sqlite` | `sqlite` or `mariadb`. Split mode requires MariaDB. |
| `DB_DSN` | `file:phoenix.db?_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=busy_timeout(10000)` | Engine-specific DSN. MariaDB migrations require `multiStatements=true`; use `parseTime=true&loc=UTC`. |
| `DB_MIGRATION_LOCK_WAIT_SECONDS` | `10` | Startup migrations: cap on one statement lock wait. On MariaDB it sets the migration session's `lock_wait_timeout` and `innodb_lock_wait_timeout`. The session goes back to the server defaults afterwards. SQLite waits for the `busy_timeout` in `DB_DSN` instead. Minimum 1, maximum 300. This does not cap the advisory `GET_LOCK`, which can wait up to 30 minutes. |
| `DB_MIGRATION_LOCK_ATTEMPTS` | `6` | Startup migrations: how many times a statement (MariaDB) or migration transaction (SQLite) is tried after a lock timeout (MariaDB 1205/1213, SQLite BUSY), with 2 s → 30 s backoff, before startup fails with `migration lock wait exhausted`. Minimum 1, maximum 30. |
| `JWT_SECRET` | — | Session-signing secret, **required, no default** (≥32 bytes; the server refuses to start without it). Generate with `openssl rand -base64 48`. Keep it stable across restarts. Changing it ends every session; see [user sessions after a restore](#1-configuration-backup-and-restore-drill). |
| `JWT_EXPIRE_HOURS` | `24` | Session JWT lifetime in hours. Must be `> 0`; non-positive values refuse to boot (they would mint an already-expired token). |
| `OUTBOUND_ALLOWED_CIDRS` | empty | Comma-separated CIDRs or IPs that monitors and notifications owned by **non-admin** users may reach although they are internal (loopback, RFC 1918, CGNAT, IPv6 ULA). Admin-owned monitors and notifications do not need it. The always-blocked floor (link-local, cloud metadata, multicast, unspecified) cannot be allowlisted. Write IPv4 ranges as IPv4 (`::ffff:10.0.0.0/104` is converted to `10.0.0.0/8`). Helm: `outbound.allowedCIDRs`. An invalid value refuses to boot. See [Outbound guard](#outbound-guard-for-monitors-and-notifications-88). |
| `TOTP_ISSUER` | `Phoenix` | Issuer label shown in authenticator apps. |
| `PRODUCTION` | `false` (compose and chart: `true`) | Selects secure production defaults: a strict Content-Security-Policy (no inline scripts except the hashed SPA bootstrap, no `eval`) and deny-by-default CORS when no allow-list is supplied. Set `false` only for local development. |
| `REDIS_URL` | empty | Optional Redis URL. Required and shared across processes in split mode. |
| `WEBAUTHN_RP_ID` | `localhost` | Passkey relying-party ID; use the registrable production hostname. |
| `WEBAUTHN_RP_NAME` | `Phoenix` | Passkey relying-party display name. |
| `WEBAUTHN_RP_ORIGINS` | `http://localhost:3000,http://localhost:5173` | Comma-separated exact browser origins, including scheme. |
| `BOOTSTRAP_USERNAME` | empty | Creates the first user only when paired with `BOOTSTRAP_PASSWORD`; do not use as an ongoing user-sync mechanism. |
| `BOOTSTRAP_PASSWORD` | empty | First-user bootstrap password; minimum eight characters. Supply via a secret and remove from runtime configuration after bootstrap. Without bootstrap credentials, an empty install logs a one-time `setup_token` (derived from `JWT_SECRET`) that the web UI requires to create the first admin. |
| `MODE` | `all` | `all`, `api`, or `worker` for `cmd/app`; role-specific binaries override it. |
| `CORS_ALLOW_ORIGINS` | empty | Comma-separated full origins. Empty + `PRODUCTION=false` allows `*`; empty + `PRODUCTION=true` emits no CORS grant. Same-origin requests are unaffected. |
| `WS_ALLOWED_ORIGINS` | empty | Extra WebSocket origin **host patterns without schemes**, comma-separated, in addition to secure same-origin access; for example `status.example.com,localhost:5173`. |
| `WS_ALLOW_ANY_ORIGIN` | `false` | Disables WebSocket origin verification. Development escape hatch only; never enable in production. |
| `RATE_LIMIT_RPS` | `50` | API ingress requests per second. Health endpoints are excluded. |
| `RATE_LIMIT_BURST` | `100` | API ingress token-bucket burst. |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | empty | Enables optional OTLP HTTP export when set. |
| `OTEL_SERVICE_NAME` | `phoenix` | OpenTelemetry service name. |
| `WORKER_ID` | empty | Non-empty unique ID selects the sharded, DB-leased scheduler. Empty selects the local scheduler. |
| `SHARD_BATCH_SIZE` | `200` | Monitors of one sharded worker. It takes more only if no other worker has room. |
| `SHARD_LEASE_TTL` | `300` | Lease lifetime in seconds. |
| `SHARD_POLL_EVERY` | `30` | Claim/refresh interval in seconds. |
| `HEARTBEAT_RETENTION_DAYS` | `180` | How long single checks are kept: raw heartbeats, the observations of every region and the statistics per minute. Statistics per hour and day, the health history and incidents stay. Set `0` to keep everything. |
| `PROBES_ENABLED` | `false` | Opt-in remote-probe hub mode: enable on API replicas for management/enrollment and worker/all processes for connectors. Every enabled process requires the same installation key through `PROBE_SECRET_KEY_FILE`; only worker/all mode owns background sessions. |
| `PROBE_SECRET_KEY_FILE` | empty | Path to the installation key that protects hub-side recoverable probe credentials and configuration snapshots. Provision it as a file from a Kubernetes Secret or a root-owned file with restrictive permissions — see [key provisioning](multi-region/KEY_PROVISIONING.md). The chart mounts it when `probes.enabled=true`. |
| `PUBLIC_URL` | empty | Absolute public origin for subscription links and OIDC post-login redirects. |
| `OIDC_ISSUER` | empty | OIDC issuer URL. Empty disables SSO. |
| `OIDC_CLIENT_ID` | empty | OIDC client ID (required when issuer is set). |
| `OIDC_CLIENT_SECRET` | empty | OIDC client secret — supply via Kubernetes Secret. |
| `OIDC_REDIRECT_URL` | empty | Absolute callback URL. When empty, derived from `PUBLIC_URL` + `/api/auth/oidc/callback`. |
| `OIDC_SCOPES` | `openid,profile,email` | Comma-separated OIDC scopes. |
| `OIDC_GROUPS_CLAIM` | `groups` | ID-token/userinfo claim for group membership. |
| `OIDC_JIT_ENABLED` | `true` | Create Uptime Phoenix users on first successful OIDC login. |
| `OIDC_LINK_BY_EMAIL` | `false` | Link an unlinked existing user when the IdP asserts a **verified** email matching the username. |
| `OIDC_ALLOWED_GROUPS` | empty | When non-empty, require membership in at least one listed IdP group. |
| `OIDC_ADMIN_GROUPS` | empty | IdP groups that decide `is_admin` on every login: members get it, others lose it. Empty: SSO leaves `is_admin` as it is set in Uptime Phoenix. |
| `OIDC_CAP_*_GROUPS` | empty | IdP groups for capability flags (`NOTIFICATIONS`, `MAINTENANCE`, `CREATE_MONITORS`, `CREATE_TOP_LEVEL_MONITORS`, `CREATE_GROUPS`, `EDIT_GROUP_METADATA`, `VIEW_EXTENSIONS`, `VIEW_ALL_MONITORS`). `VIEW_ALL_MONITORS` is read-only visibility of every monitor/group; it does not grant write. A flag without groups stays as it is set in Uptime Phoenix. |
| `OIDC_GRANT_MAP` | empty | Scoped grants: `idp-group:group:<id>,idp-team:monitor:<id>` (optional `:shallow`). When several groups name the same folder or monitor, one membership is enough and the widest grant applies. |

### OIDC SSO (break-glass and IdP outage)

When OIDC is enabled, **local password + TOTP/passkey login stays available**. Keep at least
one admin account with a strong local password (and TOTP) for recovery:

1. **IdP outage** — operators sign in at `/login` with the break-glass local account. SSO button
   will fail until the IdP recovers; local login is independent.
2. **Lost admin via group sync** — if `OIDC_ADMIN_GROUPS` is set, losing that IdP group removes
   `is_admin` on the next SSO login. Local login does **not** re-sync groups, so a local admin
   password remains the recovery path. Update IdP membership or use local login to promote
   another admin via `/api/users`. Emptying an `OIDC_*_GROUPS` setting takes no right away:
   accounts keep what they have until an admin changes it under **Settings → Users**.
3. **JIT disabled** — set `OIDC_JIT_ENABLED=false` and pre-create users; optional
   `OIDC_LINK_BY_EMAIL=true` links by verified email once. Unknown subjects get
   `no_account` on the login page.
4. **Callback URL** — register `{PUBLIC_URL}/api/auth/oidc/callback` (or the explicit
   `OIDC_REDIRECT_URL`) with the IdP. Multi-pod API works without Redis: state is HMAC-signed
   with `JWT_SECRET`.

Tests: `internal/core/services/auth_oidc*_test.go`. Local agent contracts (gitignored):
`docs/local/F5-S13-OIDC-CONTRACTS.md`.

### Config-as-code (GitOps)

Declarative YAML for monitors, groups, tags, notifications, maintenance, and status
pages. Stable keys (not DB IDs). Admin-only endpoints:

| Method | Path | Purpose |
|---|---|---|
| GET | `/api/config/export` | Redacted YAML of every **keyed** resource |
| POST | `/api/config/validate` | Schema + ref check, no writes |
| POST | `/api/config/plan` | Dry-run diff (`{document, prune?}`) |
| POST | `/api/config/apply` | Upsert; optional `prune: true` |

Example document: `examples/config/phoenix-config.example.yaml`.

#### CLI (`cmd/phoenix-config`)

Small HTTP client (no server embed). Auth via admin session JWT (`PHOENIX_TOKEN` /
`--token`) or write-scoped API key (`PHOENIX_API_KEY` / `--api-key`). Base URL:
`PHOENIX_URL` / `--url` (default `http://127.0.0.1:3000`).

```bash
export PHOENIX_URL=http://127.0.0.1:3000
export PHOENIX_TOKEN=...   # or: export PHOENIX_API_KEY=phx_...

go run ./cmd/phoenix-config validate --file examples/config/phoenix-config.example.yaml
go run ./cmd/phoenix-config plan     --file examples/config/phoenix-config.example.yaml
go run ./cmd/phoenix-config plan     --file examples/config/phoenix-config.example.yaml --prune
go run ./cmd/phoenix-config apply    --file examples/config/phoenix-config.example.yaml --yes
go run ./cmd/phoenix-config export   --out /secure/path/phoenix-config.yaml   # mode 0600
```

`apply` requires `--yes`. Plan/apply wrap the file as `{document, prune}` for the API.
HTTP errors print status + body on stderr; credentials are never logged.

#### curl

```bash
# Validate then apply (session JWT or write API key of an admin)
curl -sS -H "Authorization: Bearer $TOKEN" -H "Content-Type: application/yaml" \
  --data-binary @examples/config/phoenix-config.example.yaml \
  "$PHOENIX_URL/api/config/validate"
curl -sS -H "Authorization: Bearer $TOKEN" -H "Content-Type: application/yaml" \
  --data-binary @examples/config/phoenix-config.example.yaml \
  "$PHOENIX_URL/api/config/apply"
```

Rules worth remembering:

1. Applying the same document twice is a no-op on the second run.
2. Export uses `__REDACTED__` for secrets; re-applying that export preserves stored secrets.
3. Prune only deletes resources that already have a `config_keys` row. Admin-UI resources
   without keys are never pruned.
   A keyed item that was deleted in the web pages is planned as a create again.
4. Validation applies the limits of the web forms: names of up to 255 characters, no
   negative retries, a proxy host without a scheme, port or path, and maintenance windows
   that can start (known time zone, a length, a schedule). One such error refuses the whole
   document before anything is written.
5. Full secret-bearing restore remains `/api/backup/*`. Config-as-code is the GitOps path.
6. `alert_channels` under a probe is that probe's own channel list. Leave it out to keep what
   is saved, and write `alert_channels: []` to clear it. Channels need a key in the same file.
   Pruning a channel also takes it off the list of every probe.
   Details: `docs/multi-region/M4_BACKUP_CONFIG.md`.
7. Rollback: re-apply a previous YAML from Git, or restore via backup/import.

Tests: `internal/core/services/configascode_test.go`. Local agent contracts (gitignored):
`docs/local/F5-S14-CONFIG-AS-CODE-CONTRACTS.md`.

### Outbound guard for monitors and notifications (#88)

A monitor check or notification delivery reaches what its **owner** may reach. The owner is
the account that created it (`monitors.user_id` / `notifications.user_id`); whether that
account is an admin is read through `AccessService` (cached for 30 seconds, so promoting or
demoting a user takes effect within a minute without a restart).

| Owner | May reach |
|---|---|
| Admin | Everything except the floor. Admin-only installs behave as before the guard. |
| Non-admin, deleted user (`user_id` NULL), or an owner that cannot be loaded | Public addresses, plus `OUTBOUND_ALLOWED_CIDRS`. Loopback, RFC 1918, CGNAT `100.64.0.0/10`, IPv6 ULA and reserved ranges are refused. |
| Remote probe (any owner) | Everything except the floor. Probes are deployed by the operator into the networks they monitor, and only an admin assigns monitors to them; this is set in code, not by environment, so the SSH installer needs nothing. A probe cannot see the owner, so it never echoes JSON-assertion values. |

The **floor** is refused for every owner and cannot be allowlisted: link-local
`169.254.0.0/16` and `fe80::/10` (including `169.254.169.254`), `fd00:ec2::254`,
`100.100.100.200`, Azure WireServer `168.63.129.16`, multicast, unspecified, and the
IPv4-mapped and NAT64 forms of these.

For direct connections, the check runs on the address actually dialled, after DNS
resolution, so hostnames that resolve inward, DNS rebinding and redirects are covered.
Refused checks go DOWN with `destination address is not allowed`.

What is guarded:

- **Checks:** HTTP (including redirects, the OAuth2 token request, `tls_ignore`), S3,
  WebSocket, TCP, gRPC (the custom dialer also disables gRPC's own proxy handling),
  RabbitMQ, MQTT (tcp, tls, ws, wss; unix sockets are admin-only), DNS (the dial to
  `resolve_server`), SNMP (the agent socket), and ping (the resolved address is checked
  before any packet is sent).
- **Notifications:** every HTTP provider and SMTP.
- **Proxies:** with `HTTP(S)_PROXY` or a monitor proxy, non-admin-owned requests may use
  the proxy only when the target is an IP literal. This makes the address checked by
  Phoenix authoritative for the proxy request instead of trusting a second DNS lookup.
  The proxy endpoint is checked by the same owner policy; list an internal egress proxy
  in `OUTBOUND_ALLOWED_CIDRS`. Admin-owned and remote-probe requests retain proxy-side
  DNS; locally resolvable answers receive a floor pre-check, so their operator-controlled
  proxy must enforce the same floor against different or unavailable local DNS answers.
- **Read-back:** for non-admin-owned monitors, JSON-assertion failures name the query and
  the expected value but not the response value, and OAuth2 token errors omit the body.
  Admin-owned monitors keep the (truncated) actual value.

Admin-only, because they cannot be guarded or they widen reach:

- `docker` and `database` monitor types (the database drivers dial through six engines'
  own dialers, which the guard does not cover).
- Assigning or changing a monitor's `proxy_id` (keeping or clearing one an admin set is
  allowed).
- `save_body_on_error` / `save_body_on_success`: only on monitors owned by an admin,
  whoever edits them; the HTTP checker also refuses to save bodies for other owners.
- Changing the config (destination) of a notification created by an admin; other
  notification managers can still rename, toggle and attach it.

Not guarded: the transactional SMTP used for status-page subscription emails (an admin
setting), and existing `docker`/`database` monitors created by non-admins before upgrade
(they keep running but can no longer be reconfigured or cloned by their owner).

**Upgrade.** At worker start Phoenix logs one warning, `outbound guard: some monitors owned
by non-admin users target destinations ...`, with `blocked_monitors` (active non-admin-owned
monitors whose target resolves into a refused range), `admin_only_type_monitors` and
`unresolved_targets` (at most 100 names are resolved). Either list the ranges in
`OUTBOUND_ALLOWED_CIDRS` (Helm `outbound.allowedCIDRs`) or have an admin recreate the
monitors. The chart NetworkPolicy (when enabled) allows HTTP(S) to in-cluster Pods through a
`namespaceSelector` peer and excludes the metadata addresses from its `ipBlock` peers.

### Preparing a remote probe host (M8 SSH installer)

The admin installer (`PROBE_SSH_INSTALL_ENABLED=true`) logs in only with a restricted
root key forced to `phoenix-probe-admin authorized-dispatch`. Prepare each host once:

- **Guided setup (recommended).** Open **Probes → Set up probe** with a chart and
  app that support the staged setup profile. The hub supplies the release pins;
  no version, checksum or byte count is entered in the form.
  - Enter the host, port, SSH user and password.
  - Enter the host-key fingerprint, verified on the host:
    `ssh-keygen -E sha256 -lf /etc/ssh/ssh_host_ed25519_key.pub`.
  - Enter the dedicated deployment private key you will use for installs.
  - After **Prepare host** verifies the restricted key, use **Install runtime**
    and **Activate and enroll**. If you lose the page, resume with the install
    operation ID. Do not create a second registration for that activation.

  Legacy hubs can still call `POST /api/probe-host-bootstraps` with the explicit
  helper pin for the binary staged in `PROBE_INSTALL_ARTIFACT_DIR`.

  A non-root user must be able to `sudo` with the same password, without a TTY. The
  password is used once and never stored, logged or returned. The hub installs the
  helper, `/etc/phoenix-probe/stage-authority.pub` and the restricted `authorized_keys`
  line, then verifies that line. Re-running it is safe. Details, error codes and
  security properties: [host bootstrap](multi-region/M8_HOST_BOOTSTRAP.md).
- **By hand.** Follow the root commands in
  [TESTING.md](TESTING.md#m8-host-authorized-systemd-actions-data_directory-unit_file-service).

Root key login must be allowed (`PermitRootLogin prohibit-password` or
`forced-commands-only`). After bootstrapping you may disable password SSH logins on
the host; installs no longer need them.

Common refusals:
- `host_trust_failed`: the fingerprint is wrong; the password was **not** sent.
- `host_privilege_failed`: sudo refused.
- `host_authority_conflict`: the host already trusts another hub's stage authority.
  Replacing it is a deliberate manual step.
- `host_authorized_key_conflict`: the deployment key is already in root's
  `authorized_keys` with other options. Remove that line by hand.
- `verify_auth_failed`: sshd refused root key login.

## 6. Troubleshooting

### Dashboard data loads but WebSocket status does not update

1. Inspect the browser's `POST /api/auth/ws-session` and credential-free `/ws`
   handshake. A rejected session request is normally 401; an origin refusal is
   normally a 403/failed WebSocket upgrade.
2. Same-origin is allowed by default. If a reverse proxy or Vite serves the browser from a
   different host/port, add that host pattern to `WS_ALLOWED_ORIGINS` without `http://` or
   `https://`, then restart the API pods.
3. Do not try to fix a WebSocket refusal with `CORS_ALLOW_ORIGINS`; CORS and WebSocket
   origin checks are separate.
4. In split mode, verify every API and worker uses the same `REDIS_URL` and inspect Redis
   connectivity. Database heartbeats with no live events usually indicate a missing or
   disconnected cross-process event bus.
5. Use `WS_ALLOW_ANY_ORIGIN=true` only to isolate a local-development origin problem, then
   turn it back off and configure the allow-list.

### MariaDB reports `ERROR 1292 Incorrect datetime value: '0001-01-01...'`

This means a Go zero `time.Time` crossed the MariaDB boundary. SQLite may accept the same
write, so reproducing only with SQLite is not sufficient. Current repositories normalize
creation timestamps and map unused cron-maintenance start/end dates to `NULL`; a recurrence
is a regression or an unnormalized new field.

Capture the failing entity and statement, verify the running build includes all migrations,
and reproduce it with the MariaDB repository suite. Do not disable strict SQL mode or enable
zero dates as a workaround. Fix the repository/service boundary so valid UTC values or
`NULL` reach MariaDB.

### Frontend changes do not appear

The all-in-one frontend is compiled to `web/dist` and embedded into the Go binary with
`go:embed`. Rebuilding only the Svelte files does not change an already-built Uptime Phoenix
binary. Run the frontend build, then rebuild/redeploy the Go binary or the root Docker image:

```bash
cd web
bun run build
cd ..
go build ./cmd/app
```

In split-web mode, rebuild and redeploy the `uptime-phoenix-web` image instead. If `/api/health/live`
shows the expected backend version but the UI is stale, confirm which web tier the Ingress
serves and whether its image digest changed.

### Readiness stays unavailable after an upgrade

`/api/health/ready` returns 503 when its database ping fails. Check database reachability,
credentials, and `DB_ENGINE`/`DB_DSN`; for MariaDB, confirm the database exists and the DSN
uses `parseTime=true&loc=UTC&multiStatements=true`. Then inspect startup logs for the exact
migration filename and statement. Do not start workers until the API is ready.

### A pod exits with `invalid JWT_SECRET`

Every Phoenix binary (all-in-one, `api`, `worker`, `phoenix-probe-admin`) loads the same
configuration and refuses to start without a `JWT_SECRET` of at least 32 bytes that is not a
published placeholder. In split mode the worker needs the **same** key as the API: the chart
mounts it into both from `secret.existingSecret` (or the chart-managed Secret), and both
compose files read the same `${JWT_SECRET}`. Generate one with `openssl rand -base64 48`.
Local `make run` / `make dev` / `make dev-split*` use a per-checkout key in
`.secrets/dev_jwt_secret`.

### Sign-in lockout ("too many failed attempts")

Password and TOTP failures are throttled in the API process (`internal/core/services/login_throttle.go`):

| Budget | Locks after | Lockout |
|---|---|---|
| One client IP against one account | 5 consecutive failures | 30 s, doubling per further failure, max 15 min |
| One account across all client IPs | 50 failures | same schedule, for every client |
| One 2FA ticket | 5 codes | ticket spent; sign in with the password again |

Failures older than one hour stop counting; a successful sign-in resets that client's count
and the account's. The per-IP route limiter in front of `/api/auth/*` is separate (10 sign-in
requests per minute per IP, shared through Redis when `REDIS_URL` is set).

The strict budget follows the client IP, so someone guessing from elsewhere does not lock the
owner out of their own address. A distributed guesser can still trip the account-wide budget,
which then refuses the real owner too. To unlock an account immediately:

1. **Admin action (preferred).** Another admin sets the user's password, or re-activates the
   account, through `PUT /api/users/:id` (Settings, Users). Either clears every lockout on
   that account in the API pod that handles the request. Setting the password also ends every
   session of that account, including your own if it is your account. API keys keep working.
2. **Restart.** Counters are in memory per API process, so restarting the API pods
   (`kubectl rollout restart deployment/<release>-api`, or the all-in-one Deployment) clears
   all of them. With several API replicas, a lockout only exists on the replica that counted
   it, so step 1 may need repeating, or use the restart.

If the sole admin is locked by the account-wide budget and no other admin exists, use the
restart, then sign in from a trusted network; check the `auth: repeated login failures` warnings
(`username`, `client_ip`) to find the source and block it upstream.
