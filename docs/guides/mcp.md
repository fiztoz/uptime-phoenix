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

Paused monitors produce no scheduled checks. Maintenance suppresses alerts
while checks continue. The uptime calculation divides UP checks by recorded
non-maintenance checks. A missing percentage means no eligible observations.
