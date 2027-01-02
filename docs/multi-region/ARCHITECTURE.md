# Multi-region probes — architecture

Status: design contract spanning implemented M0–M3 and later M4–M9 work. [Current status](IMPLEMENTATION_STATUS.md) defines accepted scope; baseline and precedence are in [the index](README.md). The concrete wire contract is in [PROTOCOL.md](PROTOCOL.md), and delivery gates are in [IMPLEMENTATION_PLAN.md](IMPLEMENTATION_PLAN.md).

## 1. Requirements and guarantees

Phoenix must support a private Kubernetes hub with outbound Internet access and zero public inbound endpoints, plus public VM probes running the same Go checker and notifier implementations. An operator can assign an internal target only to `local`, an external target only to a remote probe, or a shared target to several probes. Each probe measures and alerts from its own network perspective.

The following guarantees are required:

1. An enrolled probe continues its accepted checks, maintenance evaluation, and direct notifications after losing the hub, including across a probe process restart with an intact data directory.
2. Each regional result is attributed to an authenticated probe and an authorized assignment generation. A probe cannot submit results for arbitrary monitor IDs.
3. Remote UP results cannot reset another probe's retries, close another regional incident, or overwrite its certificate/capacity state.
4. Acknowledged telemetry survives a hub process crash under the configured database durability guarantees. Retried telemetry does not count twice.
5. Historic replay updates history and aggregates without producing obsolete live notifications.
6. Defaults preserve today's local-only installation. A remote deployment needs no direct access to the hub database or Redis.
7. The UI identifies stale evidence, configuration lag, queue pressure, and uncertain notification delivery.

There is no guarantee of immediate failure detection, exactly-once delivery through every external notification provider, or unlimited offline history on finite disk. Alert delivery requires the probe to reach its configured provider. Control-plane availability during total hub failure and cross-region database replication are separate scope.

## 2. Deployment and topology

```mermaid
flowchart TB
  UI[Private management UI] --> API[Hub API and AccessService]
  API --> DB[(Hub MariaDB or SQLite)]
  DB --> HC[Hub probe connector owner]
  LS[Local scheduler: probe local] --> LP[Local regional pipeline]
  LP --> DB
  LP --> N[Notification providers]
  HC -- Outbound authenticated WSS --> PS[Public VM probe listener]
  PS --> ES[Edge scheduler and regional evaluator]
  ES --> ED[(Edge SQLite: config, state, queues)]
  ES --> N
  ED -- Results over established duplex connection --> HC
```

### 2.1 Network contract

- The hub initiates the TCP/TLS/WebSocket connection. Both participants send data after it is established. The probe does not try to dial a private hub address on reconnect.
- Default example listener is `:8443`; the endpoint is configurable, including `:443`. Kubernetes NetworkPolicy, enterprise egress rules, DNS, proxies, and VM firewalls must permit the selected path. NAT alone does not imply that permission exists.
- A VM needs one inbound runtime listener. Optional SSH installation additionally needs temporary or managed inbound SSH access; it is not covered by the runtime port.
- The V1 listener serves the probe protocol and minimal health routes. It exposes no admin dashboard, registration API, configuration export, or arbitrary command runner.
- WebSocket ping/pong detects transport liveness. Application health messages additionally report scheduler health, durable-ingest readiness, and progress. A responsive socket does not prove the hub can save data.
- Reconnect uses exponential backoff (1, 2, 4, 8, 16, 30 seconds), with ±25% jitter clamped to 1–30 seconds. Reset to the first step after a validated, authenticated application-health frame and at least one subsequent second of session operation. This proves connection stability, not healthy execution: degraded frames also qualify, while handshake-only or immediate post-health failures retain the escalating backoff. Watchdog recovery remains independent. All loops stop on context cancellation.

### 2.2 Process modes and packaging

The hub gates `all`, `api`, and `worker` in `internal/bootstrap/run.go`. M2 implements
`cmd/probe/main.go` as a dedicated executable with separate edge bootstrap. The
all-in-one app does not dispatch `MODE=probe`; use the dedicated executable. It
does not create users, require a JWT secret, embed the frontend, start hub rollups,
or connect to MariaDB/Redis. Explicit init creates identity/key/storage; ordinary
run only opens intact retained state. See [M2 operator guide](M2_OPERATOR_GUIDE.md).

Keep existing all-in-one and split API/worker image behavior. A probe artifact must use the worker-compatible checker/notifier runtime, an edge SQLite directory, and its own listener. It need not carry frontend assets. An optimized image is optional; shared implementation is required.

Hub connector ownership runs in `all` or `worker`, never on every API replica. It uses the existing configured hub database for a per-probe connection lease. Redis remains only the optional intra-hub event bus; WAN data never relies on it.

### 2.3 Logical identity and ownership

| Identity | Lifetime and purpose |
|---|---|
| `hub_id` | Stable installation UUID in the hub database; identifies the authority whose configuration a probe accepts |
| `probe_id` | Stable public identifier for a vantage point; reserved `local` for today's execution site |
| `worker_id` | Replaceable executor within one hub deployment; never used as regional identity |
| `stream_id` | Random persisted epoch for one probe's telemetry sequence; survives ordinary process restarts |
| `seq` | Monotonic positive signed 64-bit counter within that stream; allocated transactionally on SQLite, encoded as a decimal string on the wire; zero is reserved for the initial cursor |
| `assignment_generation` | Increases when an assignment is removed/recreated or its execution identity changes; rejects stale work |
| `connection_generation` | Hub DB fencing token increasing on connector takeover; prevents old owners issuing commands |

One running process may own one edge data directory. Enforce an exclusive process lock. Running two copies of the same probe identity with copied SQLite files is unsupported and must trigger a duplicate-session diagnostic. A replacement VM enrolls with a new stream epoch through an explicit reset flow; it never silently resets a sequence to zero.

For local HA, multiple workers can share the `local` vantage using DB-leased monitor assignments. Remote probes own their assigned execution locally; a hub worker losing a lease must never steal checks assigned solely to a remote vantage. Connector failover and check execution are separate leases.

## 3. Hexagonal integration

### 3.1 Existing seams verified against the application

| Current source | Consequence for this feature |
|---|---|
| `internal/core/services/heartbeat_service.go`, `Record(ctx, monitor, result)` | Constructs `Time` from now, derives retries from `GetLatest(monitor.ID)` or regional state, stores a result only if the assignment generation is unchanged and the monitor is still checked as in the executed configuration revision, dispatches immediately; not an API for ingesting pre-evaluated remote history |
| `internal/core/services/notification_dispatcher.go` | Availability attempt throttles now use monitor/probe/generation; the dispatcher rejects remote heartbeats. Lifecycle binds the heartbeat assignment; escalation inherits incident identity and checks current local ownership before delivery |
| `internal/adapters/repository/{mariadb,sqlite}/repo.go` | Latest/history readers and rollup persistence currently have one monitor dimension |
| `internal/adapters/repository/mariadb/migrations/001_init.up.sql` | Heartbeats use second-precision partitioned time; rollups have an auto-increment ID and a separate unique `(monitor_id,bucket)` key |
| `internal/adapters/scheduler/{local,sharded}.go` | Monitor scheduling and leases require assignment-aware filtering and capture applied configuration revision, assignment generation, and resolved proxy at schedule time |
| `internal/core/services/{certificate_alert_service,monitor_condition_service}.go` | Auxiliary state and notification suppression also need regional identity |
| `internal/core/services/{monitor_stats_service,monitor_group_service,insights_service}.go` | Consumers need explicit regional or aggregate semantics, preserving current batched-query performance |
| `internal/adapters/ws/{events,wire}.go` | Browser protocol and wire mapping are separate from internal bus payloads; extend both |
| `internal/core/services/{configascode_types,backup_service}.go` | Assignments need portable identifiers, export/import rules, and secret handling |

### 3.2 New responsibilities

Pure types belong in `internal/core/domain/`: Probe, ProbeAssignment, RegionalObservation, RegionalState, ProbeStatus, StreamCursor, ScopedAlertIdentity, and aggregate-health policy. No JSON tags, socket objects, SQL types, or encryption code belong there.

Add narrow ports only where two adapters or a meaningful test fake need them:

| Port responsibility | Required operations, each with context for I/O |
|---|---|
| Probe registry | Get/list/create/update registration, with secrets excluded from public views |
| Assignment repository | Read/replace effective assignments and generations atomically |
| Regional commit | Atomically commit observation, state transition, stream record, and notification intent |
| Remote ingest | Atomically deduplicate a batch, store history/mirrors, update cursors, and mark aggregates dirty |
| Probe configuration store | Read and install a complete versioned snapshot atomically |
| Durable queue | Read batches, acknowledge ranges, and persist declared retention gaps |
| Connector ownership | Runtime epoch across retries; child session generation per connection |
| Probe transport | Open a session, send a typed application message, and close it |
| Credential store | Read/write/rotate protected connection credentials |

Keep interfaces small; do not make a single probe repository responsible for transport, SQL transactions, cryptography, and notification delivery. Multi-write transactions are exposed as explicit atomic domain operations implemented by adapters, not raw database handles passed into services.

Use services for ProbeService, ProbeConfigService, RegionalCheckService, ProbeIngestService, ProbeHealthService, and MonitorHealthService. Existing checker and notifier interfaces remain reusable. Implement TLS/WebSocket in `internal/adapters/probe`, edge persistence in `internal/adapters/repository/edge`, and secret protection in an auth/security adapter. Composition happens through command/bootstrap wiring.

### 3.3 Two recording paths

**Local or edge evaluation:** schedule assigned work, run a checker, normalize the result, evaluate regional retries/conditions/maintenance, and atomically store the observation, regional state, incident transition, and durable notification intent. Publish UI/event-bus hints only after commit. Notification I/O runs outside the database transaction and outside shared locks.

**Hub remote ingest:** authenticate the connection; authorize assignment identity; validate the already-evaluated observation and its bounds; persist it idempotently with original observation time; update permitted projections and historical aggregates; mirror regional alert/delivery events. Never call the current `HeartbeatService.Record` on a remote payload. Never repeat provider delivery for a mirrored regional event.

The checker names a failure class (`timeout`, `dns`, `connect`, `blocked`, `tls`, `proxy`, `auth`, `http_status`, `redirect`, `keyword_missing`, `json_assertion`) in `CheckResult.Failure`. The edge scheduler renders it in fixed wording and drops the checker's own message, which may quote credentials or a response body. An HTTP status and "redirected to a different host" are included; the host itself is not, because a probe cannot see whether the monitor's owner may read response content (#88). The hub keeps the checker's message.

The local-only path must preserve its public behavior and regression tests. Refactor shared retry/condition evaluation into a pure service operation before adding remote transport, so local and remote execution follow one rule set.

## 4. Regional and overall health

### 4.1 Regional state

The authoritative key is `(monitor_id, probe_id, assignment_generation)`. Track the last sequence, observed time, accepted config revision, effective status, consecutive failures, active alert identity, last successful check, and freshness separately.

- Preserve existing `DOWN=0`, `UP=1`, `PENDING=2`, `MAINTENANCE=3`. Add `UNKNOWN=4` explicitly; update every exhaustive consumer before emitting it on existing routes or browser events. The foundation may reserve the value without changing legacy wire mappings. Never renumber stored values.
- Preserve current retry semantics: DOWN becomes confirmed only when consecutive failures exceed `max_retries`; retries remain PENDING. `upside_down` and accepted HTTP codes retain their present behavior.
- The hub and every remote probe pace checks with the same rule (`services.NextCheckDelay`): `retry_interval` while PENDING, `interval` otherwise, and a bounded backoff after an HTTP rate limit.
- Default result freshness is `max(90, 2 * max(interval, retry_interval) + ceil(timeout))` seconds. Freshness concerns observed check age, not receipt of an arbitrary WebSocket message.
- A disconnected probe may still have fresh last-known evidence until that deadline; display its disconnected connection state separately. At the freshness deadline, the hub projects UNKNOWN. The initial pure evaluator treats future-dated observations as UNKNOWN until their timestamp is reached, and permits an explicit diagnostic to invalidate otherwise recent evidence.
- Maintenance is evaluated from accepted configuration. It suppresses notifications and appears explicitly; it never resets another region's incident history.
- Administrative pause is a separate execution state. Paused assignments do not participate in quorum and do not masquerade as failing probes.
- Significant clock error, missing assignment acknowledgement, a retention gap covering the current evidence, or execution failure can make a regional view UNKNOWN with a reason.

### 4.2 Aggregate policy

V1 supports `any_down` and `all_down` for displayed monitor health. `any_down` is the default. The eligible set contains active, assigned probes; maintenance and explicitly paused assignments are handled separately, while stale assignments remain UNKNOWN and cannot be silently discarded to make an ALL policy pass.

| Evidence | `any_down` | `all_down` |
|---|---|---|
| All eligible evidence fresh UP | UP | UP |
| At least one confirmed DOWN and at least one UP | DOWN | UP |
| All eligible probes confirmed DOWN | DOWN | DOWN |
| DOWN plus UNKNOWN/PENDING, no UP | DOWN | UNKNOWN if any UNKNOWN; otherwise PENDING |
| UP plus UNKNOWN/PENDING, no DOWN | UNKNOWN if any UNKNOWN; otherwise PENDING | UP |
| All evidence UNKNOWN | UNKNOWN | UNKNOWN |
| All evidence PENDING | PENDING | PENDING |
| UNKNOWN mixed with PENDING, no confirmed UP/DOWN | UNKNOWN | UNKNOWN |
| All assigned probes in maintenance | MAINTENANCE | MAINTENANCE |
| All assignments administratively paused | UNKNOWN with `no_active_assignments`; display execution paused | UNKNOWN with `no_active_assignments`; display execution paused |
| No assignments | Reject configuration; never return a healthy empty quorum | Reject configuration |

For mixed maintenance and active assignments, evaluate the active set; disclose the maintenance count. An `all_down` UP with one working region and one failed region still exposes degraded regional coverage in the view. The overall policy determines service availability; regional failures remain visible and may page independently.

Keep the last confirmed incident through UNKNOWN or PENDING. Neither state sends a recovery. Recovery requires a fresh policy-satisfying UP. A policy or assignment change is an administrative recalculation, not evidence that a target recovered; it closes an obsolete aggregate incident with an administrative reason and evaluates subsequent fresh evidence before creating a new one.

### 4.3 History, latency, and uptime

Regional charts read a selected probe. Overall charts use derived availability intervals, not a union of raw heartbeats from several probes. Do not average all probe samples into a single uptime percentage: faster intervals and more probes would change the denominator.

Report `uptime_percent` over known UP/DOWN duration, plus `coverage_percent` and explicit unknown/maintenance duration. Define known duration as UP + DOWN and unknown duration as UNKNOWN + PENDING + administratively paused duration. Coverage is `100 * known / (known + unknown)`; maintenance is excluded from both percentages. Return null uptime when there is no known duration, and null coverage when its denominator is zero (including an all-maintenance or zero-length window). Count each assigned probe in exactly one state bucket, including an explicit paused bucket. Keep per-region latency series; V1 does not invent an aggregate ping from incomparable vantage points.

Historical overall status is reconstructed from regional transitions, assignment/policy effective-time history, and freshness expirations. Late data can improve the historical answer but cannot rewrite the fact that operators had missing evidence at the time; retain receipt time for diagnostics. Do not let added probes retroactively participate in periods before their assignment.

Assignment history stores a complete membership snapshot per set revision on `[started_at, ended_at)`. Replacement closes all previous members and opens the new set at one UTC microsecond boundary in the same transaction, preserving generations of retained members. Policy-only changes also create a revision. No-op and failed replacements create none. Boundaries increase even if the hub clock moves backward. Migration `040` can recover only the current set starting at its last edit; it cannot infer earlier removed members or policies. Missing historical membership contributes UNKNOWN duration with `missing_assignment_history`, zero counts and revision zero (the `any_down` policy field is a placeholder, not evidence of an old policy). The fallback to legacy local membership applies only when no assignment set exists.

Latest current state is selected by authenticated stream/assignment identity and monotonic sequence, not the hub insertion ID. Ordered historical rows still use deterministic `time, id` tie-breaks within a region. Stream sequencing determines same-probe state even if the wall clock moves backward. Reject unreasonable future times from live projection, preserve diagnostic evidence, and avoid negative duration intervals.

## 5. Alert ownership and incident lifecycle

### 5.1 Default policy

Each probe delivers its own regional availability, certificate, and capacity alerts in both connected and disconnected modes. The hub mirrors these records for inspection. The local probe follows the same ownership rule. Add region name, scope, source incident ID, and check time to alert context without changing provider interfaces.

A remote probe may have its own alert channel list (migration 111/112). While the list is non-empty, it replaces the direct channels of every monitor on that probe for the probe's regional alerts. An empty list, the default, keeps each monitor's own channels. A list adds no alerts to a monitor with no channels of its own, so attaching a channel to a probe never starts alerts for a monitor an operator left quiet. The hub resolves the list while it builds the probe's configuration snapshot, so the choice is durable on the edge, works with the hub down, and needs no wire or capability change. It does not change hub-run checks, aggregate or folder alerts, escalation steps, or connection-watchdog alerts, which keep their own channels.

Default monitor delivery mode is `regional`. Aggregate monitor paging is a follow-on option with explicit `aggregate` or `both` selection. Hub folder alerts remain hub-owned and derive from overall monitor health. A regional recovery cannot resolve a folder or public status-page incident unless the overall recovery policy is satisfied.

Use `(scope, monitor_id, probe_id, source_alert_id)` as the logical incident identity; hub mirror IDs are distinct from source IDs. Scope values are `regional`, `aggregate`, and `probe_connection`. The existing group-alert mechanism keeps its group identity. Certificate and condition incidents also include their condition/threshold identity.

This delivery scope is a new field, separate from the current `AlertContext.AlertScope` / `alert.scope` template variable, whose `monitor` and `group` meanings must remain compatible. Add `alert.delivery_scope`, `alert.source_id`, `probe.id`, `probe.name`, and `probe.location` variables. A connection-watchdog alert uses an explicit probe entity context, never a fabricated monitor row or an invented checker type.

Migration 044 adds probe/generation identity to availability alerts and composite open-incident uniqueness. Existing rows backfill to local generation one, preserving IDs, tokens, times and child escalation progress. Unbound compatibility reads list local history and resolve open incidents only for the active local generation. Bound repositories address an exact assignment. A retained local token affects only its original incident; remote token lookup is disabled. Hub escalation claims exclude remote incidents and the runner cancels obsolete local generations before sending. Removed assignment incidents remain retained history, without inventing a recovery. Storage binding does not authenticate or authorize an executor.

Migration 046 assigns every legacy alert an immutable `source_alert_id` UUID and
`transition_version` baseline of one, preserving its API ID, ack token, regional
identity and escalation child. Lifecycle changes increment the version atomically;
repeated writes keep it stable and exhaustion fails closed. Source lookup retains
the repository's local or exact assignment scope. This mapping does not itself
publish a regional incident. Future lifecycle/escalation publication must share
one transactional version owner. A stopped downgrade refuses IDs referenced by
`probe_incidents`; unreferenced IDs/versions may reset after downgrade/re-upgrade.
Do not publish source identities without their durable incident record.

### 5.2 Durable delivery

Persist incident changes and delivery intents with check state before attempting I/O. Delivery intents have stable IDs, channel identity/version, incident identity, event kind, attempt count, next attempt time, and outcome. Retry transient errors with bounded exponential backoff; permanent provider validation failures become visible failed delivery records. Secret rotation is versioned so queued intents do not leak or resurrect removed credentials.

Local availability intents retain their original document revision as immutable
replay identity; that revision is **not** a channel-specific rotation counter.
Before sending across a local configuration refresh, the consumer authenticates
the channel and referenced template in every retained applied revision from the
intent's origin through the current graph, ignoring document-wide version fields.
Unrelated monitor/dependency edits therefore do not discard queued alerts, while
channel rotation, disable/restore, template changes or missing historical evidence
fail closed. Source drift before refresh remains retryable. Final local provider
authorization repeats the comparison inside its existing configuration-authority
transaction and still checks current claims, generation, monitor activity, channel
links, incident lifecycle and source gates. It sends only current authenticated
settings and does not rewrite the intent's original identity. An applied revision
never changes, so each of the two checks opens it only once and then compares
digests of its channels. Otherwise every save since the alert was queued would make
both checks longer, and they lock all settings. The encoder and configuration
protector are explicit adapter dependencies; without them, cross-revision work
remains ineligible.

A remote probe applies the same rule to its own queued alerts, and so does the hub
to its alerts about a probe's connection. The probe walks the snapshots it retained
since the alert was queued; the hub walks the ones it prepared for the probe since then.
The probe need not confirm them: while the connection is lost, it cannot. Each must hold the same active channel
and template, ignoring revisions and display names. The current graph still decides
whether the monitor, link or escalation step, assignment generation, maintenance state
and incident allow a send, and supplies the settings used. It also has to keep that kind of alert turned
on: a certificate incident stays open after certificate alerts are turned off, and a
capacity incident closes only at the next check. A setting counts only for the monitor
type that uses it, because configuration-as-code keeps old settings when it changes a
monitor's type. A snapshot that is missing or cannot be
authenticated proves nothing, so the alert is superseded; a failed storage read leaves
it queued. If a configuration is applied between that check and the final
authorization, storage reports a stale graph and the alert is evaluated again instead
of being retired. The probe keeps every later snapshot while an older alert is
unfinished. The outcome still carries the original channel version, so the wire format
and hub replay checks do not change.

A superseded alert is never sent later, because it may be wrong by then. For its channel
it counts as never raised: the next check that confirms the problem, after any retries,
queues a new alert for the same incident. A channel qualifies while the incident is open
and all of its alerts for that incident were superseded. If that is true of every channel
that had an alert, nobody knows about the problem, and all channels that are linked and
active now get the new one: the old channel may have been replaced. Escalation steps don't
count for that, because they have their own channels. A capacity incident changes
between warning and error, so there only the alerts of the channel's newest incident
version count, or of the newest version at all. The rule covers regional alerts: outages on the hub and on a probe, and a
probe's certificate and capacity incidents. An aggregate incident does not need it: a
settings change closes the incident, and a monitor that is still down opens a new one.
The usual conditions still apply: nothing is queued in a maintenance window, after an
acknowledgement or a recovery, or for a channel that is no longer linked or active. A
recovery alert or an escalation step that was superseded stays superseded. A recovery alert
that still waits for its retry is superseded once the next outage of the same monitor, probe
and assignment generation is open, because the monitor is not up anymore. The summary for a
channel that never got the outage alert is still sent: it says when the outage began and
ended. For an outage,
the new alert also restarts the monitor's reminder interval. Metadata cleanup on the
probe keeps the newest sent or superseded alert of each channel while its incident is
open, because it is the only record of whether the alert is due.

The alert for an outage, a capacity problem or a certificate stays due as well if it had no
active channel to go to. The first check after a channel is active raises it, once, if the
problem is still there and nobody has acknowledged it. A channel that is turned on after
another one got the alert receives the next one. There is no queued alert that shows this
state, so each path keeps its own mark. A hub with remote probes set up
(`PROBE_SECRET_KEY_FILE`) queues the outage and escalation alerts of monitors; it stores the
time of the last alert only together with a queued one. A hub without them sends every alert
right away; it leaves `initial_notified_at` empty. A folder's `last_status` does not change to
down. On a probe the outage and capacity cursors only move with an alert, and the certificate
cursor has `alert_due_version`. Only an escalation step is different: it is used up if all its
channels are off when it is due.

An alert about a lost connection between the hub and a probe follows both rules as well, on the
hub and on the probe: it stays due while it has no active channel, and a dropped one is raised
again for its channel. If all of them were dropped, because the channel was replaced for
example, the channels that are chosen now get the alert. An alert that failed for good is not
raised again; only a reminder follows it. The hub sends its own alerts with the newest
settings that it prepared for the probe. It prepares them at every attempt to connect, so a
channel that is turned on while the probe is away counts after about half a minute. A probe
that never applied any settings is not watched.

A hub process sends the queued alerts one after the other for each channel. Channels do not
wait for each other, so one that hangs delays only its own alerts. A folder alert is not
queued: it goes to one channel after the other. With several hub processes, a channel can get
several alerts at the same time. An alert is claimed right before it is sent, for one minute. A
send ends after 30 seconds at the latest, so the claim outlasts it even for another hub process
whose clock is [30 seconds ahead](M6_OPERATOR_REQUIREMENTS.md#4-clock-synchronization). The
hub's clock writes the due time and the end of the claim, and only that clock judges them: the
database clock is never exactly the same. Probe connection alerts and the optional aggregate
alerts (`PROBES_AGGREGATE_PAGING_ENABLED`) work differently. They are sent one at a time over
all channels, and their claims use the database clock.

A probe works through its own queue in the same way, with 16 channels at the same time at most.
One dispatcher sends its regional and its probe connection alerts.

A probe runs up to 32 checks at the same time. The monitor that is due the longest goes first, so
every monitor gets its turn when many checks wait for their timeout. New settings make all
monitors due, and one that is overdue keeps its place.

A sent, failed or dropped alert stays in the hub's queue for seven days. A job deletes older
ones every hour, in batches of 1,000. While an outage goes on, each channel keeps its newest
alert with each of these outcomes, for the outage and for a recovery, because they tell whether
somebody knows about it. The outcomes of all sends stay in `probe_delivery_events`. The hub
looks for due alerts every second, separately for each unfinished status, and an index by status
leads it past all finished ones. A claim uses the index by due time instead. That one has the
right order, so MariaDB does not lock every due alert to sort them. A probe cleans its own queue
too. There, the seven days count from the outcome, and a longer
`PROBE_TELEMETRY_RETENTION_HOURS` applies to the alerts as well. While a problem is open, the
probe keeps the last outage alert that each channel got, and until somebody acknowledges the
problem also each channel's newest alert, unless that one failed. All alerts about a lost hub have
the same source sequence, so none of them counts as the newest. There, the probe keeps one alert
with each outcome for every channel.

Every applied settings change stores a full copy of the settings, once for each probe that it
concerns. A job deletes old copies every hour, together with their receipts and the rows for
each monitor. A copy goes once a newer one has been in use for seven days. The hub keeps the
active copy and every newer one, all copies since the oldest unfinished alert was queued, and
those of open incidents and of the watch over the connection. It also keeps what a probe may
still need: a result whose copy is gone would be refused for good. A probe sends its results in
order, so the hub counts the seven days back from the newest one that has arrived. While a
probe is lost, nothing more is deleted for it, however long it keeps its results
(`PROBE_TELEMETRY_RETENTION_HOURS`).

Only the sends and the storing of their results run side by side. The hub process claims and
checks one alert at a time. The checks lock all settings, and on MariaDB a save that adds a
row, such as a channel to a monitor, only gets in while nobody holds these locks. Checks that
overlap would keep it waiting until the last alert of a burst is sent. The two checks of an
alert follow each other directly, because the alert starts again if other settings are applied
in between. If a database call hangs, the next alert waits for five seconds at most.

Between saving settings and applying them, no alert passes the checks before a send
(`ErrSettingsNotApplied`). This normally takes a moment. The alert keeps its claim and is
tried again every second, for up to 15 seconds. After that, the hub claims no alerts until
the settings are applied: every claim counts as one of the five tries of an alert. The
checks report the same error if they lose against other changes four times in a row.
MariaDB ends such a transaction whenever it had to wait for somebody who changed settings,
because a `SERIALIZABLE` transaction takes its snapshot before it waits.

On the hub, new settings do not change an open outage. Its version moves only when the
outage is acknowledged or ends, because final authorization accepts an alert only for
the current version. A new version for every settings save would block all alerts of the
outage that are still waiting.

V1 availability beats and notification intents are separate queues. Provider unavailability cannot block recording checks or telemetry replication. After a process crash following provider acceptance but before local acknowledgement, a duplicate external notification is possible unless that provider supports a usable idempotency key. Do not claim exactly-once external delivery.

When an old DOWN notification remains queued after its incident has resolved, replace unsent obsolete availability/resend intents with one delayed incident summary containing outage and recovery times. Never send an old DOWN followed by a misleading current recovery storm. Certificate and capacity notifications similarly re-evaluate whether the condition still warrants delivery.

The M1 storage subset (`045`) implements `probe_delivery_intents` separately from
`probe_delivery_events`. Both regional recording ports can commit an optional
availability incident transition and up to 100 channel intents with the check.
The local port also includes heartbeat and sequence allocation. Intent identity,
assignment, source stream/sequence, check output/time/status, and outage timing
are captured together. Channel versions equal the accepted config revision;
storage checks that equality but does not construct or authorize configuration.
Mirroring outcomes cannot enqueue work or complete source-owned work.

Claims are scoped to one probe and the current assignment generation, ordered by
due time, creation time, then delivery ID. They reserve at most 100 rows for up
to 15 minutes, with a fresh opaque token and monotonically increasing attempt.
SQLite locks the writer before reading; MariaDB uses ordered row locks with
`SKIP LOCKED` and a scalar assignment lookup to avoid locking a shared assignment
through a semijoin. That lookup is a consistent read, so it opens a read view
partway through the locking scan. With `innodb_snapshot_isolation` (default ON
since MariaDB 11.6.2), a row another transaction committed after that view fails
the scan with Error 1020. No isolation level avoids it: READ COMMITTED's
statement view and SERIALIZABLE both raise it. A claim is database-only work, so
it reruns whole, up to four attempts with growing, jittered pauses. Finished
rows stay in the table, and a claim has to pass all that are older than its
first due row. So the hub looks for the oldest due time once a second, without
locks (`OldestDueDelivery`). Its claims start there and leave out channels that
are busy (`ClaimNextDelivery`). Completion checks the token, attempt and lease
interval and atomically writes the outcome and queue state. On MariaDB it locks
the probe's registration before the incident, because the outcome refers to
both. The checks before another send for the same incident use that order, so a
settings save that waits for the registration cannot close a lock cycle.
Identical completion receipts are
idempotent; a stale or conflicting receipt fails. Queue times use UTC microseconds
on both engines. Retrying results require a later due time and a bounded diagnostic
code; no raw provider errors or provider credentials are persisted in this queue.

This is a storage contract, not an enabled delivery worker. The live local
dispatcher still uses its existing alert and throttle paths. Before switching it,
implement versioned channel/config ownership and connect the `046` source identity
mapping to transactional lifecycle/resend/escalation planning, obsolete-intent
supersession and delayed summaries, and a consumer that revalidates lifecycle,
assignment and channel version before I/O. A claim does not fence I/O already in
flight or decide whether a pending DOWN remains worth sending. Retry backoff,
provider error classification, auxiliary intents and remote activation remain
later integration. No exactly-once external delivery guarantee follows from a
lease receipt.

The M3 watchdog provider increment adds `AlertScopeProbe` separately from delivery
scope, explicit probe name/location/source identity, the designed template variables,
and probe-shaped webhook output. Existing provider adapters render probe connection
loss/recovery without inventing monitor context. `ProbeWatchdogDeliveryService`
reuses the source outbox and rechecks the exact graph (the applied one on a probe, the
newest one prepared for the probe on the hub), active channel/version, source incident/transition, ACK and current owner/claim before a bounded send.
ACK supersedes DOWN; an acknowledged incident's genuine recovery remains eligible.
One ten-second context covers authorization and provider I/O. Both claim and hub
parent leases must cover that budget; no DB lock spans the request. Hub watchdog
claim/reclaim/finish authority uses database time, while outcome timestamps retain
the source wall clock. Legacy non-watchdog claim semantics are unchanged.

The hub delivery worker shares cancellation and join lifetime with the stable
watchdog owner, independently of timer persistence. The edge delegates watchdog
items from its existing dispatcher. Watchdog mirror replay and enabled both-side
process acceptance now pass. See
[delivery verification](M3_WATCHDOG_DELIVERY_ACCEPTANCE.md) for the executed scope;
this does not promise exactly-once external notification.

### 5.3 Acknowledgement and escalation

Regional acknowledgement requested through the hub is a durable, idempotent command to the owning probe. The hub returns a command receipt and displays `pending` until the probe confirms applying it. During a partition, an operator cannot assume a queued acknowledgement has already stopped remote resends/escalations. Include a warning next to that pending state in the UI.

Probe acknowledgement state and escalation progress survive restart. The edge runs applicable accepted escalation policy and monitor-channel configuration; group-wide escalation remains hub-owned. Commands carry source incident identity and assignment generation, so a delayed acknowledgement cannot acknowledge a new outage. An incident already resolved returns an idempotent `already_resolved` result.

Existing local acknowledgement links use opaque database tokens, not signatures, and retain their behavior. Remote regional acknowledgement URLs are deferred from V1: omit them from remote notifications, even when the channel requests a link. Use the authenticated hub command after the source incident has been mirrored. A future link mechanism must define scoped authority, expiry, and offline-created incident lookup before activation; never distribute a hub-wide signing secret to probes. Surface this limitation in remote channel configuration.

## 6. Watchdogs and offline operation

**Current implementation:** enabled `watchdog.v1` configuration, source timing,
durable both-side delivery and edge-to-hub watchdog mirroring are verified by
[the real partition/restart acceptance](M3_WATCHDOG_ACCEPTANCE.md). The storage
prerequisite descriptions below record earlier implementation stages; their
activation guards have now been removed for complete metadata/capability graphs.
Edge migration 006 now persists immutable ACK receipts with source effect and
transition in one transaction. An independent incident-version CAS protects
in-flight checks; recovery retains ACK metadata, and final regional delivery
authorization suppresses DOWN if ACK committed first. Receipt storage is bounded
at 16,384 rows, with expiry plus the maximum 365-day telemetry horizon retained.
Hub migration 061 and the operator CLI now issue/read protected exact ACK
commands. The current connector fences retry and result writes; peers advertise
`command.alert_ack.v1` before dispatch. Source execution and authorized mirror
replay are integrated, with pending telemetry permitted before the control result.
Only the durable source result sets remote confirmation. See
[source ACK acceptance](M3_EDGE_ACK_ACCEPTANCE.md) and
[command acceptance](M3_COMMAND_ACCEPTANCE.md).

Edge migration 007 adds digest-only credential preparations, irreversible overlap
retirement and a durable version high-water. Source prepare/activate effects share
the command receipt transaction. Atomic credential/session admission returns the
fixed overlap deadline, and successful commands force reauthentication. The probe
advertises `command.credential_rotation.v1` with this source path wired. Hub
migration 062 now supplies protected issuance, candidate selection, fenced result
promotion and lost-result recovery; see [hub acceptance](M3_HUB_CREDENTIAL_ACCEPTANCE.md).

Edge migration 008 adds the certificate storage foundation: locally generated
P-256 private keys encrypted with a distinct purpose under the local protection
key, atomic prepare/activate receipts, fixed overlap and retained version high-water.
The active journal row survives cleanup. Bootstrap identity files remain immutable.
The source TLS runtime now validates the durable active certificate before opening
its listener, keeps bootstrap files as immutable pairing anchors, and selects
committed material through `EdgeTLSManager`. Per-connection TLS selection is bound
to transactional credential/session admission; TLS resumption is disabled. The
session lifetime is the earliest certificate, credential or applicable overlap
deadline. Preparation quiesces effects and bounds the existing socket's receipt
reconnect grace without truncating historical receipt recovery on a current identity.
The source advertises `command.certificate_rotation.v1`. Hub migration 063 adds
bounded certificate operations and reserves the activation command ID/capacity
before dispatch. A durable prepare receipt supplies its immutable activation body;
a durable activation receipt promotes the pin and reseals the same credential
under that pin in one fenced transaction. Candidate network trust is separate
from credential authenticated metadata until promotion. Fallback is limited to
a typed pre-HTTP pin mismatch and a freshly checked original overlap deadline.
See [hub certificate acceptance](M3_HUB_CERTIFICATE_ACCEPTANCE.md) and
[source runtime acceptance](M3_CERTIFICATE_RUNTIME_ACCEPTANCE.md).

Edge migration 009 implements the source storage half of explicit stream reset.
A durable authenticated reservation blocks normal restart before a bounded SQLite
archive is published and synced. Reset selects a new epoch only after preserving
old evidence, and reseals active TLS material without changing pin/key or bootstrap
files. Current identity is authenticated through a chain from the initial stream.
Hub migration 064 separates reset phase from enrollment and retains old cursors,
receipts and command scope. Preparation revokes runtime/session authority;
activation reseals the same token for the new epoch, invalidates live projection
with an explicit UNKNOWN marker, and cancels old pending commands locally without
claiming remote application. Only authenticated new-stream health confirms the
peer. Operator recovery uses `prepare-reset`, stopped-source `reset-stream`,
`activate-reset` and `reset-status`; no fleet HTTP/UI reset is introduced.
See [source checkpoint](M3_SOURCE_RESET_ACCEPTANCE.md) and
[hub/CLI acceptance](M3_HUB_RESET_ACCEPTANCE.md). Bounded shutdown is implemented;
consult [its acceptance ledger](M3_SHUTDOWN_ACCEPTANCE.md) for final gate status.
Source metadata cleanup and the actual fifteen-minute partition are accepted in
[the final M3 record](M3_COMPLETION_ACCEPTANCE.md). Watchdog ACK remains unsupported
by the positive-assignment-generation regional command target.

Send control health every 15 seconds. A link is suspect after 45 seconds without valid application health and disconnected after 90 seconds. Require 30 seconds of continuous valid health before a watchdog recovery notification. These are defaults, not sub-second promises.

| Condition | Probe behavior | Hub behavior |
|---|---|---|
| Healthy session and current configuration | Checks and direct regional delivery; streams results | Saves history; projects health; shows configuration applied |
| Transport lost | Continue accepted work; start outage clock | Show disconnected transport; age evidence toward UNKNOWN |
| Socket alive, hub durable ingest unhealthy | Keep telemetry on disk; alert on sustained hub service failure | Do not acknowledge uncommitted events; report degraded ingestion |
| Probe process restarts offline | Load persisted identity/config/state/queues; resume scheduler and watchdog | Keep evidence freshness policy |
| Hub returns | Authenticate, reconcile config and commands, send current snapshot, replay history | Restore fresh views promptly; ingest history without regional redelivery |
| Probe disk nearly full | Evict eligible old history through declared gaps; reserve space for state/transitions; alert queue pressure | Surface gap and reduced coverage |
| Probe disk cannot commit critical state | Mark execution/persistence unhealthy; do not report checks durably recorded; attempt bounded emergency delivery and expose degraded state | Expire old evidence; show probe execution unhealthy |
| Probe revoked while partitioned | May continue last accepted work until it learns revocation or credentials are disabled externally | Reject credentials/data immediately; mark revocation unconfirmed remotely |

The connection watchdog arms after first successful configuration activation, or after restart of a previously activated probe. A brand-new unenrolled installation does not page about a hub it has never known. Persist open watchdog identity to avoid startup duplicates.

**Implemented storage prerequisite (edge migration 005):** a singleton watchdog
checkpoint retains measured loss duration and source incident identity. One writer
transaction fences installation/config/session/version and commits lifecycle,
exact sequenced telemetry and probe-scoped provider intents. Watchdog incident
and delivery rows have null monitor/generation. Checkpoints and resends allocate
no incident event; recovery preserves prior ACK metadata and creates send work
only with a new resolution transition. A last resolved identity may remain while
unarmed; incident status determines whether it is open. Existing regional data,
telemetry bytes and leases survive the transactionally rebuilt edge tables.
The source controller and long-lived runtime are now wired in both composition
roots; see `M3_WATCHDOG_RUNTIME_ACCEPTANCE.md`. Provider reconciliation and
watchdog mirror authorization remain required. The enabled-config guard
remains until hub mirroring, source ownership, settings and runtime/provider
integration are complete; see [source acceptance](M3_WATCHDOG_SOURCE_ACCEPTANCE.md).

**Hub source counterpart (migration 059):** hub-owned connection incidents have a
durable ownership registry distinct from mirrored edge watchdogs. Both refer to
the remote probe, but neither can adopt the other's source UUID. A separate hub
transition journal/checkpoint commits with probe-scoped outbox intents; its sequence
never advances edge replay. Source writes fence the runtime epoch and, when based
on health, the child generation and earlier applicable expiry through final commit.
The generic mirror APIs cannot overwrite hub source lifecycle or outcomes. The
controller, its commits and its sends use the newest snapshot that was prepared for
the probe, once the probe has applied a first one. Runtime, config, wire watchdog replay and provider integration remain guarded; see
[hub source acceptance](M3_HUB_WATCHDOG_ACCEPTANCE.md).

**Saved source settings (migration 060):** settings use an independent CAS
revision; absence is revision-zero disabled defaults and same-value saves retain
the revision. The operator CLI replaces complete intent and returns settings
metadata, never an applied receipt. Channel links are foreign-keyed and deleted
with their channels. The existing complete source graph includes watchdog-only
channels/templates even with zero assignments. Optional `probe` metadata carries
the authoritative display name/location through an explicit wire DTO. Positive
V1 custom loss intervals retain 45-second suspect timing unless loss is at most
45 seconds, when suspect is half loss. Enabled-runtime activation remains guarded
until source timing, health admission, replay and provider delivery are integrated.
See [settings acceptance](M3_WATCHDOG_SETTINGS_ACCEPTANCE.md).

Global maintenance pause and revocation cannot be delivered magically through a partition. Use last accepted schedules, prominently expose stale configuration, and require provider-side credential revocation for an emergency stop against an unreachable or compromised VM.

## 7. Persistence and migration design

### 7.1 Hub logical schema

This is the target schema contract, not ready-to-run migration SQL. Implementation must use the next free migration numbers in both adapters.

| Table or extension | Keys and material columns |
|---|---|
| `probe_installation` | Singleton `hub_id`, protocol floor, configuration authority epoch |
| `probes` | `id` PK, unique human `key`, name, location, kind (`local`/`remote`), endpoint, enabled/revoked timestamps, certificate pin, encrypted credential/version, runtime status, last seen, applied/desired revisions |
| `monitor_probes` | PK `(monitor_id,probe_id)`, active, generation, assigned time, desired/applied config revision |
| `monitor_probe_assignment_history` | Monitor/probe/generation, effective-from/to UTC, policy revision; supports historical aggregation; historical ingest authorization remains to be wired |
| `probe_runtime_owners` | Stable owner epoch/lease across reconnect backoff; migration 058 |
| `probe_sessions` | Probe ID, connector owner, lease expiry, connection generation; transactional fencing |
| `probe_local_sequence` | Singleton local-stream high-water mark; allocated with the heartbeat/observation/state transaction and retained after monitor/history deletion |
| `probe_streams` | PK `(probe_id,stream_id)`, current/retired epoch, contiguous committed cursor, retirement time, declared gap records |
| `history_clear_watermarks` | PK `(monitor_id,probe_id,assignment_generation)`, the explicit cleared bound (stream id + max ingested sequence in that stream + observation time), clear id and counted intentional drops; fences replay of deliberately cleared evidence |
| `monitor_probe_state` | PK `(monitor_id,probe_id)`, generation, stream/seq, observed/received time, effective status, counts, freshness reason, config revision |
| `probe_config_snapshots` | PK `(probe_id,revision)`, hub authority, original bytes hash, schema version, encrypted snapshot, source/effective/stored times; `047` stores prepared documents only |
| `probe_active_configs` | PK `probe_id`, active revision, sha256, hub_id, applied_at, assignment_count; points to currently activated snapshot |
| `probe_config_applied_receipts` | PK `(probe_id, revision)`, sha256, hub_id, applied_at, assignment_count, created_at; immutable receipt history |
| `probe_commands` | Command UUID PK, probe/incident identity, kind, protected payload, expiry, applied result, attempts |
| `probe_delivery_events` | Unique source delivery-event identity, source incident/probe, status, redacted error, observed time |
| `probe_delivery_intents` | Source-owned availability identity and immutable check/incident context, channel/config version, due time, attempt/token/lease, latest result; never populated by replay |
| `alerts` | Existing local API ID/token and assignment identity plus unique source UUID and atomic lifecycle version; publication remains to be integrated |
| `monitor_health_state` | Monitor PK, policy, version, overall status, freshness/coverage counts, last transition, projection cursor |
| `monitor_health_history` | Monitor/time/id ordered overall availability transitions, cause, policy revision; retain UNKNOWN and administrative changes |
| `monitor_conditions` | PK `(monitor_id,probe_id,assignment_generation,kind)`; latest measurement, candidate/promotion count, freshness, last-success and notification cursor |
| `tls_info` | Preserved auto-increment ID; unique `(monitor_id,probe_id,assignment_generation)`; certificate metadata and sent-threshold cursor |
| `notification_throttles` | PK `(monitor_id,probe_id,assignment_generation)`; durable UTC `last_attempt_at` for availability attempt backoff |
| `probe_dirty_buckets` | Unique monitor/probe/resolution/bucket or overall-monitor bucket; durable late-data recomputation work |

Extend raw heartbeats with `probe_id` (backfill/default `local`), nullable `stream_id`/`source_seq` for legacy rows, `assignment_generation`, `received_at`, and config revision. Keep current IDs and second-precision `time` partitioning. Index `(monitor_id,probe_id,time,id)`. A global source-event unique key that omits the partition time cannot simply be added to MariaDB's partitioned heartbeats table; deduplication belongs in transactional stream cursors/receipts outside that table.

The M1 local recorder implements one durable sequence for the shared `LocalStreamID`, not one counter per monitor. Migration `042` seeds its high-water mark from retained observations, state, and heartbeat source sequences. Allocation first takes a database write lock, then checks the assignment and expected state sequence and atomically writes heartbeat, observation, state, and dirty buckets. Failed writes roll back allocation. Stale state causes service re-evaluation with a fixed check result/time and assignment generation; missing/obsolete assignments fail. MariaDB assignment and state reads use current row locks; SQLite obtains the writer lock before reading. Local hints and provider work begin only after commit. The counter is independent of monitor deletion and retention; downgrade refuses to discard a nonzero value. Explicit local-stream commits also advance it; remote ingest cannot claim the reserved local identity. Migration `045` extends both source recording ports with optional availability incident transitions and delivery intents in that transaction. The live `HeartbeatService.Record` does not yet supply them; its alert lifecycle and delivery remain on the legacy dispatcher. Auxiliary state and overall projection remain outside this boundary.

V1 accepts a single ordered telemetry sequence per stream. The ingest transaction locks its stream cursor, verifies the next contiguous sequence or a declared gap, inserts new events, updates mirrors/dirty buckets, and advances the cursor. Duplicate prefixes at or below the cursor are no-ops. Reject gaps not explicitly declared. This avoids an unbounded per-heartbeat dedup ledger while preserving acknowledgement semantics. If a later version permits unordered parallel batches, it must first add a durable receipt design.

Extend rollups with `probe_id` and coverage fields. Preserve `id` as the auto-increment primary key. Replace the existing `uq_monitor_bucket` with `(monitor_id,probe_id,bucket)` and update upsert/query predicates. The original research's primary-key replacement leaves the old unique constraint intact and mishandles the auto-increment key.

Scope regional alerts, certificate state, capacity conditions, escalation assignments/progress, and delivery suppression by probe as well as monitor. Existing rows backfill to `local`. Do not silently reinterpret existing monitor-wide incident IDs; maintain compatible IDs and explicit scope mapping during migration.

The M1 auxiliary slice (`041`) implements capacity and certificate identity without enabling remote delivery. Repository views bind both probe ID and assignment generation and reuse the existing local algorithms. Compatibility reads select only the current active local assignment, or generation one for a legacy monitor without an assignment set. Bound condition deletion is assignment-specific; unbound monitor configuration cleanup removes all generations. Historical generations remain separate and never seed a new assignment's thresholds or promotion counters. Legacy rows backfill to generation one even if the desired assignment has since changed. Downgrade refuses remote or later-generation auxiliary rows; perform schema changes with all application writers stopped.

Local `Record` binds metadata persistence and auxiliary evaluation to the assignment that produced the heartbeat. Alert context carries regional ownership separately from its legacy monitor/group scope. Remote updates are excluded from the legacy monitor-only condition event. This slice retains best-effort auxiliary writes after the regional observation commit; atomic check/condition/incident/outbox recording, template region labels, regional event consumers, and accepted edge configuration remain required before enabling remote execution.

Migration `043` adds durable availability attempt throttles, wired to the local dispatcher in both engines. `Reserve` serializes eligibility and cursor updates in one transaction before provider I/O, including across independent connections. Maintenance, acknowledgement, and disabled resends consume no cursor; recovery clears only its assignment. Forced transitions remain immediately eligible, while clock rollback never lowers the timestamp. Existing provider failures still consume the interval: this records an attempt reservation, not confirmed delivery. A crash between reservation and send can delay delivery until the next enabled resend (or leave an initial alert unsent when resends are disabled). Incident/outbox integration must close that gap. Reservation does not replace execution leases or deduplicate transition events. The storage port supports explicit remote identities but grants no execution authority; the legacy dispatcher rejects them before lifecycle, group, or provider work. Existing in-memory timestamps cannot be backfilled, so upgrade may permit one immediate resend. Downgrade refuses any retained throttle row; stop writers before schema changes.

Migration `048_probe_installation` adds the singleton `probe_installation` table (`id=1`, `hub_id`, `key_hash`, `protocol_floor`, `authority_epoch`, timestamps) on both MariaDB and SQLite. It persists the trusted installation authority and key confirmation record (`HMAC-SHA256(key, "phoenix-probe-key-v1:" + hub_id)`). Startup verifies that the configured key matches `key_hash` and authenticates all retained snapshots in `probe_config_snapshots` via bounded batch pagination. Initial creation serializes concurrent initializers using row locks on MariaDB (`SELECT ... FOR UPDATE`) and immediate transactions on SQLite, resolving races idempotently. Downgrade refuses while any installation record exists.

Migration `049_probe_activation` adds `probe_active_configs` and `probe_config_applied_receipts` on MariaDB and SQLite. `LocalProbeConfigActivationService` and `ProbeActivationStore` enforce configuration freshness (Step B) and atomic local activation (Step C):
1. **Freshness Enforcement**: Under row lock on MariaDB (`SELECT ... FOR UPDATE` on `probes`) and writer lock on SQLite, the activation transaction re-reads the source graph (`readLocalConfigSource`), resolves the definition (`ResolveLocalProbeConfig`), sets the candidate's exact target, revision, and timestamps, and re-encodes it. If any monitor, group, tag, proxy, notification channel, notification template, maintenance window, policy, step, or assignment was added, updated, deleted, or unlinked between preparation and activation, the computed SHA256 differs (or resolution fails), and activation is rejected with `ErrConflict`.
2. **Atomic Activation**: Binds trusted installation authority (`probe_installation.hub_id`), positive prepared revision, exact SHA256, and expected active revision under the transaction. Same-revision/same-hash retries return the durable prior receipt idempotently without side effects. Stale revisions, hash mismatches, and expected active revision mismatches are rejected. The active pointer and applied receipt are persisted together, and the transaction commits before returning the receipt. Checkers and notification providers never run inside this database transaction. Downgrade refuses while any active configuration or receipt exists.

### 7.2 Edge SQLite schema

Use a dedicated edge schema and migration runner under `internal/adapters/repository/edge`; do not clone the entire hub auth/status-page database onto each VM.

| Table | Purpose |
|---|---|
| `edge_identity` | Probe/hub ID, current stream UUID, next sequence, pinned installation authority, activation marker |
| `edge_credentials` | Hashed current inbound token and enrollment authorization; TLS private key remains a protected file |
| `edge_credential_rotations` / `edge_credential_state` | Bounded digest-only candidate/previous identities, fixed overlap expiry/retirement, activation time and retained version high-water |
| `edge_certificate_rotations` / `edge_certificate_state` | Protected local key/certificate journal and atomic active/high-water selection; immutable bootstrap identity remains separate |
| `edge_config` | Desired staging snapshot and active snapshot revision/hash, immutable canonical snapshot bytes protected at rest |
| `edge_assignments` | Materialized active assignment generation and scheduler data |
| `edge_regional_state` | Last evaluated state, counts, certificate/condition state, source incident IDs |
| `edge_cert_alert_state` | Source-owned certificate cursor: delivered threshold, its exact expiry, the one open certificate incident, whether its alert is still due, and a fence version |
| `edge_telemetry_outbox` | Ordered durable events with stream/seq, serialized size, class, observed time, send status |
| `edge_delivery_outbox` | Durable provider intents, attempts, next retry, incident state and channel version |
| `edge_alerts` | Regional/watchdog incident lifecycle, acknowledgement and escalation progress |
| `edge_applied_commands` | Command UUID, result and retention metadata for idempotent command execution |
| `edge_gaps` | Persisted stream intervals intentionally removed by retention and their reason |

Enable foreign-key checks, WAL, a bounded busy timeout, and a documented durability setting. Use `synchronous=FULL` for the release guarantee unless measured results justify an explicitly weaker configurable guarantee. Check atomicity on the chosen pure-Go driver. Sequence allocation, observation state, queue records, and incident intent must commit together.

Materialized assignment/channel rows retain protected secret references or encrypted fields, never a second plaintext copy of a protected snapshot's credentials. Decrypt only into bounded runtime configuration needed by the checker/sender. Stream counters use signed 64-bit INTEGER/BIGINT consistently on both engines; reaching the maximum requires a deliberate new stream epoch rather than overflow.

### 7.3 Upgrade and backfill

1. Add additive schema, reserve `local`, assign all existing monitors to it, and backfill scope without enabling remote execution.
2. Build regional indexes in an operationally measured migration; do not promise an instant ALTER on a large partitioned table. Document disk headroom and lock duration from MariaDB rehearsal.
3. Replace rollup unique keys safely; on SQLite use table reconstruction where required, preserving row IDs and dependent indexes.
4. Deploy compatible readers/writers across all hub replicas. Block `PROBES_ENABLED=true` until every active worker can enforce assignments.
5. Activate per-monitor projections only after regional state is populated and parity tests pass. Empty regional state falls back only for known legacy-local migration rows, never for a missing remote sample.
6. Keep raw source evidence and dirty-bucket markers until rollup processing catches up.

Provide up/down migrations. Down migration must refuse while non-local assignments, remote history, or scoped incidents would be discarded. Operational rollback normally disables new assignments/connectors and rolls forward to a compatible binary; returning to an old binary after remote activation requires an explicit drain/export and restored compatible backup. Old workers would otherwise run remote-only monitors locally.

## 8. Synchronization and bounded queues

### Implemented M3 configuration synchronization (2026-09-20)

The connector now reconciles enabled remote probes from saved authorized source
before connecting and every 15-second lease renewal. `RemoteProbeConfigSyncStore`
uses the existing serializable authority transaction, complete source reader,
pure dependency resolver and explicit DTO encoder. It validates supported edge
semantics before atomically inserting a new encrypted desired snapshot. Comparing
with the last snapshot's fixed revision/timestamps avoids revision churn on a
no-op; credentials stay encrypted and unchanged ciphertext is retained.

The latest row in `probe_config_snapshots` is durable desired work. The matching
`probe_active_configs` pointer and immutable `probe_config_applied_receipts` rows
are application evidence. Existing schema 047/049 supports this; no new migration
or parallel queue is added. Saved source is itself durable reconciliation input:
missed in-memory events and API/worker splits cannot permanently lose a change.
Desired publication follows source edits asynchronously, bounded by reconciliation
and contention; it is not an instantaneous revocation mechanism across partitions.

Validated application receipts check probe/installation/revision/hash/count and
current unexpired connector owner/generation in the same transaction as pointer
and receipt writes. Duplicate receipts preserve the first committed timestamp;
stale receipts cannot regress the pointer. The remote edge remains authority for
actual execution. Receipt loss or a failed receipt commit closes the socket for
idempotent retry; a transfer without durable receipt expires after 60 seconds.

Remote ACK links are disabled in encoded DTOs without mutating local preferences.
Unsupported edge capabilities fail publication rather than being silently omitted.
The current runtime remains HTTP/TCP/DNS plus direct delivery. Telemetry ingest,
retention/gaps, current-state reconciliation and watchdogs are still M3 work.

The remaining preparation-only discussion below describes the historical 047
foundation and must be read alongside this implemented increment and M2 acceptance.


The hub is the single writer of desired configuration. A snapshot contains the complete authorized configuration for one probe, with explicit revisions and assignment generations. Use full snapshots in V1 for correctness; optimize to deltas only after measurement. Config changes enqueue durable sync work; an in-memory event is a wake-up hint, not the only copy of the change.

The implemented `047` foundation retains **prepared**, not active, snapshots in
both hub databases. `ProbeConfigService.Prepare` bounds and inspects the complete
document and protects the exact original bytes before persistence. The trusted
target selects either the remote V1 decoder or an internal `local` decoder. Only
the local variant permits push, direct Docker configuration without a remote
resource binding, and existing acknowledgement-link preferences. Remote wire
restrictions are unchanged. Schema/reference/capability-name checks do not prove
checker/provider validity, assignment ownership, or execution authority.

The AES-256-GCM adapter requires an explicitly supplied 32-byte key. Its payload
is format byte one, a fresh 12-byte nonce, ciphertext and a 16-byte tag. Authenticated
metadata binds the format domain, hub/probe, revision, schema, SHA-256 and source/
effective timestamps normalized to UTC microseconds. Only ciphertext and nonsecret
metadata reach this table. Explicit key provisioning now uses
`phoenix-probe-key init`: a synced private staging file is published without
replacement and the directory is synced. `NewProbeConfigProtectorFromFile` loads
exactly 32 raw bytes from a regular owner/root file with mode 0400 or 0600 and a
trusted parent. Relative links confined to that parent support projected mounts.
Loading never generates or replaces a key. The tool's `check` command validates
the file only, not database authentication or readiness. See
[key provisioning and recovery](KEY_PROVISIONING.md). Startup key verification,
retained-snapshot validation and activation are wired into the optional runtime.
Installation-key replacement/re-encryption is not credential or TLS rotation and
remains unsupported. No new dependency or default boot requirement is introduced.

Preparation serializes on the probe registration and compares the latest retained
revision before insertion. A higher revision requires the caller's expected
revision to match; the same latest metadata/hash is an idempotent retry returning
the original stored ciphertext and receipt. Older revisions, changed content at
the same revision, and changed hub authority conflict. Registration grants storage
identity only. Reads authenticate/decrypt and re-inspect exact bytes; corrupt latest
content never falls back to older credentials. Historical reads are explicit and
do not authorize sending with a removed channel. There is no active pointer,
`config.applied` receipt, pruning API, key-rotation workflow or runtime consumer.
Stop writers for migration; downgrade refuses every retained snapshot.

`LocalProbeConfigBuilder` now reads saved local assignments and dependencies through
`LocalProbeConfigSourceRepository` and serializes an explicit local document through
`LocalProbeConfigEncoder`, then calls protected preparation. MariaDB uses an explicit
read-only REPEATABLE READ transaction, independent of the server/session default;
SQLite holds one read transaction. The source includes paused local assignments but
excludes assignment tombstones and remote-only monitors. Legacy monitors without an
assignment set require explicit initialization; the read never invents a generation.
The graph preserves direct links and target visibility, inherited contact, nearest
escalation precedence (including disabled/empty policies), templates, tags and proxies.
Only selected dependencies enter the document; group notification links do not
inherit. Maintenance uses persisted monitor links, clipped to local assignments.
Unlinked windows suppress nothing, matching `MaintenanceService.IsActive`; no global
scope is inferred. Empty legacy timezones become UTC. The local watchdog is disabled.

Preparation uses expected revision plus one, fixed caller-supplied UTC microsecond
timestamps, deterministic collection ordering and the existing bounded local decoder.
All dependency versions equal the document revision. Source edits between retries
produce a conflict at the same revision; original encrypted bytes remain immutable.
Intermediate reads bound assignments/ancestor groups to 10,000, each dependency
collection to 1,000, policy steps to 20,000 and relation rows to 262,144. Final documents
still obey all protocol limits. Source/encoding failures return fixed diagnostics and
sentinels without credentials. No schema change or default startup wiring is added.

Because the document is complete, one stored value it cannot carry would stop every
check of its region. Resolution therefore replaces such values on copies, for local and
remote probes alike (`probe_config_repair.go`): blank or overlong names, overlong texts,
negative or oversized counters, surplus tags and status codes, a layout whose provider
no longer matches its channel, and a proxy address that is not a bare host, which becomes
a reserved name that never resolves. An escalation step whose only channel was deleted
stays in the local document, because running escalations name steps by number, and sends
nothing. Remote documents leave it out and add its wait to the next step, because older
probes refuse it. The encoder leaves out maintenance windows that could never be active
and uses UTC for a zone that cannot be loaded, as `MaintenanceService` does. Every
replacement depends only on the source and the document's timestamps, so rebuilding gives
the same bytes. Saving refuses these values (`domain/config_limits.go`).

Anything else that validation refuses, such as monitor settings without an address,
still blocks the region. The hub then starts without running its own checks, logs the
setting's kind and ID, retries every few seconds, and keeps one refused copy rather than
storing a new one each time.

`LocalProbeConfigValidationService.ValidatePrepared` authenticates an exact positive
local revision and passes its original bytes to `LocalConfigValidator`. It does not
accept revision zero/latest. The adapter rechecks target and graph, requires installed
checker/provider implementations and supported capability versions, and calls their
existing validators on decoded settings. Checker settings include the same timeout,
TLS and status-code overrides as the local scheduler. Disabled assignments and
dependencies are validated too. Reusable templates pass the same provider-specific
rules as CRUD through the nonmutating `ValidateNotificationTemplate` entry point.
Maintenance checks load the timezone and parse the evaluator's five-field/descriptor
cron grammar, rejecting schedules with no next occurrence and host-specific `Local`
zones. Proxy hosts must be valid host components, including unbracketed IPv6, rather
than URLs or host:port strings. Errors expose a fixed kind and the numeric ID of the
setting or service sentinels, never raw validator diagnostics. No checks or notifications execute.

Local push credentials are deliberately absent from snapshots, so the validator
checks the registered push implementation/capabilities but does not call its
credential-requiring validator; an embedded `push_token` is rejected. Activation still needs to verify the
hub-owned inbound identity. Validation proves only the semantics checked by installed
validators, not target availability, ICMP privileges, Docker/socket access, provider
acceptance, or current ownership. It returns metadata only and writes no state.

This is a consistent committed source view, not a guarantee that it is still current
when saved or later used. It does not turn multi-statement configuration edits into a
single transaction. Next, wire the provisioned key and activate atomically with
current configuration, registration and assignment fences bound to the validated
revision/hash. Subsequent increments implemented remote session authority and
saved watchdog settings; see the current status and migration 060 above. Durable
resource mappings and operational watchdog delivery remain separate work.
Recording must then use the applied revision instead of local revision one.
Delivery must reconcile an intent against applied configuration and current
lifecycle/assignment immediately before I/O; merely reading a prepared document
cannot enable delivery.

The probe validates and stages the whole snapshot, including checker/provider capability requirements, then atomically replaces active config. Stop removed assignments; cancel or mark old in-flight checks by generation. Acknowledge only after durable activation. Invalid snapshots leave the last accepted version running and return structured validation errors.

The transport sends application control, configuration, and current-state snapshots ahead of history replay. Use one writer task with bounded queues and fair scheduling, avoiding uncontrolled goroutines per message. A current-state snapshot has the latest per-assignment source sequence; it can update the hub's current projection before the historical cursor catches up. Subsequent old telemetry never replaces a projection with a higher sequence. Snapshot ingestion does not fabricate raw history or resend regional notifications.

The M3 target is edge telemetry retention of 7 days and 512 MiB, whichever is reached first. Start pressure warnings at 80%. Reserve at least 10% of that budget for transitions and gap markers; provider delivery/state storage has a separate 64 MiB budget. These are initial configurable defaults requiring capacity tests, not proven capacity claims. At 1,000 monitors every 60 seconds, the probe generates 1.44 million observations/day before retries, so byte limits can dominate time retention.

The implemented M2 engineering runtime uses separate fixed 64 MiB telemetry and
delivery bounds, with no deletion/replay/retention. Before leasing a provider
attempt it reserves a maximum-sized outcome event, so observations cannot exhaust
the room needed to persist that result after external I/O. A full queue stops
recording with an error and unhealthy scheduler diagnostics; it never discards
evidence. M3 must implement configurable retention and declared gaps before
long-running fleet use. The target environment settings below are not all active
in M2; consult the operator guide for implemented settings.

Evict already-acknowledged records first, then the oldest unsent ordinary observations while preserving explicit gap ranges. Prefer transitions over repetitive samples, but finite storage still requires an eventual loss policy. Persist/coalesce a gap before discarding events, send the gap to the hub, and advance the hub cursor only through an acknowledged gap transaction. Mark affected historical coverage UNKNOWN. Never silently claim complete telemetry.

On reconnect, the hub advertises its committed cursor. The probe resends from the following sequence or declares retained-history loss. Lost ACKs are harmless. A hub restored behind the probe's retention floor receives explicit gaps and current state; it cannot reconstruct data no longer stored anywhere.

## 9. Security and authorization

### 9.1 Enrollment and transport identity

V1 uses TLS with an explicitly verified server certificate fingerprint and a random per-probe bearer credential in the Authorization header. Runtime tokens never go in a URL, log, browser local storage, or read API. Initial enrollment uses a short-lived single-use token generated locally by the probe; it is exchanged over the pinned connection for a persisted rotatable runtime credential. [PROTOCOL.md](PROTOCOL.md) defines crash-safe activation.

Obtain the initial fingerprint through an authenticated operator channel: the VM console or verified SSH host key. An unauthenticated fetch of the certificate is not trust establishment. Pin is required; missing or malformed pins fail closed. Validate certificate expiry and required TLS version even when implementing custom pin verification. Pin mismatch/expiry requires an explicit rotation or reenrollment flow, never automatic trust-on-first-use.

Require TLS 1.3 for the probe transport. Persist TLS keys and identity across container restarts; certificates cannot regenerate silently on every boot. Define renewal before expiry with old/new pin overlap, authenticated preparation, and explicit activation. Use a cryptographically random installation key through `PROBE_SECRET_KEY_FILE` to protect hub-side recoverable runtime credentials and snapshots. Use Go's standard authenticated encryption through an adapter; require a key when remote probes are enabled and validate permissions. Probe-local files and encrypted snapshot keys are mounted with restrictive permissions; a stolen fully running host remains inside the threat boundary.

### 9.2 Least privilege

- Fleet administration, enrollment, credential rotation, deletion, and assignments are admin-only through existing middleware and AccessService. Add no capability flags.
- Non-admin regional reads require existing monitor visibility through AccessService and reveal only assigned-probe display metadata. Hide endpoints, pins, credentials, unrelated assignments, and fleet totals.
- Extend AccessService with a probe-principal assignment check for ingest. Authenticate first, then authorize current or explicitly historical assignment generation inside the service. Do not trust a payload's `probe_id`.
- Old-generation results may enter historical storage within the valid assignment interval and retention horizon; they cannot update live state or recreate a removed monitor. Removed/revoked identities otherwise receive explicit permanent rejection.
- Probe traffic is a separate principal from session JWTs and administrative API keys. It does not grant access to normal hub management APIs.
- A snapshot contains only assigned monitors and the secrets/dependencies needed for them. Do not export users, password hashes, signing keys, unrelated notification channels, status-page access codes, or internal targets never assigned to the probe.
- Validate endpoint syntax and configurable outbound destination policy; block cloud metadata/link-local targets for provisioning, redirects, and credential-bearing management connections. Monitoring target access retains its existing intentional private-network functionality.
- Enforce message-size limits, batch limits, schema/type validation, handshake rate limits, context deadlines, and bounded queues. Redact provider/DSN output before forwarding or logging diagnostics.

### 9.3 Connection and credential fencing

A hub worker acquires a runtime DB lease with a 60-second TTL and refreshes every 15 seconds. Migration 058 retains its epoch through reconnect attempts and backoff; each socket additionally gets an independent session generation. Child deadlines cannot exceed current parent authority. Parent release or takeover invalidates its child session atomically, and renewal cannot shorten an existing parent deadline after a backward DB clock step. The watchdog runtime keeps its timer with this stable owner and uses process-monotonic elapsed time. Only a successful source checkpoint/incident/outbox commit publishes a timer proposal and advances durable progress; a successful unarmed read may advance startup progress before first config. Renewal stops when that progress is stale, and the owner joins its session/watchdog before release. Provider reconciliation and watchdog mirror authorization remain required before enabled config is accepted.

First enrollment uses the separate one-use operator exchange after revalidating the immutable prepared credential and enabled registration. It must remain possible while runtime workers are waiting for that enrollment.

Every accepted session carries its connection generation. The probe rejects commands from older generations after accepting a newer one. Session replacement closes the old connection without allowing its eventual close callback to mark the new one offline. Hub writes also check current lease/generation; losing the DB lease stops command dispatch and closes the session.

Runtime credential rotation keeps pending and active versions during a bounded 10-minute overlap. Both participants persist preparation before activation and retry with a stable rotation ID. Recovery can use the prepared credential if the final response was lost. Rotation completion retires the old credential; revocation closes sessions and rejects reconnects immediately at the reachable side.

## 10. Existing-feature compatibility

| Surface | Required behavior |
|---|---|
| Monitor creation/update/clone | Omitted assignments preserve legacy `local`; new remote assignment writes are admin-only; explicit empty set is invalid; clone retains assignments only when the caller can administer them |
| Checker inventory | No new types. V1 pull-checker coverage excludes push; advertise actual build/runtime capabilities and reject unsupported assignments before activation |
| Docker/proxy-dependent checks | Resolve probe-local Docker resources explicitly; never send a hub filesystem/socket reference and pretend it exists on the VM. Hub proxy endpoints travel in the snapshot. Only checkers that dial them (`http`, `s3`) may reference one, and the probe must advertise `proxy.<protocol>.v1` |
| Database capacity and TLS certificates | Separate state per probe. Certificate paging runs at the source that owns the assignment ([accepted](M4_CERT_PAGING.md)); the hub mirrors incidents and outcomes only. Capacity warning/error never becomes availability DOWN; preserve two-sample promotion semantics |
| Maintenance | Resolve persisted monitor links into each probe's complete snapshot; unlinked windows cover nothing. Preserve IANA timezone and cron duration. Hub and probe mains import `time/tzdata` so a minimal image without zoneinfo still evaluates the accepted zone ([accepted](M4_MAINTENANCE_NOTIFICATIONS.md)) |
| Notifications/templates | Reuse the 11 senders, materialize direct monitor channel/template context, retain current per-link target-redaction behavior; group channel attachments remain group-only. Regional alerts render `probe.name`, `probe.location` and the effective owner from the accepted snapshot |
| Groups/status-page incidents | Consume overall projection; regional recovery alone cannot close a global incident; unknown state remains visible |
| Insights, badges, dashboards | Use explicit overall projection or selected probe; invalidate existing navigation/insights caches with projection versions; preserve batched queries |
| Public status pages | V1 shows overall status and coverage; regional names/locations remain private until an explicit publication option is implemented |
| Browser WebSocket | Existing monitor updates stay overall; new probe events are additive and monitor-authorized; avoid every regional beat causing global false status transitions |
| Push monitors | Remain `local`-only in V1. Remote assignment returns validation error; optional gateway is a later milestone |
| Config-as-code | Add stable probe keys and assignment references under existing schema extension rules; validate/plan/apply remain idempotent; connection secrets stay secret references |
| JSON backup/restore | Version format; include logical metadata/assignments but exclude runtime session credentials and edge queues. Restore remote identities disabled pending reenrollment; never silently reroute them to local |
| Delete history | Target explicit regional/overall scope; coordinate with stream cursors so replay cannot resurrect cleared history. Retain a clear-history watermark and acknowledge intentional drops |

The implemented [M4 TLS evidence slice](M4_TLS_EVIDENCE.md) uses the existing
source observation transaction and retained current-event bytes. Hub migration
`066_probe_tls_evidence` adds nullable explicit JSON DTOs to `probe_observations`
and `monitor_probe_state`, preserving certificate expiry independently of SQL
timestamp precision. Accepted current writes refresh the assignment-scoped
`tls_info` view in the same fenced transaction. Older replay and historical
assignments cannot replace that view; explicit null and snapshot omission clear
it. No certificate incident or sent-threshold cursor is inferred from that path.
Certificate paging and capacity promotion/lifecycle were unimplemented on remote
probes at that checkpoint; certificate paging is now accepted, as recorded below.

The implemented [M4 certificate paging slice](M4_CERT_PAGING.md) keeps the source
as the only notification authority. The edge evaluates its own accepted
assignment against the fixed 30/14/7 thresholds, holds the delivered-threshold
cursor and the single open certificate incident per assignment generation in
`edge_cert_alert_state`, and commits the incident, the cursor and the provider
intents with the observation in one transaction. Certificate incidents travel as
`alert.transition` events carrying the immutable subject (threshold plus exact
expiry); the outcome travels as a `delivery.result` with event kind
`certificate_expiry`. The hub mirrors both into `probe_incidents` and
`probe_delivery_events` and never creates a hub provider intent from them, so
replayed history cannot page anybody. A threshold advance retires the superseded
incident before opening the replacement, and maintenance suppresses the whole
lifecycle rather than consuming a threshold. Capacity promotion, capacity paging,
and source-owned escalation are accepted; see
[capacity paging](M4_CAPACITY_PAGING.md) and [escalation](M4_ESCALATION.md).

The implemented [M4 backup/config slice](M4_BACKUP_CONFIG.md) gives both
declarative documents portable probe identity. The backup document is version 2
(version 1 stays importable) and carries probe identity metadata plus complete
monitor assignment sets referenced by stable probe key, with probe-local
resource binding references but no endpoint, TLS pin, sealed credential,
session token or edge queue. Import reuses an existing identity by id or key,
creates unknown ones **disabled pending reenrollment**, and refuses to import a
monitor whose set cannot be honored exactly — an unrestorable assignment never
reroutes a monitor to the hub scheduler. Monitors with explicit assignment sets
are inserted inactive, including at the SQL boundary, and activated only after
the import restores assignments and related links. Failed cleanup leaves an
inactive row and reports its id; failed activation also leaves an inactive row.
`phoenix-probe-admin register` adopts
and re-enables a matching restored identity as the reenrollment entry point.
Config-as-code adds `spec.probes` (keyed natively by probe key, never in
`config_keys`) and per-monitor `probe_assignments`/`health_policy`; an omitted
list is unmanaged, prune never deletes registrations, and plan refuses any set
whose member would be disabled after apply. A probe declaration may hold the
probe's own `alert_channels` by notification key, unmanaged when omitted. The declarative commit is the new
`MonitorProbeAssignmentRepository.Restore` — like `Replace` but members must be
registered rather than enabled — while live operator input keeps using
`Replace`, which still refuses disabled registrations.

The implemented [M4 lifecycle/recovery slice](M4_LIFECYCLE_RECOVERY.md) defines
and implements the clear-history watermark: one fence per
`(monitor, probe, assignment generation)` recording the explicit bound the
operator cleared through. The time bound only widens; the sequence bound only
widens within its recorded stream. A reset keeps assignment generation but
starts a new stream, so an old sequence bound cannot fence the new sequence
space. Migration 070 adds this stream identity to existing fences and refuses
downgrade while any watermark remains. Both ingest paths
refuse fenced evidence, count the acknowledged intentional drop and record a
`history_cleared` receipt so replayed prefixes are discarded idempotently.
Clear-history now removes the whole history scope (heartbeats, rollups, regional
observations, materialized windows) in one deliberate action and leaves current
state, incidents and delivery outcomes alone. The same record pins the
soft-delete rules, the accepted assignment tombstone contract, stream
retirement and the restored-hub/edge recovery procedures — including the rule
that a hub restored from a pre-clear backup must re-run the clear before
resuming workers.

## 11. Operations and observability

Expose bounded-cardinality metrics for connected probes, reconnects, control age, ingest lag, queue bytes/oldest age, dropped/gap events, config desired/applied revision, rejected assignments, duplicate batches, clock skew, check-slot saturation, notification retries/failures, and connector lease ownership. Put high-cardinality stream IDs, event IDs, and detailed monitor identifiers in protected structured logs rather than unbounded metric labels.

Liveness means the process can serve its local control loop. Readiness means identity/config/persistence are ready for assigned execution. Hub connection loss alone does not make an autonomous probe fail readiness and restart continuously. Expose an authenticated diagnostic view explaining degraded components.

Support graceful shutdown: stop scheduling, bound in-flight check completion, commit results, cancel send loops, close the session, checkpoint SQLite as appropriate, and release ownership. Never wait indefinitely for notification providers or the hub before stopping.

The standalone edge now stops admissions and joins already-admitted management
callbacks, gives existing checks/provider attempts a ten-second completion grace,
then observes a fixed durable prefix through the existing replay pump for at most
five seconds. Unacknowledged bytes survive. HTTP shutdown is bounded separately
and hijacked enrollment/session handlers join before storage closes. SMTP owns a
cancelable socket and installs its deadline before TLS/greeting; no transport
retry can extend the durable dispatcher's deadline. External acceptance before a
lost local outcome remains a documented possible duplicate window. See
[shutdown acceptance](M3_SHUTDOWN_ACCEPTANCE.md) and
[storage bounds](M3_STORAGE_BOUNDS_ACCEPTANCE.md).

### 11.1 Runtime configuration and proposed extensions

Hub/worker startup consumes `PROBE_SECRET_KEY_FILE` and requires it when
`PROBES_ENABLED=true`. Settings marked proposed below are design targets, not
accepted environment variables. Implement runtime settings through `caarlos0/env`
and validate them before opening network listeners.

| Setting | Default / requirement |
|---|---|
| `PROBES_ENABLED` | `false` on hub; enables compatible connector workers, not an implemented fleet UI |
| Dedicated `probe run` | Implemented M2 entry point; never invokes hub DB/auth bootstrap; `MODE=probe` is not dispatched by the hub executable |
| `PROBE_LISTEN_ADDR` | `:8443` in probe mode; configurable port/bind address |
| `PROBE_DATA_DIR` | `/var/lib/uptime-phoenix/probe`; persistent local filesystem, exclusive owner, never a shared network WAL directory |
| `PROBE_SECRET_KEY_FILE` | Implemented installation-key input for hub/worker and key tool; the standalone edge has its own protected local identity |
| `PROBE_TLS_CERT_FILE`, `PROBE_TLS_KEY_FILE` | Proposed overrides; current identity TLS material lives in the persistent probe data directory |
| `PROBE_TELEMETRY_MAX_BYTES` | `536870912` bytes |
| `PROBE_TELEMETRY_RETENTION_HOURS` | `168` hours |
| `PROBE_DELIVERY_MAX_BYTES` | Proposed override; current delivery budget is fixed at `67108864` bytes |
| `PROBE_ENDPOINT_POLICY_FILE` | Optional stricter allow-list policy; built-in metadata/link-local protection always applies to management connections |
| `PROBE_RESOURCE_BINDINGS_FILE` | Private local JSON array mapping binding keys/kinds to absolute Unix sockets or plain TCP Docker API endpoints; see [M4 Docker bindings](M4_DOCKER_BINDINGS.md). Read once at startup; endpoints stay out of snapshots/hello |

Watchdog timing and assignment freshness derive from the versioned accepted configuration so the hub and edge agree. Expose advanced timeout overrides only if both sides validate compatible bounds. Container deployment mounts the data directory and key material persistently and read-only where appropriate; do not bake tokens into image layers. Existing single-pod Helm values remain unchanged until the feature is explicitly enabled.

Backups must preserve edge identity, SQLite WAL-consistent state, and TLS/secret key material together. Restoring an old edge snapshot needs an explicit new stream epoch with hub authorization, preventing reuse of old sequence numbers. Restoring a hub backup invalidates/renews connector fencing authority before it issues commands; recovery tooling reconciles stream cursors and inactive enrollment records.

## 12. Follow-on scope

**Consolidated paging:** opt-in hub alerts for `any_down`/`all_down`, with region summaries and UNKNOWN rules. Implement durable aggregate alert ownership before offering `aggregate` or `both`; V1 APIs reject those delivery modes until supported.

**SSH provisioning:** first validate host identity and OS/runtime compatibility, prepare a version-pinned artifact plus persistent volume/unit and restrictive secret files, then stream redacted progress. Install is idempotent and verifies service health and authenticated enrollment before reporting success. On failure preserve actionable logs and describe created resources. Never use `InsecureIgnoreHostKey`, an unpinned `latest` image, or an empty systemd branch that reports success. Prefer a short-lived deployment key; do not persist SSH passwords/private keys as probe config.

**Public push gateway:** reuse the existing push authentication/HMAC and missed-beat semantics; add rate/size limits and durable relay. Ordinary external callers need a certificate trust strategy they can validate, often a platform-managed public domain certificate. Internal hub fingerprint pinning does not make a self-signed raw-IP URL trusted by generic webhook clients. Treat this as a separate public API surface with its own tests.

## 13. Primary references

- [Go TLS verification contract](https://pkg.go.dev/crypto/tls#Config): custom verification must fail closed when ordinary verification is disabled.
- [Go SSH host-key verification](https://pkg.go.dev/golang.org/x/crypto/ssh#InsecureIgnoreHostKey): accepting arbitrary host keys is unsuitable for production provisioning.
- [coder/websocket API](https://pkg.go.dev/github.com/coder/websocket): connection lifecycle, bounded reads, and ping/pong behavior. Message multiplexing, durable delivery, and replay are application responsibilities.
- [MariaDB partitioning limitations](https://mariadb.com/docs/server/server-usage/partitioning-tables/partitioning-limitations): partition keys constrain unique indexes and foreign keys.
- [SQLite WAL](https://www.sqlite.org/wal.html) and [synchronous settings](https://www.sqlite.org/pragma.html#pragma_synchronous): document the chosen persistence guarantee and test crash recovery.


### Local foundation correction contract — 2026-09-20

Ordinary bootstrap without a probe secret key keeps the legacy availability
runtime. The integrated key-configured path verifies installation ownership,
prepares/activates local configuration and selects the durable availability outbox.
Its recorder owns incident/alert creation, initial delivery and escalation registration
in one transaction. The legacy dispatcher does not repeat those effects. Due
escalation steps enqueue deliveries and advance their ladder atomically; provider
I/O runs only through the consumer. This corrects the initial 2026-09-20 guard,
which enabled both delivery owners in the follow-up patch. The real two-worker
MariaDB smoke verifies this integration; final project gates remain recorded in
IMPLEMENTATION_STATUS.md. M2 remote connectors are opt-in through
`PROBES_ENABLED=true` in worker/all mode and the separate probe executable.

Applied local execution reads a complete source definition under a serializable
transaction on MariaDB (explicit isolation, independent of session defaults), or a
SQLite writer transaction. Re-encoding with the selected snapshot's revision and
timestamps must match its hash. Only that captured definition may supply checker,
proxy, channel and template settings for starting a check or sending an alert. A changed
source fails closed until a new revision is prepared and activated. Activation uses the same isolation so source
updates, deletes and phantom relationship inserts cannot commit between its reads
and commit. No checker/provider I/O occurs under database locks. This deliberately
conservative reader is a foundation, not a high-throughput refresh architecture.
A scheduler tick that finds saved but unapplied settings tries again for up to 775 ms.
Without that, saves in the rhythm of the ticks could keep every check from starting. On a hub
with hundreds of monitors, saves that follow each other without a pause still keep new checks
and alerts waiting until a few seconds after the last one.

Settings can be saved and applied while a check runs. Its result stays valid if the assignment
generation is the same and the monitor is still checked in the same way. `domain.CheckDigest`
decides that: it covers everything a result depends on, such as the type, the target, the
expected answer and the proxy, but not the name, retries, reminders or channels. The hub stores
a valid result under the revision that is active at that moment, and that one supplies retries,
channels and the first escalation step. For this it opens the stored revisions, not the source
tables, so it need not wait until saved settings are applied. The storing transaction requires
that the revision is still active and tries again if it is not. Only two kinds of
changes make a result wait, for up to 15 seconds: somebody changed the monitor's probes, health
policy, alert delivery or resource bindings, or the monitor was just turned on and a push
arrives. A result that is not valid anymore is dropped
(`ErrSettingsChanged`) and the monitor is checked again at once. A hub process stores
the results of one monitor in the order in which they reached it, so a waiting push holds back
the next one. A remote
probe follows the same rule: new settings cancel only the running checks whose monitor is now
checked in another way. New settings also make all other monitors of a probe due at once, but
not one whose result was just stored under them: it waits for its interval or retry. A check
that was skipped for a maintenance window is not valid anymore if the new settings have no
active window.

Both sides of a save lock in the same order: the local sequence, the reserved registration, then
monitors. A result locks the registration although it does not change it. Otherwise a new
monitor and a result could each hold what the other one needs, and MariaDB would end one of
them. Reading all settings locks more rows than any fixed order can cover, so a write that loses
such a deadlock (`Error 1213`) is repeated, up to three times. So is a transaction that wants to
change a row which is newer than its snapshot (`Error 1020`), such as a monitor whose lease was
just renewed. A statement outside a transaction is repeated by the connection resolver in
`mariadb/deadlock.go`. An insert that returns its new ID is not repeated there, because it runs
as a query.

Installation initialization and every protected write take the reserved local
registration lock first. Initialization verifies retained history inside that
transaction before binding a key. A write to an initialized installation supplies
a key confirmation derived by its protector; the store compares it with the durable
binding before accepting ciphertext. Pre-installation prepared history remains
supported for explicit verified adoption. No key confirmation is returned in views.

Availability lifecycle reuses the open incident across maintenance. The atomic
recorder owns due resend reservations and resolves into one durable per-channel
recovery intent. If the outage was never delivered, that recovery intent is a delayed
summary. The consumer supersedes an obsolete claimed DOWN without doing direct
summary I/O. All sends, including summaries, use claim checks and durable outcomes.
Acknowledgement suppresses a claimed unsent DOWN even on attempt one.

Migration 050 upgrades the outbox constraint for previously applied 045 databases
and preserves existing rows. Run upgrades with writers stopped; downgrade refuses
zero-attempt superseded rows which the old schema cannot represent.

Migration 051 records escalation policy/step identity on durable availability
work. Its downgrade refuses to erase retained escalation context. A source refresh
coalesces successful configuration mutation hints, with a five-second reconciliation
fallback for lost hints/non-HTTP writers. Refresh stops with the runtime context.
Monitor creation takes the local registration lock before inserting monitor rows,
matching serializable source-read order and avoiding the reproduced MariaDB deadlock.
