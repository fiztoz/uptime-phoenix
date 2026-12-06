# Dashboard launch tickets for Kafka and ECS

Phoenix, Kafka and ECS agreed the v1 contract for optional, short-lived dashboard access. By default Phoenix still redirects an authorized iframe to its registered Ingress path. Each extension or its Ingress authenticates that default launch. Helm rejects a nonempty `uiToken` and the runtime excludes entries carrying one. [Current Phoenix contract](../ARCHITECTURE.md#k8s-extensions-hook-not-a-monitor-type) · [Phoenix #332](https://github.com/fiztoz/uptime-phoenix/issues/332) · [Kafka receiver discussion](https://github.com/fiztoz/kafka-phoenix-ext/pull/15#issuecomment-7362527373) · [ECS receiver issue](https://github.com/fiztoz/ecs-phoenix-ext/issues/17)

## Registration and reachability

An omitted `launchMode` or explicit `ingress` selects the existing Ingress-authenticated iframe. Explicit `launchMode: ticket-v1` selects the protocol below. Only ticket entries gain a public `launchMode` field. Unknown explicit modes, duplicate IDs, overlapping paths and incomplete ticket configuration must fail closed at admission and runtime. A client calling the existing `GET /api/extensions/:id/frame` for a ticket-only entry gets a credential-free relaunch message. The existing `uiToken` rejection applies in both modes.

V1 targets a top-level HTTPS Phoenix origin and a receiver under a distinct, registered path on that origin, such as `/kafka` or `/storage`. Derive the public form action by appending `/session` to that path. Admit canonical ASCII path segments and reject encodings, traversal, reserved Phoenix paths, query strings and fragments. Bind the registration to the configured public origin, extension ID and complete form destination. A changed destination invalidates outstanding tickets. The receiver uses a separately configured, fixed HTTPS Phoenix service URL for redemption, with certificate verification and redirects disabled. Its service address, trust material and credentials are private configuration.

## Exchange

| Step | Request | Success |
|---|---|---|
| 1. Issue | The Phoenix SPA calls `POST /api/extensions/:id/launch-ticket` using its normal authenticated Bearer request. Apply the same current-user and selected-extension view authorization as the frame route, including implicit admin access. The issuer accepts only an enabled ticket registration. | `200 application/json` with exactly `{"ticket":"<opaque value>","action":"/kafka/session"}` for a Kafka example. |
| 2. Navigate | The top-level SPA validates the returned action against that entry, builds a temporary form with a single hidden `ticket` field, and submits it to the named sandboxed iframe. Use HTTPS POST and `application/x-www-form-urlencoded`. Remove the form after submission. | The receiver accepts exactly one body field, requires an exact configured Phoenix `Origin`, and rejects query parameters, missing or opaque origins and alternate content types. Parse the body independently of the URL query. |
| 3. Redeem | The receiver calls `POST /api/internal/extension-launch/v1/redeem`, presenting a dedicated receiver credential as a Bearer header and `{"ticket":"<opaque value>"}` as JSON. Phoenix derives the receiver ID from that credential. | After the database commit, return `200 application/json` with the registered `aud`, the Phoenix user's opaque string `sub`, the single scope `dashboard:read` and `session_ttl_seconds: 300`. |
| 4. Open | The receiver verifies the expected audience, scope and lifetime, creates a fresh local dashboard session, and sets its scoped cookie. | `303 See Other` to the registered dashboard root, with a clean `Location`. Subsequent links and refreshes use the session. |

Issue tickets from 32 cryptographically random bytes, serialized as unpadded base64url. The parent holds the value in memory only for the form submission. Apply `Cache-Control: no-store` to issuance, exchange, redirects and errors, and `Referrer-Policy: no-referrer` to launch responses. Exclude request/response bodies, Authorization and Cookie headers and ticket values from application, proxy, tracing and error logs. For diagnostics record an independent request ID, registration ID, outcome and timing. [Authorization code lifetime and single use, RFC 6749 §4.1.2](https://www.rfc-editor.org/rfc/rfc6749#section-4.1.2) · [303 redirects, RFC 9110 §15.4.4](https://www.rfc-editor.org/rfc/rfc9110#section-15.4.4)

The backchannel returns `401` for invalid receiver credentials and `400` for an invalid, expired, consumed, revoked or misdirected ticket. A backend failure returns `503`. Dashboard receivers may prompt the user to relaunch after any failure, including a lost success response. They never retry a consumed ticket as a new session.

## Issuer trust and replay

Provision a random 32-byte receiver secret per registration, separately from the UI token, programmatic identity keys and probe credentials. Mount it from a Secret at the receiver. Phoenix keeps a digest verifier and credential-to-registration mapping on every issuing replica. The redemption endpoint accepts only this receiver authentication. Omit browser cookies, Phoenix API/MCP identities and CORS access on this service route. During rotation map both verifier versions to the same registration for a bounded overlap, then retire the old one. Restart all participating replicas when changing their mounted keys.

The dedicated ticket table stores the ticket digest, subject, registration ID, destination digest and a 60-second expiry from the database clock. Successful consumption deletes the row in the same transaction. All issuer replicas use the same store. Redemption verifies the authenticated receiver, current registration and the subject's current authorization to view that specific extension, and atomically consumes an unexpired, unused ticket for that receiver in one transaction. Only the transaction that consumes the row may return the grant. A wrong receiver cannot consume it. Prune expired/consumed rows on a bounded schedule. Use the shared access policy introduced by [per-extension grants in #188](https://github.com/fiztoz/uptime-phoenix/issues/188) for both issuance and redemption. A grant on one extension confers no ticket to another. A signed ticket alone would still need shared replay state. This design keeps that state in Phoenix and avoids provisioning access to Phoenix tables in either extension.

Return 401 for failed receiver authentication, a generic 400 for an invalid grant and 503 for store unavailability. A receiver with an invalid or indeterminate redemption creates no session. Display a safe instruction to relaunch from Phoenix. A lost success response requires a fresh launch even when Phoenix committed consumption. Never retry by sending the reusable UI token. Recheck authorization for each new ticket. The proposed five-minute, nonrenewable receiver session bounds the lifetime of previously issued access following revocation.

## Dashboard authority and iframe support

Use a receiver-specific **dashboard-only** cookie with a distinct name and verifier or opaque session store. Set `Secure`, `HttpOnly`, `Path` scoped to the registered base, and a maximum age of 300 seconds. Omit `Domain` for a host-only cookie. The embedded profile uses `SameSite=None; Partitioned`. Bind the session to its extension, subject, scope and expiry. All receiver replicas need consistent verification or a shared session store. Restrict this authority to an explicit allowlist of read-only dashboard views. Kafka threshold writes and both receivers' API, MCP and monitor routes must ignore this cookie as an authentication mechanism. The existing receiver cookies are accepted by programmatic handlers today. [Kafka credential routing](https://github.com/fiztoz/kafka-phoenix-ext/blob/04f30e252634f6c9e0bfe3384917c87178a26edf/internal/http/api_v1.go) · [ECS credential routing](https://github.com/fiztoz/ecs-phoenix-ext/blob/57c6cf3151b75082a03a229a277f9d42c1896511/internal/http/api_v1.go)

Keep the iframe's existing opaque-origin sandbox. An ordinary localhost HTTPS fixture in Chromium 156 tested a parent-submitted form with inert cookie values. Its POST carried the parent Origin. The 303 landing request sent a Lax cookie, but a subsequent link inside the iframe dropped Lax and sent the Secure None and partitioned None variants. A default fetch from the sandbox could not read the response. A successful landing alone is therefore insufficient. Verify the real dashboards' server-rendered navigation, refresh and required assets before choosing supported browsers. Exercise interactive read features used by each dashboard. If they depend on a programmatic endpoint, expose a separately authorized dashboard read view before enabling ticket mode. Keep protected data on authenticated dashboard views. Keep the production CSP and sandbox exclusions in force, including the exclusion of `allow-same-origin`. If a browser or deployment cannot maintain this session, show the relaunch/help path and keep ticket mode disabled there. [Current iframe sandbox](../../web/src/routes/(admin)/extensions/%5Bid%5D/+page.svelte) · [HTML sandbox rules](https://html.spec.whatwg.org/multipage/iframe-embed-object.html#attr-iframe-sandbox) · [Partitioned cookies](https://developer.mozilla.org/en-US/docs/Web/HTTP/Reference/Headers/Set-Cookie#partitioned)

### Verified browser profile

On December 6, 2026, local HTTPS integration with the native Kafka and ECS servers passed in Chromium 156.0.8078.79 and Firefox ESR 153.8.0. Each browser opened both dashboards in the Phoenix SPA's existing sandbox, followed a wallboard link, refreshed it, and returned. The first receiver replica accepted the POST, and the second served the dashboard using the shared dashboard-session key. A third Ingress-mode entry kept its clean redirect. These checks used default browser settings. A privacy configuration that blocks the scoped cookie can require a fresh launch.

## Operator configuration

Use an image built from the ticket-capable receiver together with a ticket-capable Phoenix API and SPA. Kafka and ECS can be upgraded first while each registration remains in its default Ingress mode. A receiver redeems through HTTPS with the system CA pool, including a private CA provided by the operator. The host serving the receiver must preserve the public Host and the parent SPA’s Origin header. The parent SPA uses `strict-origin-when-cross-origin`. Applying a blanket `no-referrer` policy to that page can suppress the POST Origin and prevent launch.

For example, install a dedicated Secret named `kafka-launch` containing keys `receiver` and `session`. Give each key an independent randomly generated 32-byte value encoded as 43 unpadded base64url characters. Neither key belongs in Helm values, the extension catalog, the frontend environment or HTTP logs. Configure the existing trusted proxy setting with the actual source CIDRs of your TLS terminator.

```yaml
config:
  publicUrl: https://phoenix.example.com
  env:
    - name: TRUSTED_PROXY_CIDRS
      value: "10.24.2.0/24" # replace with the TLS proxy's actual CIDR
extensions:
  - id: kafka
    title: Kafka
    path: /kafka
    image: registry.example.com/kafka-phoenix-ext@sha256:<compatible-image-digest>
    launchMode: ticket-v1
    launchTicket:
      secretName: kafka-launch
      currentKey: receiver
      sessionKey: session
```

Retain the extension's existing database, upstream and Ingress configuration. Under split deployment the API pods need the receiver-verifier files. The worker needs neither launch keys nor a ticket configuration. Each extension pod receives only its own current backchannel key and dashboard-session key. By default the redemption URL is `config.publicUrl` plus `/api/internal/extension-launch/v1/redeem`. Set `launchTicket.redeemUrl` for a separately routed private HTTPS origin with the same endpoint path. Make that endpoint reachable from the receiver, and allow its TLS port in any egress policy.

Outside Helm, set `PHOENIX_EXTENSIONS` to the registration JSON and set `PUBLIC_URL` to the public HTTPS origin. Mount `<extension-id>/current` under `PHOENIX_EXTENSION_LAUNCH_SECRET_DIR` (default `/var/run/phoenix/extension-launch`). To rotate a receiver key without downtime, first stage the new key as the additional verifier (`launchTicket.previousKey`, mounted as `<extension-id>/previous`) while both sides continue using the old current key. Restart all hub replicas and confirm they accept both keys. Then switch `currentKey` to the new key and keep the old key in `previousKey`. Roll receivers and hubs, confirm the new key is in use everywhere, then remove the retiring key and restart the hubs. Rotating the receiver's independent dashboard-session key invalidates existing dashboard sessions on replicas using the new key.

Each receiver uses `BASE_PATH` and the following settings.

| Setting | Value |
|---|---|
| `PHOENIX_LAUNCH_MODE` | `ticket-v1` |
| `PHOENIX_LAUNCH_EXTENSION_ID` | Exact registered ID |
| `PHOENIX_LAUNCH_ORIGIN` | Public HTTPS Phoenix origin |
| `PHOENIX_LAUNCH_REDEEM_URL` | Fixed HTTPS redemption URL |
| `PHOENIX_LAUNCH_SECRET_FILE` | Mounted current receiver key |
| `PHOENIX_LAUNCH_SESSION_KEY_FILE` | Mounted receiver-local signing key, shared by replicas |

Enable one registration after all hub, SPA and receiver replicas support the contract. Old SPA clients using the frame route get a relaunch instruction. A failed ticket exchange stays closed. To roll back, configure independent Ingress authentication for the direct dashboard and explicitly select `ingress` on both sides. Changing a registration's destination requires rolling all hub replicas consistently. Disabling an account or grant prevents further issuance and redemption. A dashboard session already created at a receiver expires within five minutes.

## Staging verification — 2026-12-06

For [#332](https://github.com/fiztoz/uptime-phoenix/issues/332), the Helm chart and SPA from Phoenix [`a7cb6b2`](https://github.com/fiztoz/uptime-phoenix/commit/a7cb6b23c240b2ff588f8a7d4cc0de052b620f33) were tested with Kafka [`8c82a51`](https://github.com/fiztoz/kafka-phoenix-ext/commit/8c82a518da5d73859fe282db3b08134379d7110f) and ECS [`7e719f2`](https://github.com/fiztoz/ecs-phoenix-ext/commit/7e719f27e1c56d1bed96b4dd909b6ee2d56bbc21). The fixture was a single K3s node on disposable EC2, with two ready pods per receiver, a private HTTPS origin and an independent ingress credential. The browsers and receivers trusted the test CA. No production credentials, Kafka brokers, or ECS storage endpoints were used.

| Helm registration state | Chromium and Firefox result |
| --- | --- |
| Both `ingress` | Both dashboards opened through their credential-free frame redirects; neither requested a ticket. |
| Kafka `ticket-v1`, ECS `ingress` | Kafka completed the ticket exchange; ECS continued using ingress. |
| Both `ticket-v1` | Both dashboards completed the POST/303 flow with clean URLs. Issuance and exchange responses were `no-store`. Each receiver set a path-scoped, `Secure`, `HttpOnly`, `SameSite=None`, partitioned cookie with `Max-Age=300`. |
| Both rolled back to `ingress` | Fresh browser profiles could launch both dashboards using independent ingress authentication, without requesting tickets. |

Two checks distinguish a working rollout from a misleading pass:

- **Cross-pod session:** route the exchange and dashboard requests to known receiver pods and compare the upstream peers on the first dashboard GET and the iframe reload. Both GETs rendered the dashboard on different pods; the reload did not issue a replacement dashboard cookie. Two replicas alone do not prove this.
- **Read-only authority:** confirm at the ingress that the dashboard cookie is **present** (record only a boolean), then navigate the iframe to the receiver's `/api/v1/whoami`. Both receivers returned `401` with the cookie present. A `401` without the cookie would only test anonymous access.

A separate HTTPS check verified that unauthenticated issuance returned `401`. A fresh Kafka ticket submitted to ECS returned `400` without a cookie or redirect; Kafka then accepted it exactly once. A second submission and a separate unredeemed ECS ticket held past 60 seconds both returned `400` without creating a session.

The EC2 instance was terminated after rollback. Its encrypted root disk, network interface, temporary security group and public address were released. This verified the browser handoff and rollback across **pods**, not multi-node failover, upstream telemetry, or a production rollout. The reusable-credential fix remains attributed to **v0.6.10**; this rehearsal did not tag a release.
