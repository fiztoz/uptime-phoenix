# Proxies & API Keys

Both features are **admin-only** and live under **Settings** in the Uptime Phoenix UI.

---

## Proxies

### What It Is

A proxy lets you route a monitor's outbound HTTP/TCP/SOCKS check traffic through an intermediary server instead of connecting directly from the Uptime Phoenix pod. This is useful when:

- The target sits behind a firewall or VPN that only the proxy can reach.
- You need to test how a service looks from a specific geographic location or network.
- Corporate policy mandates all outbound traffic go through a forward proxy.
- You want to mask the origin IP of health-check requests.

Uptime Phoenix supports three protocols: **HTTP**, **HTTPS**, and **SOCKS5**. (SOCKS4 is intentionally excluded — Go's `x/net/proxy` package only implements a SOCKS5 dialer.)

### How to Set Up

1. Go to **Settings → Proxies**.
2. Fill in the form:
   - **Protocol** — `http`, `https`, or `socks5`.
   - **Host** — the proxy hostname or IP (e.g. `proxy.corp.example.com`).
   - **Port** — the proxy port (1–65535).
   - **Requires auth** — tick if the proxy needs a username/password.
   - **Active** — untick to temporarily disable the proxy without deleting it.
   - **Default** — tick to make this the default proxy for new monitors (at most one default per admin).
3. Click **Add proxy**.

You can edit or delete a proxy from the list at any time. Deleting a proxy that a monitor is currently using causes that monitor's checks to fall back to a direct connection on the next check tick.

### How to Assign to a Monitor

When creating or editing a monitor, the **Proxy** dropdown in the monitor form lists all active proxies. Select one to route that monitor's checks through it. Select "None" (or leave it blank) for direct connections.

Behind the scenes:
- The scheduler resolves the monitor's `proxy_id` to the actual proxy credentials before each check.
- The proxy configuration is cached for 30 seconds to avoid a DB query on every check tick.
- If the proxy is marked inactive or deleted, the check silently falls back to a direct connection.
- Only the HTTP checker currently supports proxies. TCP, ping, DNS, and other checker types connect directly regardless of proxy assignment.

### Default Proxy

Marking a proxy as **Default** does **not** auto-assign it to every monitor — it only pre-selects it in the monitor creation form. You must still explicitly assign it per monitor.

### Security Note

Proxy passwords are stored in plaintext in the database because the checker needs the raw credential to dial the proxy. They are **never** exposed via the API — the `GET /api/proxies` endpoint returns a `ProxyView` that omits the password field entirely. The backup export does include proxy passwords (to allow full restore), so treat backups as sensitive.

---

## API Keys

### What It Is

An API key is a long-lived credential that lets scripts, CI pipelines, and external tools talk to the Uptime Phoenix REST API without interactive browser login. API keys are scoped and can be revoked independently of the user account that created them.

Administrators manage keys for the installation in **Settings → API Keys**. To delegate access, enable **Can create API keys** on a user's account. That user can then create, list and revoke their own credentials in Settings. Each self-service key needs a future expiration within `API_KEY_MAX_AGE_DAYS` (default 90, configurable from 1 to 90). Administrators can set an optional expiry on the administrative endpoint.

### Scopes

| Scope | Access |
|---|---|
| `read` | Reads monitors, groups, heartbeat history, stats, [investigations](mcp.md#investigate-one-monitor), alerts, maintenance, insights and extension discovery within the owner's permissions. The installation-wide incident list retains its admin gate. |
| `write` | Existing admin automation endpoints for user management, config-as-code and probe operations. |
| `regional:read` | Admin-owned keys only. Adds [redacted regional health](mcp.md#read-regional-health) to `read` and/or `mcp:read` (also `mcp`) when probes are enabled. Not a standalone scope. |
| `metrics` | Authenticates an administrative key to the Prometheus `/metrics` endpoint. |
| `ext:<id>`, `ext:<id>:read`, `ext:*` | Call registered extension APIs through Phoenix. The read suffix caps the key's grant. The wildcard is administrative. |
| `mcp`, `mcp:read` | [Phoenix MCP](mcp.md) only. Prefer `mcp:read` for read-only clients; full `mcp` on an administrator account also exposes five mutation tools. |

Keys default to `read` when no scopes are specified. A delegated user can request `read`, the MCP scopes and concrete scopes for deployed extensions on which they hold at least `read`. Removing their key capability disables their keys on the next request. Changing an extension grant changes its effective access immediately. Existing Prometheus users should ensure their key includes `metrics` before upgrading.

### Creating and using a key

1. Open the API Keys panel in Settings.
2. Enter a name, select the scopes and set the expiry.
3. Create the key and copy the `phx_...` value. Phoenix stores its SHA-256 hash and returns the plaintext only on creation.

Pass the key in the `Authorization` or `X-API-Key` header.

```sh
curl -H "Authorization: ApiKey $PHOENIX_API_KEY" https://phoenix.example.com/api/monitors
curl -H "X-API-Key: $PHOENIX_API_KEY" https://phoenix.example.com/api/extensions
```

| Management endpoint | Session authorization |
|---|---|
| `POST/GET /api/me/api-keys`, `DELETE /api/me/api-keys/:id` | Owner with the key-creation capability |
| `POST/GET /api/api-keys`, `DELETE /api/api-keys/:id` | Administrator. The list includes all owners. |
| `GET/PUT /api/users/:id/extension-access` | Administrator. PUT atomically replaces the supplied array in `{"grants":[{"extension_id":"reports","level":"read"}]}`. Use an empty array to revoke every grant. |

### Calling an extension

An administrator grants a user **read** or **write** on the extension. The user creates a key containing `ext:<id>` or `ext:<id>:read`. Add `read` to the key to discover enabled endpoints through `GET /api/extensions`. For example, a deployment whose extension id is `storage` exposes the ECS identity endpoint here.

```bash
curl --fail-with-body -H "Authorization: ApiKey $PHOENIX_API_KEY" \
  https://phoenix.example.com/api/extensions/storage/call/api/v1/whoami
```

If the catalog entry includes `mcp`, configure your MCP client to send the same header to that URL. Each receiver lists and runs tools for the signed user's effective access. The gateway allows 120 GET/HEAD requests and 30 other requests per minute per user and extension. A 403 indicates insufficient access, a 404 indicates an unavailable route or entry, and a 429 indicates the request budget is exhausted.

### Example: Prometheus Scrape Config

```yaml
# prometheus.yml
scrape_configs:
  - job_name: phoenix
    metrics_path: /metrics
    authorization:
      type: ApiKey
      credentials: phx_abc123...  # a metrics-scoped API key
    static_configs:
      - targets: ['phoenix.example.com:443']
    scheme: https
```

### Example: CI Pipeline (Config-as-Code)

```bash
# Export current config
curl -s -H "Authorization: ApiKey phx_..." \
  https://phoenix.example.com/api/config/export > config.yaml

# Validate a proposed config
curl -s -X POST -H "Authorization: ApiKey phx_..." \
  -H "Content-Type: application/json" \
  -d @config.json \
  https://phoenix.example.com/api/config/validate

# Apply (idempotent)
curl -s -X POST -H "Authorization: ApiKey phx_..." \
  -H "Content-Type: application/json" \
  -d @config.json \
  https://phoenix.example.com/api/config/apply
```

### Revoking a Key

Click **Revoke** next to any active key in the list. This is irreversible — any integration still using that key starts failing immediately. Issue a new key and update your callers.

### Expiry

A key with an `expires_at` date stops working after that timestamp. Expired keys are rejected silently (the middleware checks `APIKeyExpired` on every request). You can set or change expiry by creating a new key — there is no "edit key" endpoint.

### Security Notes

- Keys are `phx_`-prefixed, 256-bit random, base64url-encoded.
- Only the SHA-256 hash is stored — the plaintext is irretrievable after creation.
- Keys inherit the creating user's authority. If the user is deleted, their keys become orphaned (the hash lookup returns nothing, so they stop working).
- The `/api/backup/export` endpoint deliberately does **not** accept API keys — it requires a session JWT because the export contains secrets.
