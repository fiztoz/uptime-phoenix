# Edge runtime, configuration synchronization and ordered replay

M2 supplies an autonomous edge and authenticated management connection. HTTP,
TCP and DNS checks and direct notifications run from accepted local configuration
during a hub outage. The first M3 increment adds automatic remote snapshot
construction and durable application receipts. The ordered replay increment now
commits retained availability observations, incident transitions and delivery
outcomes to the hub. M3 also implements bounded retention/gaps, current-state
recovery, historical recomputation and bidirectional connection-watchdog paging.
Durable regional ACK commands are now available through the local admin CLI.
Operator credential/certificate rotation, explicit stream-reset recovery and the
actual fifteen-minute partition are accepted. M4 adds all pull checker types
([Docker resource configuration](M4_DOCKER_BINDINGS.md)),
[remote TLS metadata](M4_TLS_EVIDENCE.md), certificate paging, capacity state
and paging, and [source-owned escalation](M4_ESCALATION.md). Group and status-page
recovery, [backup/config](M4_BACKUP_CONFIG.md),
[lifecycle/recovery](M4_LIFECYCLE_RECOVERY.md) and
[deployment compatibility](M4_DEPLOYMENT_COMPAT.md) are accepted; fleet UI
remains open; consult [current status](IMPLEMENTATION_STATUS.md).
This guide covers the operator CLI flow on the probe host. Helm deployments
start with the chart's `probes.*` values and the installation-key Secret — see
[deployment modes](../DEPLOYMENT_MODES.md) — then continue here for
registration, enrollment and rotation.
For recovery commands and preservation requirements, see [explicit stream reset](M3_HUB_RESET_ACCEPTANCE.md) and the [lifecycle/recovery runbook](M4_LIFECYCLE_RECOVERY.md).

## Initialize the probe

Build `./cmd/probe`, `./cmd/phoenix-probe-admin`, the normal `./cmd/app` or
`./cmd/worker`, and `./cmd/phoenix-probe-key` with the repository Go toolchain.
The edge has its own SQLite schema and does not embed the hub frontend.

On the probe host, `probe init --data-dir /private/probe-data` explicitly creates
identity, TLS certificate/key, protection key and edge database. The directory
must be owned by the runtime user and mode 0700; files are mode 0600. It prints
`probe_id`, `stream_id`, `certificate_fingerprint` and a ten-minute
`enrollment_token`. Copy the token to a private hub-side file through the
operator's trusted channel. Verify the fingerprint through that same channel,
not an unverified network certificate.

Start `probe run --data-dir /private/probe-data --listen 0.0.0.0:8443`.
The only routes are TLS `/healthz`, `/readyz`, `/ws/probe/enroll/v1` and
`/ws/probe/v1`. A new unconfigured probe is live but not ready. A second process
using the same directory exits without taking over the first process.

`PROBE_DATA_DIR`, `PROBE_LISTEN_ADDR` and `PROBE_SECRET_KEY_FILE` are optional
edge environment equivalents. The default edge key is `config.key` in its data
directory. Hub and edge use separate protection keys. `run` never regenerates
missing identity/key material. Restore intact backups instead of replacing files
beside retained storage. `inspect` reads safe identity/progress while stopped.
`token` replaces an unused enrollment token while stopped; an already bound probe
cannot be silently rebound.

## Register and enroll from the hub host

Use the hub's normal `DB_ENGINE` and `DB_DSN`. If needed, provision its initial key
with `phoenix-probe-key init --file /private/hub/probe.key`. Never replace an
existing key. Every compatible worker must use the same `PROBE_SECRET_KEY_FILE`
and installation identity.

Public management addresses are permitted by default. Private destinations require
an operator policy file such as `{"allowed_cidrs":["10.24.5.0/24"]}` through
`PROBE_ENDPOINT_POLICY_FILE`. Use specific ranges. Link-local, metadata, multicast
and unspecified destinations remain rejected. DNS resolution and dialing share
one deadline and use the validated address. Redirects are rejected.

Run `phoenix-probe-admin register` with `--probe-id`, `--stream-id`, `--key`
(stable slug), `--name`, `--endpoint wss://host:8443/ws/probe/v1` and
`--fingerprint`. IDs and pin come from local initialization. This persists
encrypted runtime credentials and the trusted stream before network enrollment.
A matching retry retains the original credential. Changed identity, stream,
endpoint or pin cannot silently rotate an existing registration.

Run `phoenix-probe-admin enroll --probe-id UUID --token-file /private/token`.
The token file must be a private regular file. Tokens never appear in command
arguments, ordinary output, URLs, logs or hub plaintext storage. Enrollment can
run with connector workers already running: the one-use operator exchange is
independent of their runtime lease and revalidates the prepared registration.

If the enrollment receipt is lost, retain the prepared credential and start the
connector: runtime authentication with the same credential recovers the binding.
Do not regenerate either identity to retry. The hub marks credentials `active`
only after the runtime handshake and validated probe health. `active` does not
mean configuration applied or ready. `status --probe-id UUID` returns credential
state, latest **prepared** `revision`, durable `applied_revision`, and
`sync_pending`. Revisions are decimal strings. Applied configuration does not
prove current reachability or telemetry ingestion readiness.

## Assign and synchronize saved configuration

Create a monitor through the existing hub API, attach its direct notification
channels, then replace its complete assignment set with
`phoenix-probe-admin assign --monitor-id ID --expected-revision N --probes UUID`
(or a comma-separated set including `local`). This preserves the current health
policy and checks the assignment revision. Tombstones retain generations; never
guess a recreated generation.

Enable `PROBES_ENABLED=true` with the same installation key on API replicas
for management/enrollment and compatible hub workers for connector ownership.
Only worker/all mode claims connectors. Workers retain a database-clock runtime lease through
reconnect backoff; individual sessions advance their own generation. Failed
renewal cancels the socket; stale callbacks cannot release or update a successor.
Use a uniform worker version when adopting migration 058: older workers do not
understand the parent runtime fence. Downgrade cannot discard a persisted epoch.

The connector builds each remote probe's complete authorized saved graph before
connecting, then reconciles it at the 15-second lease-renewal interval. Monitor,
direct channel, template, proxy, maintenance and assignment changes are captured
from the database, including writes from other API processes and changes whose
in-memory hints were lost. Reconciliation persists encrypted immutable snapshots;
unchanged content retains its revision and ciphertext. A changed revision causes
a reconnect and bounded complete transfer. Concurrent edits may require the next
reconciliation; pending work is retained across a hub restart.

The edge executes all pull monitor types — http, tcp, ping, dns, websocket,
docker, mqtt, rabbitmq, grpc, snmp, database and s3 — and direct delivery. Docker
requires [probe-local resource bindings](M4_DOCKER_BINDINGS.md); its hub daemon
address is never copied into remote configuration. Missing Docker references,
certificate paging and active escalation fail publication visibly; the last accepted edge configuration continues until a valid replacement
arrives. Each probe advertises only the checkers its build actually contains, and
ping is advertised only when the host permits unprivileged ICMP (Linux requires
`net.ipv4.ping_group_range` to cover the probe user; default macOS and Windows
hosts cannot). A snapshot requiring an unadvertised checker blocks the session
handshake, so one impossible assignment (for example ping on a probe without
ICMP) keeps that probe on its last accepted configuration until the assignment
is removed or the host is fixed — check the connector log for handshake rejection.
Remote ACK links are forced false without changing the saved local preference.
Watchdogs are opt-in through the settings below. Removing an assignment publishes
an empty replacement when it was the probe's last assignment.

`config.applied` is emitted after edge commit. The hub validates its exact revision,
hash and assignment count and commits the receipt under the current connector
lease. A lost receipt or failed receipt write reconnects and retries the same
immutable revision. A send without a durable application receipt times out after
60 seconds. `status --probe-id UUID` shows whether desired and applied differ;
`state: active` describes credentials, not configuration completion.

## Manual snapshot diagnostics

`phoenix-probe-admin prepare --probe-id UUID --expected-revision N --file PATH`
remains available for a private complete V1 document. It validates graph,
installed extension semantics and current assignment generations before protecting
exact bytes. It is a diagnostic preparation command: automatic connector
reconciliation rebuilds from saved hub settings and can supersede a manually
prepared document. Edit the saved hub configuration for normal operation.

## Offline behavior and bounds

After activation, stopping the hub does not stop edge checks or direct delivery.
Retry state, incident identity and sequence survive an edge restart. An ambiguous
provider timeout can cause duplicate external effects: delivery is durable
at-least-once, not an exactly-once provider guarantee.

On reconnect the edge replays exact retained event bytes from its local durable
ACK cursor. Only a validated ACK for the sent batch atomically advances that cursor
and prunes those telemetry rows. Welcome and health never delete evidence. Lost
ACKs cause duplicate replay, which reads durable hub receipts without rewriting
history or triggering provider sends. A stale generation cannot prune the outbox.
Retryable ingestion failures use `telemetry.retry` with durable progress; authority
failures close the session. Neither path claims an uncommitted ACK.

The runtime defaults to 512 MiB of telemetry and 168 hours of retention, configured
with `PROBE_TELEMETRY_MAX_BYTES` and `PROBE_TELEMETRY_RETENTION_HOURS`. Eviction records
explicit durable gaps. Delivery reservation and metadata have separate 64 MiB
budgets. A provider attempt reserves outcome space before external I/O. Periodic
cleanup retires eligible terminal history and old unreferenced metadata while
preserving unresolved/pending work and generation tombstones. At admission limits,
persistence pressure is visible rather than reported as success. Physical page/WAL
admission also bounds growth; see [storage bounds](M3_STORAGE_BOUNDS_ACCEPTANCE.md).

The hub authorizes exact retained configuration and assignment membership at the
observation time, within a seven-day history horizon. Accepted old-generation
history cannot become current state; future-dated evidence cannot refresh state.
Permanent rejections are durable `probe_telemetry_receipts` with redacted codes.
Those receipts have no pruning policy in this increment; migration 054 downgrade
refuses to discard them. Unknown/retired streams or a restored hub cursor below
already-pruned edge data block replay pending explicit gap/reset recovery. Preserve
both stores and identities; do not delete rows or reset cursors to force progress.

## Reproduce acceptance

Use the external campaign recipe in the [testing guide](../TESTING.md#11-reproduce-validation-and-create-external-uatload-tests).
Build the app, probe and administration binaries from the same candidate, use a
fresh disposable MariaDB database and private output directory, and exercise real
enrollment, assignment edits, two hub workers and an autonomous edge. Verify hub
and edge durable cursors, offline replay, exact observation sequences, incident
and delivery mirrors, zero hub send intents, and a second cold restart. Stop all
owned processes; retain private keys and stores outside the repository.

## Alert channels for one probe

By default a probe sends a monitor's alerts to the channels chosen on that
monitor, the same ones the hub uses. Give a probe its own list to send every
monitor alert from that probe somewhere else, for example to the team in that
region. The list replaces the monitor's channels on that probe; it is not added
to them.

Admins set it in the web interface under **Probes**, on the probe's own page, in
**Alert channels**. Tick the channels to use and save. Tick none and save to clear
the list. If another admin saved the list in the meantime, the page keeps your
choices, saves nothing and asks you to load the latest list. A paused probe has to
be resumed first. The hub's own Local probe has no list. A channel's page names
the probes that use it.

The same setting from the command line:

```sh
phoenix-probe-admin status --probe-id UUID   # read alert_channels.revision
phoenix-probe-admin alert-channels --probe-id UUID --expected-revision 0 \
  --notifications 12,34 --hide-target 34
```

`--notifications` is required. An explicit empty value (`--notifications ""`)
clears the list, and the probe goes back to each monitor's channels.
`--hide-target` names channels that must not receive the monitor's target
address. A stale revision fails and changes nothing.

Admins can do the same over HTTP with an admin session or an admin write-scope
API key. `GET /api/probes/:probe_id/alert-channels` returns the list, and `PUT`
replaces it:

```json
{"expected_revision": "1", "channels": [{"notification_id": 12, "include_target": true}]}
```

Errors are 400 `invalid_alert_channels`, 409 `alert_channels_revision_conflict`,
409 `probe_disabled`, and 413 `alert_channels_too_large`.

To keep the list in a config-as-code file, name the channels by their keys:

```yaml
probes:
  - key: us-east
    name: US East
    alert_channels:
      - notification: team-us
      - notification: pager
        include_target: false
```

Leave `alert_channels` out to keep the saved list, and write `alert_channels: []`
to clear it ([rules](M4_BACKUP_CONFIG.md#config-as-code)).

What the list does and does not cover:

- It covers the first notification, reminders, recovery, certificate and
  capacity alerts for monitors on that probe, with the hub up or down.
- The list adds no alerts to a monitor with no channels of its own.
- Escalation steps still use the channels in the escalation policy.
- Checks that run on the hub, folder alerts, aggregate alerts and
  lost-connection alerts keep their own channels.
- An inactive channel in the list sends nothing, and the probe does not fall
  back to the monitor's channels. Deleting a channel removes it from the list;
  deleting the last one brings the monitors' channels back.
- `GET /api/notifications/:id/assignments` lists the probes that use a channel
  under `probes` for admins, so check it before you delete a channel.

Older remote probes need no upgrade.

Saving is not applying. The hub looks for saved changes about every 15 seconds,
then the probe reconnects briefly to take the new configuration. Until it has
applied that, its alerts still go to the previous channels, so the first alert
right after a save or a clear can reach the old channel. A disconnected probe
keeps its previous channels until it reconnects.

To confirm a change, note `applied_revision` from
`phoenix-probe-admin status --probe-id UUID` before you save, then wait until it
is higher. Do not rely on `sync_pending` alone: it compares the last prepared
configuration with the applied one, so it can read `false` until the hub has
prepared the change. A save that does not change what the probe sends, for
example when none of its monitors has a channel, creates no new revision.

An alert that is already waiting to be sent or retried follows the new list as
soon as the probe has applied it. It still goes to a channel that stays on the
list. It is dropped for a channel you removed, and a channel you added gets only
later alerts. So do not remove a channel during an incident if its alert may still
be waiting. This needs an upgraded probe: an older one drops all its waiting
alerts when any of its settings change.

Configuration-as-code and backup export do not carry this list yet. Record it
before you restore a hub from an export.

## Connection-watchdog settings

Migration 060 adds saved per-probe watchdog settings. Enabled remote snapshots now
require the negotiated `watchdog.v1` capability and explicit probe display metadata.
Both source runtimes persist incidents and send on their own: the probe with the
settings it has applied, the hub with the ones that are saved, also while the probe is
away. An alert stays due while none of its channels is on. Edge watchdog history replays without hub redelivery. Saving settings reports
`watchdog_saved`; it never reports an applied receipt or a healthy connection.

`phoenix-probe-admin status --probe-id UUID` includes a `watchdog` metadata object
with its own decimal-string `revision`. A new registration starts at revision
`"0"`, disabled, with 90-second loss, 30-second recovery, zero reminders and no
channels. Read this revision before replacing the whole settings object:

```sh
phoenix-probe-admin watchdog --probe-id UUID --expected-revision 0 \
  --enabled=true --notifications 12,34 --lost-after-seconds 90 \
  --recover-after-seconds 30 --resend-interval 5
```

`--enabled=true|false` must be explicit. Omitted `--notifications` clears the saved
channel set; omitted timing arguments use the defaults above. Resend intervals
are minutes. Unchanged complete settings retain their revision, including
revision zero when saving untouched defaults. A stale revision fails. Enabled
registration is required for writes; disabled registrations retain readable
settings. Registration also accepts `--location` alongside `--name`.

Admins can do the same over HTTP (#120) with an admin session or an admin
write-scope API key. `GET /api/probes/:probe_id/watchdog` returns the saved
settings, and `PUT` replaces them:

```json
{"expected_revision": "0", "enabled": true, "lost_after_seconds": 90,
 "recover_after_seconds": 30, "resend_interval": 5, "notification_ids": [12, 34]}
```

`expected_revision`, `enabled` and `notification_ids` are required
(`notification_ids` may be `[]` for none), so a request cannot clear channels
by leaving a field out. The timing fields are optional and, like the CLI flags,
default to `lost_after_seconds` 90, `recover_after_seconds` 30 and
`resend_interval` 0; both read these from one shared source
(`domain.DefaultProbeWatchdogSettings`). Omitting a timing therefore sets that
default rather than keeping the saved value; an explicit `null` is rejected. Enrollment never turns the
watchdog on and never picks channels. The body must be one JSON object of at
most 64 KiB with no unknown fields and nothing after it (400, or 413 when too
large). A stale revision answers 409 `watchdog_revision_conflict`; a disabled
registration answers 409 `probe_disabled`. A hub that has not wired the
endpoint answers 501 `watchdog_unavailable`; `PROBES_ENABLED=false` answers 503
`probes_disabled`. A 200 means the settings are saved, not applied. The hub prepares
a new revision from them and uses it for its own alert within about half a minute, also
while the probe is away. A connected probe applies it soon after. In the diagnostics of
`GET /api/probes/:probe_id`, `watchdog.config_revision` is the revision that the hub uses,
and `config.applied.revision` is the one that the probe has confirmed.

Channel deletion removes its saved reference and changes the next complete
snapshot without requiring a settings edit. Disabled channels and watchdog-only
templates remain in the complete dependency graph, even with zero assigned
monitors. Settings revisions are separate from complete config revisions and
applied receipts. Do not infer one from the other.

The watchdog measures `lost_after_seconds` (CLI `--lost-after-seconds`) from the
last healthy application-health frame. Before the first healthy frame, it uses
the startup or restore baseline. With 15-second health frames and 5-second idle
checks, a cut is usually detected 75–95 seconds later at the 90-second default.
A frame received 13 seconds before the cut leaves 77 seconds until the deadline.
Scheduling and storage delays can extend detection time. The shortest loss interval is
30 seconds; a shorter one from an earlier version counts as 30. [Watchdog deadline rules](PROTOCOL.md)

Dial or handshake failures back off for 1, 2, 4, 8, 16, then 30 seconds, with
jitter capped at 30 seconds. A validated, authenticated application-health frame
followed by at least one second of session operation resets the next delay to
the first step (1–1.25 seconds). Degraded frames qualify for this reconnect
reset. A handshake alone or an immediate post-health close keeps the escalating
delay. Only healthy frames advance the watchdog's health deadline.

Each side pages after sustained loss of valid application health, and recovery
requires continuous healthy frames for the configured interval. A handshake alone
does not recover the incident. Disable closes an open source incident
administratively without a recovery notification. Remote ACK commands are still
unavailable; no notification contains a remote ACK link. See
[both-side process acceptance](M3_WATCHDOG_ACCEPTANCE.md).

Migration downgrade removes this saved intent, so stop config/runtime writers and
export the settings before rolling back 060. Both up/down migrations leave the
existing incident, source journal, telemetry and delivery tables intact.

## Acknowledge an original remote incident

On the hub, use the existing DB and `PROBE_SECRET_KEY_FILE` configuration. Local
access to that database and key is the operator authority; this does not add an
HTTP endpoint or a new permission flag. Obtain the original `source_alert_id` and
`assignment_generation` from its mirrored regional incident. Allocate one command
UUID and retain it for retries:

```sh
phoenix-probe-admin ack --probe-id "$PROBE_ID" --command-id "$COMMAND_ID" \
  --source-alert-id "$SOURCE_ALERT_ID" --assignment-generation "$GENERATION" \
  --actor "On-call operator" --ttl 24h
phoenix-probe-admin command-status --probe-id "$PROBE_ID" --command-id "$COMMAND_ID"
```

An optional `--note-file` must be a private regular file containing at most 4096
bytes. Actor names are nonblank and bounded to 256 UTF-8 bytes. Lifetime must be
between one second and seven days. Retrying `ack` must reuse the same command ID,
original target, actor, note and lifetime. It returns the original creation/expiry
and current receipt; changed options conflict.

The JSON `command.status` starts as `pending` with `remote_confirmed: false`.
**Remote alerts may continue while pending.** A socket write or mirrored ACK does
not confirm the command. The source's durable result changes that status to
`applied`, `already_applied`, `already_resolved`, `rejected` or `expired` and sets
`remote_confirmed: true`. A request whose lifetime elapsed can remain pending if
its earlier result was lost: retries recover the original receipt without applying
again. A source that never applied the request returns `expired`.

Commands are bound to the original source UUID, assignment generation and durable
stream. Reassignment does not redirect the ACK, and it cannot acknowledge a later
outage. A resolved original returns `already_resolved`. The first operator's ACK
metadata is retained when another command finds an already-acknowledged incident.
Remote notification links remain omitted; watchdog ACK is not implemented by this
positive-assignment-generation wire target.

Both hub and probe must include the command integration. The probe advertises
`command.alert_ack.v1`; older probes retain health/config/replay but do not receive
ACK commands, which stay pending. Hub request storage is bounded to 16,384 rows,
1024 unconfirmed commands and 64 MiB per probe. Confirmed requests and edge receipts
are retained through expiry plus 365 days; unknown results are not discarded to
make room. Reads expose metadata only, not encrypted payloads or operator notes.

An external process campaign should combine replay and command delivery across
a declared partition duration on a fresh disposable database. A short run does
not establish the complete fifteen-minute M3 acceptance; use the testing guide
to define the scenario and observable assertions.

## Rotate a remote runtime credential

Use the hub DB and protection key configuration above. Generate one rotation UUID,
choose a version greater than every previously issued version, and retain both:

```sh
phoenix-probe-admin rotate-credential --probe-id "$PROBE_ID" \
  --rotation-id "$ROTATION_ID" --credential-version "$NEXT_VERSION"
phoenix-probe-admin rotation-status --probe-id "$PROBE_ID" \
  --rotation-id "$ROTATION_ID"
```

The CLI generates and protects the token internally; it never accepts or returns
a plaintext runtime token for rotation. Reuse exactly the same rotation ID and
version after a lost response. Repeating issuance returns the existing operation,
its original command IDs and its unchanged ten-minute overlap deadline. Another
rotation cannot occupy that overlap, and a failed version cannot be reused.

`rotation.state` progresses from `preparing` to `activating` to `active`, or to
`failed` on a durable source rejection/expiry. Pending/healthy authentication alone
does not mean active. Preparation makes the candidate usable during the fixed
window; separate activation promotes it. After successful activation the new
credential remains usable, while the previous one expires at the original deadline.
If activation never commits, the original credential remains current. A request
whose result was lost stays retryable after expiry to recover its original result;
it is not automatically replaced or deemed failed by the hub clock.

Both peers must include `command.credential_rotation.v1` execution support. The hub
tries its protected candidate after confirmed preparation and can recover an
activation result after restart. Only a pinned HTTP authentication rejection
before websocket admission permits trying the saved current credential. Network,
key, pin and storage failures do not weaken that rule. After the receipt write,
the source quiesces further effects; the hub closes after durable confirmation,
with a bounded source forced-close fallback. Neither close nor timeout confirms
an operation.

`command-status` accepts the rotation's prepare/activate command IDs. `blocked`
means activation awaits preparation. `canceled` with `remote_confirmed: false`
means it was canceled locally after preparation failed; the source did not report
activation. Rotation tables and referenced command bodies are retained and bounded;
migration 062 refuses downgrade while a rotation, credential command or unpromoted
version high-water would be lost. Stop writers and preserve the hub key and edge
identity/database together for any operator migration/recovery work.

Use an external replay/credential-rotation campaign with fresh candidate binaries,
a private output directory and disposable MariaDB to exercise queued rotation,
both-side restart and subsequent telemetry. See [hub acceptance](M3_HUB_CREDENTIAL_ACCEPTANCE.md) and
[the retrospective](../postmortems/2026-09-21-m3-integration.md#credentials-and-certificates). Certificate rotation is described below; the implemented
[explicit reset workflow](M3_HUB_RESET_ACCEPTANCE.md) covers stream recovery.


## Certificate rotation

With the established hub DB/key environment, issue a new stable operation:

```sh
rtk proxy ./phoenix-probe-admin rotate-certificate --probe-id <uuid> --rotation-id <uuid> --certificate-version 2 --valid-for-days 365
rtk proxy ./phoenix-probe-admin certificate-rotation-status --probe-id <uuid> --rotation-id <uuid>
```

Choose an explicit UUID and a version greater than every attempted certificate
version. Reuse the exact UUID/version/validity on retries. The result's
`certificate_rotation` view includes public fingerprint/expiry, command IDs and
`preparing`, `activating`, `active` or `failed` state. Private keys remain protected
on the edge. Neither side generates a replacement identity on reconnect.

The hub queues only preparation initially; activation has a reserved ID and
capacity but no dispatchable payload until the prepared fingerprint is confirmed.
Only a durable activation result promotes the current hub pin. The same runtime
credential is resealed under it; credential version, stream and accepted config
do not change. Use `command-status` with each saved command ID to inspect actual
remote confirmation. A successful TLS handshake is not an activation receipt.

The fixed ten-minute window begins at command creation. Credential and certificate
rotations cannot overlap. After a lost activation result the hub tries the prepared
pin, including after cold restart and overlap expiry. It may retry the old pin
only after a pre-HTTP pin mismatch and while the original window remains open.
A source that never activated before expiry can require explicit verified
operator recovery; retries never extend trust or bypass pin/expiry checks.

Preserve the hub key/database and edge identity/key/database together. Migration
063 refuses downgrade while any certificate operation/command, expiry or version
high-water would be lost. Run certificate acceptance separately from credential
acceptance, because both respect the exclusion window. An external replay and
certificate-rotation campaign needs candidate binaries and a fresh disposable
MariaDB database/private output directory; follow the testing guide.
See [acceptance](M3_HUB_CERTIFICATE_ACCEPTANCE.md) and
[retrospective](../postmortems/2026-09-21-m3-integration.md#credentials-and-certificates).
