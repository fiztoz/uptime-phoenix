# Read Phoenix with MCP

Connect an MCP client to `POST /api/mcp` to read monitor health, recent checks,
alerts, maintenance and extension discovery. Use a Phoenix API key with the
`mcp` or `mcp:read` scope. An administrator must enable key creation on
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
| `phoenix_monitor_heartbeats` | Up to 500 newest checks since an RFC3339 instant within 30 days. The default window is 24 hours. Multi-probe monitors return retained policy intervals. |
| `phoenix_monitor_stats` | Current latency, mean positive ping over 24 hours, uptime over 24 hours and 30 days, and available TLS expiry |
| `phoenix_list_alerts` | Open, firing, acknowledged or resolved alerts for visible monitors |
| `phoenix_list_incidents` | Installation-wide status page incidents, available to administrators |
| `phoenix_list_maintenance` | Visible schedules, optionally active now or upcoming within 168 hours |
| `phoenix_list_extensions` | Readable deployed extensions and their published MCP gateway paths |

Use `phoenix_whoami` to check the grants attached to a connection. Extension
gateway access also needs an appropriate `ext:` scope on an API key.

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

`phoenix_set_extension_access` is a replacement, not an addition: it re-writes
the account's full grant list with the one named entry changed, so every other
grant keeps its level. It records the calling administrator as `granted_by` in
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
