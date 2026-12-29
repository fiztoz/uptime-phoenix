# Read Phoenix with MCP

Connect an MCP client to `POST /api/mcp` to read monitor health, recent checks,
alerts, maintenance and extension discovery. Use a Phoenix API key with the
`mcp` or `mcp:read` scope, or, where an operator has turned it on,
[sign in with OAuth](#connect-an-mcp-app-with-sign-in-oauth). An administrator must enable key creation on
delegated accounts. A session bearer token also works. The authenticated
account’s current permissions apply on every request. Each tool call produces
an audit log entry with the user ID, key ID, tool name and outcome.

Set `PHOENIX_API_KEY` privately in your shell. Register your installation in
Claude Code with its public HTTPS address.

```sh
claude mcp add --transport http --scope local phoenix https://phoenix.example.com/api/mcp \
  --header "Authorization: ApiKey ${PHOENIX_API_KEY}"
claude mcp list
```

The client stores the configured header with this connection. Keep the key in
your personal configuration and revoke it in Phoenix when you remove access.

| Tool | Result |
| --- | --- |
| `phoenix_whoami` | Authenticated user, role, credential scopes, and extension access |
| `phoenix_list_monitors` | Up to 100 visible monitors, filtered by status, checker type, tag, group ID or name query |
| `phoenix_get_monitor` | Settings, redacted configuration and standard monitor statistics |
| `phoenix_monitor_heartbeats` | Up to 500 newest checks since an RFC3339 instant within 30 days. The default window is 24 hours. Multi-probe monitors return periods of one overall status. |
| `phoenix_monitor_stats` | Current latency, mean positive ping over 24 hours, uptime over 24 hours and 30 days, and available TLS expiry |
| `phoenix_get_health_changes` | Visible monitors with evidence since an RFC3339 instant. Hidden monitors are omitted. |
| `phoenix_get_health_summary` | Counts of visible monitors by current health. Paused is separate from recorded status, and unknown is not up. |
| `phoenix_get_monitor_regions` | [Redacted regional health](#read-regional-health) for one monitor; requires probes and an explicitly scoped admin-owned key. |
| `phoenix_get_incident_timeline` | Up to 100 status changes, alerts and maintenance boundaries for one visible monitor, with its newest check. Messages and titles are omitted. |
| `phoenix_find_related_failures` | Visible monitors whose down evidence overlaps one monitor. This is time overlap, not a diagnosed cause. |
| `phoenix_get_availability_report` | Existing 24-hour and 30-day sample uptime for one visible local monitor. Overall monitors do not reuse local samples. |
| `phoenix_compare_monitors` | Safe summaries for two or three explicitly selected visible monitors. One hidden monitor fails the entire comparison. |
| `phoenix_investigate_monitor` | Up to 100 recent observations for one visible monitor, with live pause, maintenance and alert context. [REST and browser equivalents](#investigate-one-monitor). |
| `phoenix_list_alerts` | Open, firing, acknowledged or resolved alerts for visible monitors |
| `phoenix_list_incidents` | Installation-wide status page incidents, available to administrators |
| `phoenix_list_maintenance` | Visible schedules, optionally active now or upcoming within 168 hours |
| `phoenix_list_extensions` | Readable deployed extensions and their published MCP gateway paths |

Use `phoenix_whoami` to check the grants attached to a connection. Extension
gateway access also needs an appropriate `ext:` scope on an API key.

## Connect an MCP app with sign-in (OAuth)

If your administrator has turned on OAuth and registered your MCP app, you
can connect it without an API key:

1. Add `https://phoenix.example.com/api/mcp` to the app. It opens Phoenix in
   your browser.
2. Sign in if Phoenix asks you to.
3. Check the request: your account, the app's name and ID, where it sends
   you back, the resource and the time left. Choose **Allow** or **Deny**.

The app then reads Phoenix as you, read-only (`mcp:read`), with whatever
monitors you can see at the time of each call. It gets the monitor, health,
investigation, alert and maintenance tools, but never the administrator,
incident, extension, regional or federation tools, even if you are an
administrator. Its access tokens last ten minutes and the connection at
most 30 days. To cut it off, open **Settings → Connected apps** and choose
**Disconnect**; the app's next call is refused.

The app must support a pre-registered client ID and a fixed callback
address. Phoenix has no dynamic client registration, so an app that relies
on it cannot connect this way; use an API key instead.

### Turn on OAuth (operators)

OAuth is off by default. To turn it on, set:

| Setting | Value |
| --- | --- |
| `MCP_OAUTH_ENABLED` | `true` |
| `MCP_OAUTH_CLIENTS` | A JSON array of up to 64 apps, each with exactly `id`, `name` and `redirect_uri` |
| `PUBLIC_URL` | Phoenix's `https` origin with no path. It is the issuer, the MCP audience and the only host the OAuth routes answer on. |
| `TRUSTED_PROXY_CIDRS` | The HTTPS proxy in front of Phoenix, which must send `X-Forwarded-Proto: https`. Phoenix does not terminate TLS, so it refuses to start OAuth without one. |

```sh
MCP_OAUTH_CLIENTS='[{"id":"desktop-assistant","name":"Desktop Assistant","redirect_uri":"http://127.0.0.1:33418/callback"}]'
```

Each callback is matched exactly. It must be `https`, or `http` on
`localhost`, `127.0.0.1` or `[::1]` with a fixed port, with no query or
fragment. Use the same host name as the app: `localhost` and `127.0.0.1` are
two different callbacks. The
`name` is what users see on the consent page, so use the app's real name.
Startup checks the whole configuration and refuses a mistake with a message
naming it.

With Helm, set `mcpOAuth.enabled` and `mcpOAuth.clients` (`id`, `name`,
`redirectUri`), plus `config.publicUrl` and `TRUSTED_PROXY_CIDRS` in
`config.env`. The chart checks the same prerequisites when it renders.

```yaml
mcpOAuth:
  enabled: true
  clients:
    - id: desktop-assistant
      name: Desktop Assistant
      redirectUri: http://127.0.0.1:33418/callback
```

#### Claude Code

Claude Code calls back on `http://localhost:PORT/callback`. Register it with a
port that is free on your users' computers:

```yaml
    - id: claude-code
      name: Claude Code
      redirectUri: http://localhost:33418/callback
```

Each user then adds Phoenix once and signs in:

```sh
claude mcp add --scope user --transport http --client-id claude-code \
  --callback-port 33418 phoenix https://phoenix.example.com/api/mcp
claude mcp login phoenix
```

#### Codex and Pi

Both call back on `127.0.0.1`. Give each app its own entry and port:

```yaml
    - id: codex
      name: Codex
      redirectUri: http://127.0.0.1:33419/callback
    - id: pi
      name: Pi
      redirectUri: http://127.0.0.1:33420/callback
```

For Codex, add this to `~/.codex/config.toml`, then run `codex mcp login phoenix`.
Keep the port in `callback_url`: without it Codex picks a random one, which Phoenix
refuses.

```toml
[mcp_servers.phoenix]
url = "https://phoenix.example.com/api/mcp"

[mcp_servers.phoenix.oauth]
client_id = "codex"
callback_url = "http://127.0.0.1:33419/callback"
```

For Pi, add this to `~/.pi/agent/mcp.json`, then run `pi mcp login phoenix`:

```json
{
  "mcpServers": {
    "phoenix": {
      "url": "https://phoenix.example.com/api/mcp",
      "oauth": { "clientId": "pi", "callbackPort": 33420 }
    }
  }
}
```

Each client IP may start 30 authorizations and make 30 token requests a
minute. With `REDIS_URL` set, all replicas share those budgets.
`JWT_SECRET` also keys the consent handoff: rotating it cancels consent
requests in progress (at most ten minutes old), not connections.

To stop all OAuth access, set `MCP_OAUTH_ENABLED=false`. The OAuth routes
then answer 404 and `/api/mcp` stops accepting the tokens. Connections stay
stored and work again if you turn OAuth back on before they expire.
Removing an app from `MCP_OAUTH_CLIENTS` ends its connections, because every
token is checked against the current registration.

## Read health changes

`phoenix_get_health_changes` requires `since` as an RFC3339 instant no more than 30 days ago. REST callers use `GET /api/automation/v1/health/changes?since=2026-12-12T11:00:00Z`. The response contains only monitors the caller can see. It examines at most 100 of them and sets `truncated` when there are more. It does not treat missing evidence as healthy.

## Summarize visible health

`phoenix_get_health_summary` takes no arguments. The equivalent REST read is
`GET /api/automation/v1/health/summary`, using a session or `read` key. Counts
cover every monitor the caller can currently see, not one 100-item page. A
paused monitor is counted as paused rather than by its last check. Missing
policy evidence remains `unknown` and is never counted as up or down. No monitor
names or hidden counts are returned. A storage failure returns an error, not a
healthy empty fleet.

## Read regional health

With probes enabled, an administrator can select `regional:read` in **Settings → API Keys**.
It adds detail to a read surface; it does not grant one on its own. Prefer
`mcp:read` plus `regional:read` for MCP, or `read` plus `regional:read` for
REST. Full `mcp` also qualifies but includes separate admin mutations.
Existing keys and session tokens do not acquire this tool. The session-only
dashboard routes are unchanged. Demotion or revocation removes access.

Call `phoenix_get_monitor_regions` with `{"monitor_id": 42}`, or send
`GET /api/automation/v1/monitors/42/regions` without query parameters. Both
return a current snapshot, not historical uptime. `overall_status` follows
the monitor's policy. A local-only monitor has `scope: "local"`, no regions
and a null overall status; use the investigation tool for local samples.

Each assignment has a monitor-specific alias, a status and a freshness
category: `fresh`, `stale`, `missing`, `incomplete` or `paused`. Missing,
expired or invalidated samples never appear up. `fresh_count` and
`total_count` cover the whole set, even if `truncated` limits the response
to the first 100 aliases. Aliases stay stable across replicas and assignment
reordering, but change on installation signing-secret rotation. Do not
compare aliases across monitors or treat them as locations. No probe IDs,
labels, individual timestamps, connection details or raw diagnostics are returned.

## Read one monitor timeline

`phoenix_get_incident_timeline` uses the same `monitor_id`, `from`, and `to` arguments as investigation. REST callers use `GET /api/automation/v1/monitors/{id}/timeline`. Events are newest first and include only timestamps, event kinds, and numeric IDs. A check appears only when it changed the status, except the newest one, so a quiet month is one event. Alert history is available for local monitors; overall monitors report `overall_alerts_unavailable` rather than substituting local alerts. Only active single maintenance windows contribute boundaries. Cron or inactive windows add `unsupported_maintenance` instead of being silently omitted. A hidden monitor is not found.

## Compare selected monitors

`phoenix_compare_monitors` accepts `monitor_ids` with two or three distinct IDs and the same optional `from` and `to` window. REST callers send that JSON body to `POST /api/automation/v1/monitors/compare`. The result preserves request order and includes only monitor ID, scope, pause, maintenance and alert context, observation count, coverage, and truncation. It does not return monitor names or raw observations. If any requested monitor is missing or hidden, the whole comparison returns not found.

## Read sample availability

`phoenix_get_availability_report` takes `monitor_id` and returns the existing sample-based 24-hour and 30-day percentages. REST callers use `GET /api/automation/v1/monitors/{id}/availability`. A null percentage means no effective observations, not zero or full uptime. Maintenance checks are excluded by the existing calculation. For a multi-probe monitor, the report returns `overall_uptime_unavailable` instead of presenting local samples as overall availability.

## Find overlapping failures

`phoenix_find_related_failures` uses `monitor_id`, `from`, and `to`. REST callers use `GET /api/automation/v1/monitors/{id}/related-failures`. It returns at most 20 other visible monitors with overlapping down evidence and labels the relation `time_overlap`. It examines at most 100 visible monitors and sets `truncated` when there are more. It does not identify a cause or include hidden monitors.

## Investigate one monitor

Call `phoenix_investigate_monitor` with `{"monitor_id":42}` or specify RFC3339
`from` and `to` instants. For example, to inspect just one hour:

```json
{"monitor_id":42,"from":"2026-12-10T02:00:00Z","to":"2026-12-10T03:00:00Z"}
```

The equivalent [REST operation](../reference/automation-v1.openapi.json) is
`GET /api/automation/v1/monitors/42/investigation?from=2026-12-10T02:00:00Z&to=2026-12-10T03:00:00Z`.
Use a session or a `read` key for REST, not an MCP-only key. Hidden and missing
monitors both return `404`. Neither surface runs a new check. No raw target,
checker message, credentials, probe ID or maintenance title is returned.

- `window` includes `from` and excludes `to`. The end defaults to now and cannot
  be in the future. The start defaults to 24 hours before the end; maximum span
  is 30 days. Output times are UTC.
- `observations` are newest first. `scope: local` reports recorded checks and
  positive measured `ping_ms` where present. For a truncated local page, reuse
  the response's `window.from` and `window.to`, and send `next_before_time` and
  `next_before_id` as `before_time` and `before_id` to get the next older page.
  A timestamp alone is not a cursor: several checks can share it.
- `scope: overall` reports periods of one overall status with exclusive `end`
  and no latency. A day without a status change is one entry. Use a shorter window if truncated; overall pages do not accept
  the local cursor. Never interpret an
  empty array, `unknown`, or a gap as either healthy or down.
- `current` describes **now**, not the historical window. `paused` means checks
  are stopped; `maintenance_active` means alert suppression is active. `open_alert`
  covers a firing or acknowledged local alert. Overall alert aggregation is not
  available here: multi-probe results return `null`, not `false`, for that field.
- `coverage.gaps` names known missing evidence or unavailable context. A failed
  optional lookup yields `null` and a gap. `complete` means no such gaps were
  detected, not that every expected sample arrived. `truncated` is independent.
  Failure of the required history read returns an error instead of an empty success.

### Optional browser assistant pilot

Build the frontend with `VITE_WEBMCP_ENABLED=true bun run build` from `web/`
**before** embedding it in the Go binary. The default build omits this tool.
This is a build-time flag, not a server environment toggle. The pilot targets the
[evolving WebMCP document API](https://webmachinelearning.github.io/webmcp/);
no browser extension, agent or external model is installed by Phoenix.

On a secure, top-level, authenticated monitor detail page with a same-origin API
and browser support, **Browser assistant access** shows **Turn on…**. Phoenix asks
once per sign-in: a confirmation explains what an assistant can read, and after
you allow it, every monitor detail page you open in this browser registers
`phoenix_investigate_current_monitor` for that monitor only. The tool takes no
arguments. The browser assistant can receive the current monitor ID, default
evidence window, statuses, timings and coverage gaps. Allow it only if you intend
to share those details. It uses normal session authorization, not an API key.

The choice is kept only in this browser and bound to the current sign-in: other
tabs of the same sign-in share it, while signing out, signing in again or another
account signing in starts with it off. No server setting can turn it on. **Turn
off** withdraws it in every tab. Leaving a monitor page withdraws that page's
tool and cancels its outstanding reads; the next monitor page registers its own.
Withdrawal cannot recall data already shared. Browsers without WebMCP keep the
normal dashboard without the control.

Chrome 159 exposes the API behind `chrome://flags/#enable-webmcp-testing` ("WebMCP
for testing"), off by default. Chrome does not cancel a tool call that is already
running when the tool is withdrawn, so Phoenix aborts its own reads and returns
`unavailable` instead of a stale result.

This pilot has no write or confirmation tool. Federation and admin operations
are separate remote MCP features and are not available through the browser pilot.

## Federate ECS and Kafka summaries (operator opt-in)

Federation adds only reviewed summary tools to Phoenix's `/api/mcp`. It does
not change the direct extension MCP endpoint or dashboard. Both options are off
by default and select an **already registered** extension (Helm: `config.env`):

| Select a catalog ID | Example tool name | Pinned receiver revision |
| --- | --- | --- |
| `MCP_ECS_FEDERATION_EXTENSION_ID=storage` | `ext__storage__ecs_namespace_summary` | ECS `381dba1` |
| `MCP_KAFKA_FEDERATION_EXTENSION_ID=queue` | `ext__queue__kafka_clusters_summary` | Kafka `204891a` |

Use distinct IDs if both are enabled. Each entry needs a programmatic Service
gateway, explicit `mcpPath`, and matching per-extension signing configuration
on Phoenix and the receiver. Phoenix pins the input and output schemas and
never accepts a caller-provided destination or imports additional tools.

Both tools take `{}`. A key needs `mcp:read` (or `mcp`), the corresponding
`ext:<id>:read` scope (or a broader matching extension scope), and a current
owner grant of at least read for that ID. Session logins do not get these
tools. Phoenix rechecks the key and grant before dispatch and again after
the receiver responds. If access was revoked during the call, Phoenix
withholds the summary. It signs a fresh receiver identity capped at read
even for a write key and never sends the original credential or cookies
downstream.

The ECS result contains source ID, trace ID, poll and metering timestamps, poll and
inventory status, usage and quota bytes, and bucket counts. It contains no
namespace or bucket names, raw errors, links, or extension-provided text.
`null` means evidence is unavailable, not zero. `complete` requires a successful
poll and inventory, fresh poll and metering timestamps per the receiver's stale
after threshold, and no stale buckets. ECS can report a recent poll with older
metering; the two timestamps are intentionally separate.

The Kafka result contains source ID, trace ID, the range of fresh successful
poll times, and counts of configured, fresh, storage-covered, and topic-covered
clusters. `total_bytes` is the sum of replica-inclusive storage across all
configured clusters, or `null` if any cluster lacks fresh complete storage
data. `topics` additionally requires complete metadata for every cluster.
`complete` requires at least one cluster and coverage for both totals. An empty
installation reports neither total. The response omits cluster, broker and
topic identities, raw errors and threshold settings. Threshold changes are
never federated, even when the key can change them on the direct Kafka endpoint.

An unreachable, incompatible, oversized, or saturated receiver is omitted
from discovery; a cached invocation fails rather than substituting data. Core
MCP tools remain available. Verification and calls share a separate two-request
limit per Phoenix process, a three-second deadline per attempt and a 128 KiB
limit per upstream response. No cross-user result or discovery cache is used.
Before enabling on a deployment, verify the registered Service path and the
source egress/destination ingress policies with a read-scoped test key. Remove
the corresponding environment variable and roll the Phoenix API pods to disable it;
existing direct extension access is unaffected.

### Read one monitor with selected extension evidence

`phoenix_investigate_monitor_with_extensions` combines the existing monitor
investigation with one or two explicitly selected, authorized catalog IDs.
For example, if both definitions above are enabled and the caller has both
grants:

```json
{"monitor_id": 42, "extension_ids": ["storage", "queue"]}
```

Optional `from` and `to` apply only to **monitor** observations; extensions return
their current retained summaries and own poll or metering timestamps. This
tool does not discover dependencies or infer a cause. A hidden monitor or a
denied, disabled, or missing source rejects the entire request before
contacting either receiver.

The response contains the usual `monitor` investigation and an `extensions`
array in request order. Each entry has its own `status`: `available` with its
ECS or Kafka summary (whose own `complete` flag still applies), `timed_out`, or
`unavailable` with no summary. An unavailable source does not erase the
monitor or the other source. The calls share the existing two-request budget,
with up to three seconds per receiver and eight seconds for the whole tool.

## Change Phoenix from MCP

An administrator can also run five bounded mutations. They are registered only
for an API key owned by an account that is **currently** an administrator and
holds the full `mcp` scope. A session bearer token, a `mcp:read` key and an
ordinary account never see them, even when the same person connects twice with
different credentials. Because the authorization is resolved from storage on
every request, a demotion, a deleted key or a narrowed scope removes the tools
on the next call without a reconnect. Every mutation writes an `MCP admin
action` audit line naming the acting user, the key and the target.

| Tool | Effect |
| --- | --- |
| `phoenix_ack_alert` | Acknowledges a firing alert as the calling administrator. Repeating it is a no-op; a resolved alert is refused. |
| `phoenix_pause_monitor` | Stops scheduled checks. A paused monitor is not DOWN and raises no alert. |
| `phoenix_resume_monitor` | Restarts scheduled checks. Resuming a privileged monitor type is re-authorized. |
| `phoenix_create_maintenance` | Opens one `single` strategy window that suppresses alerts while checks continue. |
| `phoenix_set_extension_access` | Sets one account's exact grant for one deployed extension, or revokes it with `none`. |

`phoenix_create_maintenance` refuses arguments that could hide an outage or
silence alerts indefinitely:

- the window must have an explicit `end`;
- it cannot exceed 24 hours;
- it cannot start in the past (one minute of clock slack is tolerated);
- it cannot be scheduled more than 30 days ahead;
- it accepts at most 100 monitor IDs, and every ID must be a monitor the caller
  can see;
- the whole monitor set is validated before anything is written, so a rejected
  call leaves no window behind. If linking monitors fails after the window row
  is created, the row is deleted rather than left suppressing nothing.

A window with no monitors suppresses nothing. Pass `monitor_ids` unless you only
want the schedule recorded on a status page.

`phoenix_set_extension_access` changes exactly one grant. All other grants keep
their level, original grantor, and timestamp. It records the calling administrator as `granted_by` in
the durable grant audit, and it only addresses extensions that are deployed in
this installation's catalog. Use `level: none` to drop the exact grant; a
wildcard grant that still covers the extension is reported in
`wildcard_level` and is never removed implicitly. This tool changes
authorization, so it is annotated destructive even though repeating the same
request is idempotent.

```text
phoenix_pause_monitor      {"monitor_id": 4}
phoenix_resume_monitor     {"monitor_id": 4}
phoenix_ack_alert          {"alert_id": 12}
phoenix_create_maintenance {"title": "Upgrade", "end": "2026-01-02T03:00:00Z", "monitor_ids": [4]}
phoenix_set_extension_access {"user_id": 7, "extension_id": "grafana", "level": "read"}
```

Note that a demoted administrator without the `can_create_api_keys` capability
loses API key access to `/api/mcp` entirely; the endpoint answers `403` before
any tool is resolved. Grant the capability, or remove the key, when an account
hands back its administrator role.

Paused monitors produce no scheduled checks. Maintenance suppresses alerts
while checks continue. The uptime calculation divides UP checks by recorded
non-maintenance checks. A missing percentage means no eligible observations.
