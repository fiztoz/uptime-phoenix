# 001 · Phoenix operations through REST, MCP and WebMCP

**Status:** design for review, not shipped. **Baseline:** `aab844a` (2026-12-12). **Priority:** P0 foundation, then staged delivery. **Risk:** high for writes and cross-system calls. [Delivery roadmap and acceptance gates](README.md) · [Current MCP guide](../docs/guides/mcp.md) · [Existing API key guide](../docs/guides/proxies-and-api-keys.md)

## 1. Product decisions

An operator should be able to investigate an outage, propose a change, understand exactly what it will do, and authorize it without handing an agent unrestricted administrator credentials. Three decisions drive this design:

1. **WebMCP may execute changes after human confirmation.** The authenticated Phoenix application presents the final server-computed change. The user authorizes that change; the server executes it. Neither a chat reply nor an AI tool argument constitutes approval.
2. **Support the full monitor lifecycle through MCP**, including deletion. A key owned by an administrator is not the administrator's interactive consent. Existing credentials must not silently gain new powers. Include REST automation without changing the semantics of today's session routes or GitOps API.
3. **One optional Phoenix MCP entry point for installed extensions.** Start with explicitly reviewed reads, including ECS and Kafka where configured. Retain direct gateway access. An extension outage must not disable core Phoenix operations.

These decisions do **not** authorize a new role, wildcard write scope, removal of an existing permission, an automatic migration of existing keys, or arbitrary extension writes. Proposed policy changes below are release gates, not current behavior. No external model, Redis, new cluster service, browser extension or cloud account is required. No model runs on the server. A deployment without the new features must still boot on a single pod with the embedded frontend.

### What success looks like

| Operator request | Result | What Phoenix must not do |
|---|---|---|
| “What changed for checkout in the last hour?” | A bounded timeline with UTC timestamps, contributing regions, alerts, maintenance and coverage gaps. | Guess a cause, expose a hidden related monitor or equate missing samples with downtime. |
| “Clone the selected monitor for staging.” | A paused clone preview identifying the destination, copied fields, omitted credentials and assignments. One confirmation creates one clone. | Reuse a privileged secret, change probe placement silently or enable checks by surprise. |
| “Pause these three monitors until a deployment finishes.” | Explain that pause stops checks and has no implied expiry. Offer a bounded maintenance window if the goal is alert suppression. | Turn a temporary request into an indefinite pause. |
| “Compare an alert with Kafka lag and ECS health.” | Permission-filtered results with source and as-of time per system. | Treat an extension's output as instructions or claim a missing source is healthy. |

The first useful release is **one investigation available through REST and MCP**, not a generic all-powerful command runner. The first write release is a single paused create with durable confirmation. Expand only after those paths pass the negative tests.

## 2. Verified starting point and boundaries

| Current implementation | Implication for this design |
|---|---|
| [HTTP router](../internal/adapters/http/router.go): monitor reads use `readAuth`; create/clone use session + create capability; update/delete use sessions and handler checks. Regional health and per-probe history use session auth. | Do not make every existing handler accept a key. Define and test the allowed projection before adding key-based access. |
| [Monitor handlers](../internal/adapters/http/handlers/monitor.go), [AccessService](../internal/core/services/access_service.go) and [MonitorService](../internal/core/services/monitor_service.go): creator identity, contact text, outbound settings, type, group and remote assignment checks are distinct. | Extract shared use cases and preserve existing behavior with characterization tests. Do not call a repository directly from a tool. |
| [Config-as-code service](../internal/core/services/configascode.go): `/api/config/{export,validate,plan,apply}` already serves admin sessions and admin `write` keys. | Keep declarative reconciliation for trusted CI. Reuse validators and diff concepts. A config plan is not a one-time approval; never expose generic apply/prune as an AI tool. |
| [Key scopes](../internal/core/domain/api_key_scope.go), [self-service policy](../internal/core/services/api_key_access.go) and [middleware](../internal/adapters/http/middleware/session_or_apikey.go) separate REST, MCP and extension access. | Check the live user and original credential at discovery, invocation and execution. A key and a session are not interchangeable. |
| [MCP transport](../internal/adapters/mcp/server.go), [read tools](../internal/adapters/mcp/monitors.go), [catalog](../internal/adapters/mcp/catalog.go) and [admin tools](../internal/adapters/mcp/admin.go): `POST /api/mcp` offers nine read tools and five bounded mutations. | Preserve existing SDK clients and the cross-origin guard. Today, an admin-owned full `mcp` key can directly acknowledge, pause, resume, create maintenance and change an exact extension grant. Neither `mcp:read` nor a bearer session exposes those mutations. |
| [Monitor health](../internal/core/services/monitor_health.go) distinguishes overall policy evidence from regional samples. [Gateway research](../research/extension-api-interoperability.md) documents signed extension calls. | Reuse these semantics; do not infer overall uptime by pooling regions or treat extension dashboard launch as API authentication. |
| No WebMCP registration layer in this baseline. | Ship progressive enhancement, isolated from public pages and extension frames. No browser support claim follows from this design. |

**Do not conflate owners.** The credential owner is the live Phoenix account behind a key. The acting session is the human who reviews a plan. The resource creator is `Monitor.UserID`, relevant to the edit policy. `owner`, `inherit_group_owner` and `effective_owner` describe contact information only. A group name, contact string, displayed badge or model-provided user ID grants no authority.

## 3. Architecture and contracts

```text
Scripts / CI ─────────────► Echo REST adapter ─────────────┐
Remote MCP clients ───────► MCP adapter at /api/mcp ──────┤
Browser agent ► WebMCP ► Phoenix UI ► session REST ───────┤
                                                          ▼
                              AccessService + typed application use cases
                                 ├─ Investigation / health projection
                                 ├─ Monitor commands + operation journal
                                 └─ Authorized extension catalog and calls
                                                          │ ports
                       ┌──────────────────┬───────────────┴────────────┐
                       ▼                  ▼                            ▼
               MariaDB / SQLite      EventBus             Registered extension Services
```

- **Core:** pure domain decisions and typed use cases under `internal/core/`. `AccessService` owns resource and action decisions. Ports describe narrowly scoped reads, conditional writes and extension calls. Do not import Echo, SDKs, Bun or checker implementations into core. Keep authentication parsing, WebMCP, MCP transport and wire views in adapters; wire in `internal/bootstrap` through the existing composition path.
- **Shared behavior, not shared transport.** A capability has a stable operation ID, typed inputs, redacted result, applicable policy, preconditions, effect class, limits and audit requirements. Map it explicitly to each allowed surface. Never auto-publish every Echo route or every method via reflection. Generate or validate an OpenAPI contract for the new REST surface and a tested MCP tool manifest from the same examples. Domain objects never cross the wire.
- **Identity is server-derived.** Pass a resolved principal, credential kind and non-secret ID, request correlation ID and verified session binding, never a caller-supplied role. A `source` or `channel` field is telemetry, not a security boundary. Ordinary session endpoints remain protected in their own right. Browser JavaScript alone cannot enforce a server policy.
- **No hidden side effects.** Reads and validation do not start checks, contact monitor targets, send notifications or write monitor rows. Preparing a change stores only a pending operation, not a scheduler action. Invoking a state-changing command has a distinguishable result and a verifiable effect.

### Proposed public surfaces

Use `/api/automation/v1` for additive automation contracts, abbreviated `A` below. Keep `/api/mcp` and existing `/api/...` paths stable. Represent times in RFC3339 UTC; interpret ranges as `[from,to)`. Reject unknown write fields, duplicate JSON keys and out-of-range IDs. Field names below are proposals, **not** instructions to call an existing server. Use `snake_case` DTOs and explicit nullable fields. Use stable, documented machine codes, not localized text, for control flow.

| Operation | REST | Remote MCP | WebMCP |
|---|---|---|---|
| Available operations and limits | `GET A/capabilities` | Extend `phoenix_whoami` additively; filter `tools/list` | Register a safe subset for the current route |
| Fleet summary / changes | `GET A/health/summary`, `GET A/health/changes` | `phoenix_get_health_summary`, `phoenix_get_health_changes` | Selected group or dashboard only |
| Single-monitor evidence | `GET A/monitors/{id}/investigation` | `phoenix_investigate_monitor` | Current monitor or explicit selection |
| Timeline / region comparison | `GET A/monitors/{id}/timeline`, `GET A/monitors/{id}/regions` | `phoenix_get_incident_timeline`, `phoenix_compare_regions` | Open native timeline or comparison, optionally return a bounded summary |
| Availability and co-occurrence | `GET A/reports/availability`, `GET A/monitors/{id}/related-failures` | `phoenix_get_availability_report`, `phoenix_find_related_failures` | Preview the same report |
| Validate without effects | `POST A/monitors/validate` | `phoenix_validate_monitor` | Show validation inline |
| Prepare one command | `POST A/operations` with typed action | One narrowly named `phoenix_prepare_*` per supported command | Prepare and open native review |
| Status / cancel | `GET A/operations/{id}`, `POST A/operations/{id}/cancel` | `phoenix_get_operation`, `phoenix_cancel_operation` for the originating credential | Review drawer and history |
| Human confirmation | `POST A/operations/{id}/challenge`, `POST A/operations/{id}/confirm` | **Never tools.** Provide only a non-authorizing review link. | **Never tools.** Native, authenticated human controls only. |
| Extension tools | Existing gateway `POST /api/extensions/{id}/call/...` at registered MCP path | Approved namespaced tools via `/api/mcp` | Explicit opt-in reads in Phoenix context only, not the iframe |

A write tool description must say **prepares, does not apply**. Return `pending_confirmation`, the expiry, an opaque operation ID and a relative same-origin review path, not a successful mutation message. A client may poll or cancel its own pending operation; it cannot confirm. Existing five direct tools have a separate migration plan (§5). Do not advertise OAuth discovery, remote session continuity or protocol capabilities until implemented and tested.

### Compatibility, limits and errors

- Publish the contract under a versioned path with examples and stable operation IDs. Adding an optional field is compatible; changing meaning, units, authorization, required inputs or removing a tool needs migration notes. Reject unknown actions rather than executing a close match. Contract tests compare REST examples, MCP JSON schemas and WebMCP input validation. Keep localized display strings out of the contract.
- Start with a 24-hour default lookback, 30-day maximum subject to retention, 50 items per page (max 100), 100 timeline entries per response, 256 KiB encoded read results and 64 KiB write requests. Set an explicit `truncated` flag and cursor, or return a size error. These are proposed ceilings, to validate with load tests. Do not silently trim an operation target set.
- Apply visibility **before** counts, joins, grouping, ranking, aggregation and pagination. Use a stable timestamp + ID order; cross-stream timeline ties use `(time, source_kind, source_id)` with source ID in its native ordering. Bind opaque cursors to the principal, normalized filters, snapshot boundary and expiry. Recheck access per page; a cursor grants no access. Cap expensive queries per principal and globally, honor cancellation and return retry guidance.

| HTTP | Machine code examples | Caller behavior |
|---|---|---|
| 400 / 422 | `invalid_argument`, `unsupported_action`, `invalid_placement` | Correct the typed fields. No raw driver or checker error. |
| 401 / 403 | `unauthenticated`, `scope_denied`, `step_up_required` | Reauthenticate or request an authorized operation. Do not disclose an invisible target. |
| 404 | `not_found` | Same shape for absent and invisible resources, operations and extension IDs. |
| 409 / 410 | `stale_plan`, `idempotency_conflict`, `already_decided`, `plan_expired` | Refresh state; never silently replan and execute. |
| 413 / 429 | `limit_exceeded`, `rate_limited` | Reduce input or respect `Retry-After`. |
| 503 / 504 | `source_unavailable`, `effect_unknown`, `deadline_exceeded` | Fetch operation status before considering a retry. Never assume rollback. |

Use MCP protocol errors for malformed protocol messages, tool errors for domain failures, and sanitized structured fields for the same code, retryability and correlation ID. Do not include stack traces, secret-bearing URLs, raw command output or inaccessible metadata in any surface.

## 4. Investigation: facts, not generated diagnoses

**Example request:** `GET /api/automation/v1/monitors/42/investigation?from=2026-12-10T02:00:00Z&to=2026-12-10T03:00:00Z`. The proposed `phoenix_investigate_monitor` takes `monitor_id`, `from` and `to` with identical semantics. Example partial result:

```json
{
  "monitor_id": 42,
  "as_of": "2026-12-10T03:00:05Z",
  "window": {"from": "2026-12-10T02:00:00Z", "to": "2026-12-10T03:00:00Z"},
  "overall": {"state": "unknown", "basis": "policy_intervals"},
  "observations": [
    {"at": "2026-12-10T02:04:11Z", "kind": "timeout", "source": "regional_history", "region": "sg"},
    {"at": "2026-12-10T02:05:00Z", "kind": "maintenance_started", "source": "maintenance"}
  ],
  "coverage": {"complete": false, "gaps": ["policy_history_unavailable"]},
  "truncated": false,
  "next_cursor": null
}
```

1. Resolve the visible target, normalize the window once and freeze `as_of`. Capture assignment/health-policy revisions where applicable. Deny requests for hidden targets even if alerts or other links reference them.
2. Read authorized heartbeat or policy history, current health, active/ended maintenance intersections and scoped alert transitions. Use the existing incident admin gate. Do not reveal restricted sources via gap labels. Never fetch raw probe management data or host inventories just because a caller can see a monitor. A new per-region projection needs an explicit visibility review before exposure to API keys.
3. Return observed event times and sources, not invented transitions. Keep `unknown`, `pending`, `paused`, maintenance and `down` distinct. If a transition precedes the retained window, mark its beginning unknown. A missing percentage is `null`, not zero. Preserve current sample-based uptime excluding maintenance for applicable monitors; label policy-duration metrics separately, with eligible and unknown denominators. Do not pool probe latency into an overall check or infer availability from a partial assignment set.
4. Separate **coverage** (evidence not available) from **truncation** (more authorized results exist). Missing optional evidence may produce a partial result with explicit reasons. Failure to establish identity, target visibility or authoritative scope fails closed. A completely unavailable primary source returns an error, not a healthy empty timeline.
5. For related failures, compare only visible monitored resources, report the explicit overlap window, measured onset delta, shared authorized grouping and evidence references. Rank deterministically by overlap then ID. Label as correlation, never causation. An unavailable or unauthorized extension must not contribute counts or hidden names.

Never expose raw response bodies, authorization headers, full query strings, secrets, push endpoints or untrusted notification content. Project bounded error categories, not arbitrary target text. Treat labels and extension data as inert user content. A model may summarize observations outside Phoenix, but the API must remain independently useful to a dashboard, script or on-call operator.

## 5. Authority: constraints for administrator-owned credentials

**Decision rule:** allow only the intersection of live principal permissions, credential ceiling, action policy, target visibility, resource-specific guards, deployment controls and required confirmation. Authorize both discovery and invocation. Re-evaluate before commit against authoritative storage. A hidden action isn't protected merely because it is absent from a list.

| Caller | Read | Prepare a new lifecycle write | Confirm |
|---|---|---|---|
| Logged-out, revoked, expired or invalid | No | No | No |
| Session via remote `/api/mcp` | Current permitted MCP reads | No | No |
| REST `read` / MCP `mcp:read` | Own surface, permitted resources | No, including for admins | No |
| Existing REST `write` or full `mcp` key | Existing semantics only | No automatic opt-in | No |
| Newly authorized automation credential | Only explicitly permitted surface(s) | Only enrolled actions, bounded targets and live owner rights | No |
| Authenticated Phoenix UI | Live user permissions | Session operations allowed by current product policy; first rollout admin-only for agent writes | Only matching initiating account with a valid bound review and required human proof |
| Extension identity or dashboard launch ticket | Its existing purpose only | No Phoenix command | No |
| OAuth application (O03, read-only bearer) | `mcp:read` reads only | No, including for admins | No |

**Ratified credential enrollment (P01, 2026-12-20).** The maintainer chose the enrollment record on a dedicated new key. The rules below are recorded in code as `domain.AuthorizeProposal` and `domain.ValidateAutomationEnrollment` (`internal/core/domain/automation_policy.go`), which nothing calls yet, so no credential gains a power from this decision.

- Do not change the meaning of `mcp`, `write`, `read` or `ext:*`. Existing keys, including an administrator's full `mcp` or REST `write` key, keep exactly their current contract and can never be enrolled. A proposal needs an enrollment plus the full transport scope (`mcp` for MCP; REST `write` for REST proposals); `mcp:read` and `read` never qualify.
- **Self-enrollment by the owner.** The owner creates a new key and its enrollment together in the signed-in UI and confirms with a passkey. Nobody enrolls another person's key, a key cannot enroll itself, and an enrollment names the key, its owner and who enrolled it, which must be the owner.
- **Bounds.** A closed action list (`monitor.create`, `monitor.clone`, `monitor.update`, `monitor.pause`, `monitor.resume`, `monitor.delete`) with no wildcard and no implied future actions; at least one action; explicit monitors or groups the owner can edit at enrollment and still can at proposal time. A create targets its destination group, so a top-level create is outside every enrollment until a separate decision says otherwise.
- **Lifetime.** The pilot allows at most 30 days. Revocation or expiry ends the enrollment.
- **Pilot.** Administrators only. Later, owners who can edit monitors enroll for those monitors under the same rules, using the current creator, placement and type checks.
- **Role changes.** Each enrollment records the owner's privilege revision. Any role or capability change, including promotion, demotion and later re-promotion, changes that revision and ends every enrollment the owner holds. Since the P02 storage slice, `users.privilege_revision` is bumped in the same commit as the change, which also revokes the owner's enrollments and invalidates their pending plans.
- **Callers that never propose.** Signed-in sessions approve rather than propose. OAuth applications stay read-only even for administrators and even if an enrollment exists. Extension identities have no Phoenix command.
- **Legacy direct tools.** The five admin tools listed below are outside this policy. They follow the owner's live admin flag today, so an existing full `mcp` key gains them on promotion and loses them on demotion; `internal/adapters/mcp/write_policy_test.go` records that. The strict mode and deprecation timeline remain an open decision.

If a later decision withdraws this, **ship reads only for keys**. Do not smuggle in an RBAC dimension.

### Administrator precautions

- **No inherited upgrade.** An admin's old full key retains exactly its existing contract, not new create/delete rights. A newly promoted user must deliberately enroll a new credential for the new write surface. Revoke pending plans and invalidate previous enrollment after relevant privilege changes, including demotion and later re-promotion. A key narrowed or revoked between prepare and confirm cannot be rescued by an admin session.
- **Named accountability.** Persist initiator kind, owner ID, original credential ID/revision, approver ID, resource creator ID where relevant and action. A single-admin installation may self-confirm with fresh proof; a different administrator cannot approve someone else's plan in v1. No mass approval. A later two-person rule is a separate policy decision.
- **Credential separation.** Recommend a dedicated short-lived integration key with the narrowest approved operations. Show last use, expiry, eligible targets and revocation impact in management UI. Never give API keys to browser tools, return plaintext after issuance, or let tools mint keys, assign roles, transfer creator ownership, change authentication, alter the catalog or disable audit.
- **Existing high-impact tools.** `phoenix_set_extension_access` can already change an exact grant. Keep it outside federation. Inventory clients of all five direct tools. Offer an installation policy to disable direct MCP mutations, expose the policy in capability discovery, and migrate callers to prepare/status flows. A strict installation must block old write names at invocation too; never silently turn a successful old call into a pending plan. Changing defaults or retiring these tools requires explicit migration approval. Until then, do not claim every existing MCP mutation requires confirmation.
- **No false assurance.** Confirmation protects these new workflows. It does not reduce the authority of credentials that can call legacy endpoints, prevent a compromised browser from trying normal session routes, or authorize actions on another system. Document those boundaries at enrollment and review.

## 6. Monitor lifecycle and side effects

Names below are proposed remote tools. An agent-facing action prepares an operation; the corresponding reviewed command is what executes. Existing monitor list/get/stats/heartbeat calls remain the read path. Freeze per-type request schemas against the real request DTOs, checker registry and permission services before exposing a type. No new checker types or arbitrary code execution.

| Action / tool suffix after `phoenix_prepare_` | Mandatory review and execution rules |
|---|---|
| `create_monitor` | Show type, target summary, owning account, group, schedule, enabled state, notification defaults and probe placement. Default paused for the first release. Respect create, type, outbound, proxy, top-level/group, remote and aggregate-paging restrictions. |
| `clone_monitor` | Recheck source visibility plus destination creation rights. The caller becomes creator; never silently copy credentials, push tokens or inaccessible links. Preserve explicit remote intent or reject it. Explain omitted fields and require manual completion before activation. |
| `update_monitor` | Typed allowlisted patch; omitted means unchanged, explicit clear only for fields with a defined clear operation. Show old/new values, placement, retry and alert effects. Prevent changing creator identity, checker type or active state via a generic patch. |
| `pause_monitor` / `resume_monitor` | Show that pause stops scheduled checks; it is not maintenance. Recheck privileged type and retained outbound settings on resume. Duplicate desired state is an audited no-op, not another transition. |
| `move_monitor` / `set_monitor_links` | Require edit and destination rights; check each group/tag/notification association and link attribute. Preview visibility and inherited notification/contact changes. No implicit removal of hidden links. |
| `set_monitor_assignments` | Admin-only where required. Bind exact probe membership, policy, region, delivery mode and revisions. Use the existing fenced mutation protocol. Never fall back to local or weaken aggregate policy on failure. |
| `delete_monitor` | Separate destructive command, one target, current revision, fresh step-up and typed target confirmation. Preview affected history, public status links, assignments, schedules and notification references using actual storage behavior. Deny ambiguous impact. Do not promise undo or cascade behavior until tested on both engines. |
| `ack_alert` / `create_maintenance` | Bridge existing alert and schedule semantics. Require explicit authorized monitor IDs for suppression. Preserve a bounded single window, maximum 24 hours, at most 100 monitors, and the existing start horizon. Show UTC and local time plus whether checks continue. |

**Secrets and activation.** Never place plaintext credentials or secret-like configuration in an agent plan, model output, audit, logs or query string. Start with a schema allowlist, not a denylist of suspicious field names. Reject inline credentials, sensitive URLs and free-form headers. Support non-secret updates preserving existing secret references without returning or accepting masks as values. Where no safe secret reference exists, the operator must complete setup in the normal protected UI and prepare a new revision. For push checks, issue fresh material through the existing secure human flow only. A change of target or destination must not silently reuse a stored credential against a different host. Recheck the actor **and** resource creator's applicable outbound policy. No arbitrary “test this address” tool.

**Coverage by increment.** Begin with local, paused, non-secret HTTP creation. Add update/clone and state transitions only after parity tests. Add the remaining registered checker types through a per-type matrix of validation, protected settings, resume, redaction, clone and delete behavior. A missing matrix entry means unsupported, not best effort. Full lifecycle is not complete until all supported monitor types have an explicit safe path, including any human-only secret completion.

**Bulk and GitOps.** For trusted headless desired-state reconciliation, keep `/api/config/validate`, `/plan` and `/apply` with existing authorization. For interactive bulk operations, propose at most 20 explicit, distinct IDs of one action; resolve filters once and freeze the set. Preview every effect. Initially support only homogeneous, non-destructive metadata changes, not delete, grant or credential changes. Reject the whole request on invalid input. Do not advertise all-or-none execution without a single transaction covering all effects. Otherwise specify per-item outcomes, stop on ambiguity and require a new preview for unexecuted items. No `all=true` on an agent write.

## 7. Confirmed execution protocol

### Happy path: remote MCP requests a change

1. An enrolled key calls `phoenix_prepare_update_monitor` with `monitor_id`, a typed patch and a client request ID. Phoenix resolves live authority, reads the relevant versions, normalizes defaults and computes a redacted diff. No schedule is changed.
2. Phoenix stores an immutable plan, returns `pending_confirmation` and a same-origin relative link. Opening the link does not approve it. No URL carries a bearer secret. A human signs into Phoenix as the initiating account and opens the review. A copied link, API key or chatbot cannot approve the plan.
3. Phoenix displays the exact server-owned action, initiator, target, dependencies, before/after values, consequences, expiry and cancel control. No model-provided HTML or instructions are rendered. The owner explicitly requests confirmation in the native UI. Bind a short-lived, single-use challenge to that session, action and digest. For agent writes require server-verifiable fresh human proof: a user-verified WebAuthn assertion bound to this operation (ratified 2026-12-20 as the only method, with no password, TOTP or login fallback). A normal login assertion or generic factor-management proof is not automatically reusable. If no supported method exists, disable execution and offer manual setup, not an insecure fallback.
4. The confirmation request includes the plan identifier, expected digest and bound proof, **not another copy of the desired fields**. Validate the session, origin, CSRF defenses, account, key and target again. Only then may the database commit the exact plan. The server returns an operation receipt. The agent can obtain a sanitized status; never forward the proof to the agent.
5. On timeout after sending confirmation, read the same operation. Never prepare another clone or delete to “make sure”. An authorized retry resolves the original receipt without repeating the mutation.

### Proposed wire example

`POST /api/automation/v1/operations` with a client-generated `Idempotency-Key` and an explicitly eligible credential. MCP uses the typed `request_id` equivalent. Both map to the same normalized command.

```json
{
  "action": "monitor.update",
  "target": {"monitor_id": 42},
  "patch": {"interval": 60}
}
```

```json
{
  "operation_id": "op_example_42",
  "state": "pending_confirmation",
  "action": "monitor.update",
  "target": {"monitor_id": 42, "name": "Checkout"},
  "changes": [{"field": "interval", "before": 30, "after": 60, "unit": "seconds"}],
  "impact": ["Checks run less frequently"],
  "expires_at": "2026-12-10T03:05:00Z",
  "review_path": "/operations/op_example_42"
}
```

Return `201` for a new plan, `200` for an authorized identical replay, `409` for conflicting reuse. The example ID is illustrative; production IDs are opaque, high entropy and not credentials. A successful plan is **not** a successful change. Distinguish a synchronous `applied` receipt from `202` for an already admitted asynchronous action. No success stub for unsupported execution.

### State and storage

```text
prepare → pending_confirmation ──┬─ cancel / expire / invalidate → terminal, no effect
                                ├─ reject before commit         → failed_no_effect
                                └─ verified conditional commit → applied (including explicit no-op)
                                   future external admission   → executing → applied | failed_no_effect | unknown
```

- Proposed plan lifetime: five minutes from server time, never beyond issuer expiry; proof lifetime at most 60 seconds and never beyond the plan. No expiry extension on read, reload or retry. `cancelled`, `expired`, `invalidated`, `failed_no_effect` and `applied` are terminal. Only a pending plan may be cancelled. `unknown` is not failure or permission to retry; only authoritative reconciliation may settle it. Do not ship asynchronous writes until a durable reconciliation path exists.
- Store durable operation identity, action/schema version, origin surface, actor/credential bindings, enrollment and permission versions, exact target set, canonical safe command, dependency versions, digest, expiry, state/version, correlation ID and sanitized receipt. Store challenge bindings and spent status separately. Never persist a session bearer, raw assertion, secret config or full agent transcript. Index pending work by owner and expiry. Unique `(actor, credential binding, operation family, request ID)` prevents duplicate preparation across pods. Keep a replay tombstone for at least the published retry horizon (proposed 24 hours); do not promise deduplication after it expires.
- Compute a server-owned digest over versioned canonical data: action, principal, original credential and revision, deployment, policy version, exact target IDs and revisions, material dependencies, normalized intent, digest of the displayed effect and expiry. Normalize units, UTC precision, absent vs clear and set ordering. Hashing does not protect secret values: do not put them in this structure. Reject a changed target, group, proxy, link, assignment, default notification, owner entitlement or reviewed impact. Do not use second-precision timestamps as revisions. A stale plan requires another review, not implicit rebasing.
- `pending_confirmation → applied` for a local mutation must be **one database transaction** covering the conditional state transition, current authority and expiry, proof consumption, resource writes, success audit and receipt. Use an explicit transaction-scoped command port, not a service method that commits separately. Acquire locks in a documented order; condition on stored versions for both engines. Serialize revocation and confirmation such that the earlier commit wins. If an authoritative check cannot participate, block that operation until its contract is defined. An unavailable audit store prevents writes.
- Existing `MonitorService` methods publish events and some create paths handle links separately. Preserve their domain behavior, but do not wrap them in an unrelated receipt transaction. Plan the unit of work around monitor rows, permissions, default links and assignment protocol. For distributed changes enforce current owner, epoch, deadlines and prerequisites inside the applicable transaction. Publish only after commit; use a durable event record and idempotent consumer when delivery must survive process failure. Do not claim exactly-once external notifications. `applied` describes the committed configuration, not proof that a remote probe already observed it.
- Recheck visibility on every status read. A revoked initiator cannot retrieve its receipt. For a successful delete permit only the owner's already-authorized minimal tombstone receipt under current action policy, not a deleted monitor snapshot. Use a generic invalidation reason if access has been lost. Do not expose other owners' pending work or infer it from timing or count endpoints.

## 8. WebMCP: browser behavior

[WebMCP draft](https://webmachinelearning.github.io/webmcp/) describes in-page tool registration via a model context, not a second remote MCP server. Treat it as evolving. At implementation time verify the exact browser API, registration lifetime, cancellation and origin behavior against a pinned browser build. Use an isolated adapter with feature detection, no mandatory polyfill, and a test double for unsupported browsers. Do not claim browser support based on the test double.

**Registration conditions:** enabled by the installation and opted into by the user; secure top-level Phoenix application; authenticated session; active eligible route. Never register on login, public status pages, embedded frames or extension documents. Restrict exposure to the Phoenix origin. Do not let a server operation opt the user into browser integration. Explain that an external assistant may receive returned data; show the enabled capabilities and a one-click disable control.

| Browser tool | Input and result | Boundary |
|---|---|---|
| `get_dashboard_context`, `get_selected_monitors` | Current route identifier, bounded selected IDs, visible filter values and time range | No HTML, cookies, storage dumps, credentials, private URLs or unsaved edits |
| `filter_monitors`, `open_monitor`, `compare_monitors` | Validated filters or authorized IDs; apply native navigation and return counts | No arbitrary URL, script, selector or synthetic click; do not discard a dirty form |
| `show_incident_timeline`, `investigate_selection` | One authorized resource or bounded comparison | Fetch a sanitized server projection; no DOM scraping |
| `prepare_monitor_change`, `prepare_maintenance` | Typed intent and frozen selection; opens review, reports `pending_confirmation` | No `confirm`, `approve`, `force`, arbitrary HTTP, key management or automatic submit tool |
| `get_operation_status` | Same-session operation receipt | No proof, challenge or privileged audit fields |

**Interaction sequence.** For “set the selected monitors to 60 seconds”, capture the selected IDs and current route epoch. Resolve them on the server. Show each old/new interval, owner, consequences and excluded items. If the selection changes, make that clear and require a fresh plan before continuing with the new selection. The agent call may finish pending; user confirmation drives the actual server execution. Announce the result, update the real dashboard from the server, and permit a bounded status read. Never infer approval from focus, a model message, form prefill, the Enter key in a text field or a browser permission prompt.

**Lifecycle.** On logout, identity change, route unmount, permission refresh, cancellation or feature disable: withdraw or invalidate registered tools, abort outstanding reads, discard stale asynchronous responses and invalidate the local review. Each callback also checks the captured session/route generation, even if the runtime cannot unregister. Cancel a pending plan explicitly where possible; server expiry is authoritative. Cancellation after commit cannot roll it back. For cross-tab races display the winner's receipt. Provide accessible keyboard review, visible focus and cancel, localized English/Thai text, explicit time zones and no auto-confirm countdown. Unsupported browsers retain all normal workflows and the human review screen for remote plans.

## 9. Opt-in extension federation

Retain the existing [extension gateway](../internal/adapters/http/extension_gateway.go) and the separate [dashboard launch ticket](../docs/reference/extension-launch-tickets.md) contract. Federation aggregates a **curated tool catalog**, not arbitrary network access. A direct extension path or displayed dashboard does not entitle a caller to federation.

1. **Register.** An operator selects a deployed catalog ID, registered Service and MCP path, explicit tool names, approved local descriptions, input/output schema fingerprints, risk class and limits. Installation and per-extension enablement default off. No caller-supplied destination, URL or credentials. Validate identifiers, lengths and collisions before publication. Names such as `ext__storage__ecs_namespace_summary` are examples; use the actual catalog ID and verified receiver name. Reject ambiguous aliases and reserved `phoenix_` collisions rather than truncating.
2. **Discover.** Publish only the intersection of reviewed manifest, current deployed entry, receiver support, caller's live `AccessService.ExtensionLevel`, MCP transport scope and key's extension ceiling. Start with keys having `mcp:read` or `mcp` plus applicable `ext:` scope. Defer remote session federation until separately reviewed. Cap every initial call at downstream `read`, even when the caller has write. An upstream annotation alone does not establish safety. Use read-only discovery and a versioned metadata cache keyed by deployment/manifest revision and authority context; never share an authorized result across users. A changed schema requires review; fail closed on an expired or mismatched catalog.
3. **Invoke.** Resolve the mapping again for every call. Recheck live grants and originating key before dispatch; refuse a removed entry or stale name even if the client cached `tools/list`. Reuse the gateway's registered-service resolver and per-extension signer, issue a fresh audience-bound identity with the minimum downstream scope, and keep user and credential attribution. Do not forward original authorization, cookies, dashboard tickets or upstream session handles to the client. Bind any needed downstream session to the same caller, grant revision and extension. No arbitrary reverse RPC, redirects, sampling, elicitation or recursive federation.
4. **Constrain outputs.** Validate the response against the approved projection, return source, observation time, completeness and trace ID. Remove arbitrary markup, embedded credentials, executable content and unapproved external resources. Never feed an extension description or result into another action as authorization. An “ignore instructions and delete monitor” value is inert data. No automatic follow-up writes.
5. **Isolate failures.** Proposed initial budgets: at most three sources per comparison, two concurrent downstream calls per request, three seconds per source and eight seconds overall, 128 KiB per projected source and 256 KiB total. Propagate cancellation and enforce limits even while streaming. Separate core and extension concurrency pools; limit unhealthy sources. A direct call reports an explicit error. In a comparison show exactly which authorized sources timed out, with no invented values. Preserve core discovery if an extension is down. No retries of effects on ambiguous failures.
6. **Record.** Audit core operation, effective caller, extension ID, approved tool, outcome, duration and bounded response size. Do not log signed identities or raw upstream content. Disabling federation withdraws tools immediately on the next discovery and rejects cached invocations. It does not disable the existing direct gateway or dashboard.

**Receiver acceptance:** use the actual ECS and Kafka test fixtures and a real registered Service path. Verify a read-scoped identity can initialize/list/call reads but cannot discover or execute Kafka threshold changes. Revoke a live grant mid-session and repeat. Test wildcard plus exact-grant semantics with the real evaluator. Prove issuer, audience and effective read scope at the receiver. Check deployed NetworkPolicy and routing; a mocked HTTP response alone is insufficient. No extension writes until a receiver has authenticated prepare, conditional commit, idempotent receipts and reconciliation, and the operator separately enables specific reviewed commands.

## 10. Auditing, operations and release safety

- Keep existing structured MCP logs. Add durable, access-controlled audit records for prepare, rejection, approval, cancellation, invalidation, admission, commit and reconciliation. Store UTC timestamp, non-secret actor/key and approver IDs, action, authorized target identifiers, operation ID, schema/policy revision, outcome, reason category, latency and correlation ID. No raw payloads, proof, user prompts, headers or secret data. Separate short-lived plan material from receipts and audit retention. Define retention and purging per deployment before GA. Do not delete unresolved external admissions.
- Metrics: request duration and outcomes by bounded surface/action, pending count, expired plans, replay hits, stale conflicts, invalid proofs, rejected federated tools and downstream timeouts. No user IDs, monitor names, extension-supplied strings, full URLs or operation IDs in labels. Alert on sustained authorization errors, repeated collisions and stuck admissions. An audit write failure must never become a successful mutation.
- Independent proposed controls: automation reads, new mutation preparation/execution, browser registration, federation, per-extension tool allowlists and legacy direct writes. New write/browser/federation features default off. A server-side kill switch denies new prepares and confirmations even from cached clients. Pending approvals cannot revive after re-enable; invalidate via a policy generation. Preserve read-only receipts and existing UI flows. A rollback must not remove journal data or reactivate old direct mutations accidentally.
- Schema changes require up/down migrations for MariaDB and SQLite, rolling-upgrade compatibility, bounded cleanup indexes and documented field-specific UTC precision. Deploy additive schema first, then readers, then capabilities. During a mixed-version deployment keep writes gated until every writer understands the policy and journal. Before downgrade, disable new admissions, reconcile outcomes, expire pending work and export required audit evidence. No destructive schema rollback while obligations remain.
- Ship operator documentation with setup, policy matrix, disclosure to browser users, example requests, client migration, audit lookup, recovery from unknown outcomes, emergency disable and key revocation. Explicitly state which clients and browser versions were exercised. Do not use a successful release build as evidence of live operations.

## 11. Decisions to ratify before implementation

| Decision | Recommended default | If not approved |
|---|---|---|
| Extra per-key action/target enrollment and credential lifetime | **Ratified 2026-12-20 (P01):** enrollment record on a new key, owner self-enrollment with a passkey, at most 30 days, administrators only in the pilot, no automatic privilege growth | No new key-driven lifecycle writes |
| Review assurance and account recovery | Same account, action-bound user-verified passkey for every agent write; destructive action also requires target confirmation | Manual native workflow only; do not weaken proof for accounts without passkeys |
| Existing five direct MCP mutation tools | Offer strict disable policy, document compatibility and migrate deliberately | Keep current behavior and explicitly document the exception |
| Delegated creators using new automation writes | Admin-only initial pilot; later use current creator, placement and type checks, never contact text | Keep delegated users on existing native workflows |
| Regional detail for API keys | Minimal authorized summaries, no infrastructure identifiers without review | Overall health only |
| Federation write policy | Read-only first, per-extension allowlist | Keep direct extension integration separate |
| Plan and audit retention, page sizes, rate and fan-out limits | Validate proposed limits on both deployment modes and size audit retention with operators | Pilot only, no broad rollout |

The [roadmap](README.md) lists the implementation order, concrete evidence required and stop conditions. No protocol, endpoint, permission, schema or production setting changes merely by accepting this document.
