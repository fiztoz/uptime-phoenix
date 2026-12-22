# Phoenix automation roadmap · REST API, MCP and WebMCP

**Planning baseline:** `aab844a`, 2026-12-12. **Delivery status:** first read-only slice in development on `19fd192`; no deployment claimed. This is a follow-on to [#188](https://github.com/fiztoz/uptime-phoenix/issues/188), not a replacement for the [project roadmap](../docs/ROADMAP.md) or the [multi-region status ledger](../docs/multi-region/IMPLEMENTATION_STATUS.md).

**Start here:** [001 · Product design, authority model and proposed wire contracts](001-api-mcp-webmcp.md). Read the [shipped MCP guide](../docs/guides/mcp.md) to distinguish current capabilities from the proposal. `A` below means the **proposed** `/api/automation/v1` prefix. The IDs below are local delivery items, not GitHub issue numbers. Each can be filed separately with the common gates at the end of this document.

## Release outcomes

- **R1 — Investigate:** a user can explain a monitor's recent health from the same authorized evidence in REST, MCP and the browser. No mutation policy changes.
- **R2 — Confirm one change:** a human can approve one paused monitor creation initiated by an enrolled remote agent or WebMCP. GitOps automation keeps its existing contract. A replay, revoked key or stale approval cannot create a second monitor.
- **R3 — Operate the full lifecycle:** creation, clone, update, pause/resume, placement, links and deletion have explicit safety and parity tests. Destructive operations remain separately gated.
- **F1 — Federate reads:** one MCP connection can correlate Phoenix with approved installed extensions. Can ship independently after the foundation. Extension writes are **not** part of F1.

The first work combines **A01** characterization and **A02** evidence, not a permissions migration. The first demo is **A02**: use a delegated read key to investigate a monitor from a script and an MCP client and prove neither result reveals a restricted neighbor. Do not hold up that demo for browser support, a credential redesign or a Kubernetes deployment.

## Delivery order

| ID | Increment | Priority | Depends on | Effort / risk | Status |
|---|---|---|---|---|---|
| A01 | Capability inventory, authorization fixtures, public schemas | P0 | Current `#188` contracts | S / medium | Investigation schema shipped; credential enrollment still requires a decision |
| A02 | One investigation, REST + MCP | P0 | A01 | M / medium | Merged |
| A03 | Fleet changes, timeline, regions and availability | P1 | A02, projection review | L / medium | Summary, changes, timeline, comparison, availability, and overlap shipped; [redacted regional detail](../docs/guides/mcp.md#read-regional-health) requires explicit opt-in |
| W01 | Opt-in WebMCP context, navigation and reads | P1 | A02 | M / medium | Draft pilot updated; native browser verification pending |
| O01 | [External MCP client and PKCE policy](../docs/ARCHITECTURE.md#external-mcp-authorization) | P0 for OAuth | A02 | S / high | Internal validation only; no runtime flow |
| O02 | Durable one-time codes, grants, token rotation and revocation | P0 for OAuth | O01 | L / high | [Grant storage, rotation, live access and owner revocation](../docs/TESTING.md#mcp-oauth-code-and-grant-storage) plus [bounded cleanup and rotation budget](../docs/TESTING.md#mcp-oauth-retention-and-rotation-budget), plus a [strict token endpoint with per-IP admission](../docs/TESTING.md#mcp-oauth-token-endpoint) in test routers only; [opt-in configuration and the enabled-only cleanup loop](../docs/TESTING.md#mcp-oauth-configuration-and-cleanup) are in place, with enabling refused until bearer access exists |
| O03 | Session-bound browser consent, Connected Applications, read-only MCP bearer access and discovery | P0 for OAuth | O02 | L / high | [Session-bound review and one-use decisions](../docs/TESTING.md#mcp-oauth-browser-handoff), a consent page with a fixed sign-in continuation, [Connected Applications](../docs/TESTING.md#mcp-oauth-connected-applications) with [grant activity](../docs/TESTING.md#mcp-oauth-grant-activity) and a settings section, [discovery metadata](../docs/TESTING.md#mcp-oauth-discovery-metadata) and [read-only bearer access at `/api/mcp`](../docs/TESTING.md#mcp-oauth-bearer-access-at-apimcp); all [mounted together when `MCP_OAUTH_ENABLED=true`](../docs/TESTING.md#mcp-oauth-enablement), off by default |
| P01 | Credential enrollment and legacy-write migration policy | P0 for writes | A01 + explicit policy decisions | M / high | [Enrollment policy ratified](001-api-mcp-webmcp.md#5-authority-constraints-for-administrator-owned-credentials) with matrix tests; no key gains a write. Legacy strict mode and deprecation still need a decision |
| P02 | Operation journal, idempotency, proof and transactional commit | P0 for writes | P01 | L / high | Built and merged, off by default (`MCP_AUTOMATION_ENABLED`): [enrollment, plan and challenge storage](../docs/TESTING.md#mcp-key-automation-storage-p02), [passkey-only approval](../docs/TESTING.md#mcp-key-plan-approval-with-a-passkey-p02) and the one-commit apply (#410, #412 to #414, #417). Left: monitor revision dependencies for plans that change existing monitors (L02), binding the proof to one original passkey, and tests for clock skew and out-of-order events |
| L01 | First confirmed local paused create, REST + MCP + native review | P0 for writes | P02 | L / high | Built and merged, off by default (`MCP_AUTOMATION_ENABLED`): owner self-enrollment with a passkey, `phoenix_prepare_create_monitor` and `phoenix_get_plan` for enrolled keys only, `POST /api/automation/v1/plans/monitors` with the same key, session-only review, cancel and passkey approval, review page and settings in English and Thai, and the end-to-end exit test `TestAutomationEndToEnd` on SQLite and MariaDB (#415, #416, #418, #422). Left: a history of the owner's past plans and a browser run of the review page. Open decisions stay in the [decision log](#decision-log-to-open-before-writes) |
| W02 | WebMCP execution through the same review screen | P1 | W01, L01 | M / high | Proposed |
| L02 | Update, clone, pause/resume, alert and maintenance workflows | P1 | L01 | L / high | Proposed |
| L03 | Placement, associations, assignments and per-type parity | P1 | L02 + distributed gates | L / high | Proposed |
| L04 | Destructive deletion and recovery evidence | P1 | L03 + destructive review | M / high | Proposed |
| F01 | Reviewed extension catalog and read-only federation | P1 | A01 + extension review | L / high | Default-off ECS and Kafka summaries shipped (#372, #373) |
| F02 | Combined investigations against real ECS and Kafka receivers | P1 | A02, F01 | M / high | Combined MCP read and paired loopback gate; deployed Service acceptance pending |
| B01 | Bounded bulk changes and automation client examples | P2 | L02 + per-action parity | M / high | Deferred |
| G01 | Staged rollout, rollback rehearsal and support matrix | Required per release | Relevant increments | M / high | Proposed |

Effort is relative to this codebase: S = one focused PR, M = likely several reviewable slices, L = split service, adapter and acceptance work. It is **not** a calendar estimate. A01 unlocks three parallel areas: investigations, policy and federation. W01 can proceed against the tested investigation contract. W02 and L02 need not block one another. Each release requires its own G01 evidence; do not postpone rollback work until all features exist.

## First implementation checkpoint

The separate investigation change includes the usage guide in `docs/guides/mcp.md` and the contract in `docs/reference/automation-v1.openapi.json`. This planning PR does not enable any new capabilities. The implementation adds one read to the nine baseline MCP reads. It deliberately returns **current** context alongside historical observations, not reconstructed alert or maintenance timelines. Overall alert aggregation is not inferred from the local alert store. No regional management data is exposed. The pilot tool only investigates the current monitor; selection, navigation, interactive confirmation and federation remain future work.

Repeat `go test -race -count=1 -run '^TestInvestigat' ./internal/core/services` and `go test -race -count=1 -v -run '^TestMCPReadAPI$' ./internal/adapters/repository`. In `web/`, run `bun test src/lib/webmcp`, `bun run check`, `bun run test`, `bun run lint`, `VITE_WEBMCP_ENABLED=true bun run build` and then `bun run build` to restore the default. Mock-runtime tests do not establish support in any particular browser. Before claiming W01 acceptance, record a real supported-browser session, consent withdrawal during a request, navigation, logout and the ordinary unsupported-browser flow.

## Shipped read slices

As of `e4367de`, `main` includes one-monitor investigation, fleet summary, delegated health changes, one-monitor timeline, selected-monitor comparison, sample availability, and overlapping-failure detection. These are read-only. They do not add write permissions, regional infrastructure identifiers, or a confirmed-operation journal. The WebMCP pilot remains draft until a native supporting browser is exercised.

## Issue-ready implementation slices

### A01 · Freeze the capability and compatibility matrix

**Goal:** no new authority or surface by accident. Inventory actual routes, MCP discovery and invocation, credential kinds, permissions, request fields, effect classes, redaction, pagination and errors. Publish schemas for intended supported operations, not general internal endpoints.

**Touchpoints:** `internal/adapters/http/router.go`, `internal/adapters/http/handlers/monitor.go`, `internal/adapters/mcp/{server,catalog,monitors,admin}.go`, `internal/core/services/{access_service,api_key_access}.go`, `internal/core/domain/api_key_scope.go`, `docs/guides/`. Use current handler DTO tags verbatim, including `accepted_statuscodes` and `monitor_ids`. Keep schemas separate from domain types. Start with characterization tests, not a router rewrite.

- [ ] Record the nine reads and five current admin mutations; distinguish native session CRUD, API read keys, GitOps `write`, remote MCP sessions, full `mcp`, `mcp:read` and extension access. Test call-by-name as well as discovery.
- [ ] Build a reusable principal fixture: admin, delegated creator, group viewer, view-all reader, no grants, revoked/expired key, changed owner role and hidden resource. Prove `404` concealment, even on mixed visible/hidden requests. Include an admin with raw capability flags false.
- [ ] Define additive OpenAPI and MCP schemas and a test comparing required fields, types, limits, nullability, error codes and redacted examples. No live keys in fixtures. Document which native session behaviors cannot be shared without extracting checks.
- [ ] **Exit:** all existing API/MCP tests pass unchanged; a deliberately mismatched schema or widened write credential fails the new contract suite. No new authority, published endpoint or DB change in this PR.

### A02 · Return one bounded investigation from two clients

**Goal:** one `GET A/monitors/{id}/investigation` and `phoenix_investigate_monitor`, backed by one use case. Use current visibility, heartbeat/statistics, maintenance, alert and health projection ports. First cut: one authorized monitor, no raw regional management data, no orchestration of extension calls.

- [ ] Implement core evidence composition with mocked ports and fixed UTC time. Enforce `[from,to)`, 24-hour default, 30-day maximum, bounded response, explicit missing/partial evidence, and deterministic ordering for identical stored timestamps.
- [ ] Use thin Echo and MCP adapters, explicit wire DTOs and SDK integration tests. Supply a safe example and document scopes. Do not add a second definition of uptime or a generic JSON dump.
- [ ] **Exit:** both clients produce equivalent facts for local, multi-probe, paused, maintenance, missing evidence and unavailable source fixtures. A revoked grant takes effect on the next call. A hidden monitor is indistinguishable from a missing one. No outbound check is executed. No message body, raw URL credential, hidden incident or unapproved region is returned.

### A03 · Expand investigation without leaking fleet scope

**Goal:** support the remaining read workflows in design §§3–4. Split into timeline and changes first, then aggregate reporting and authorized regional comparison. Reuse `MonitorHealthService`, existing projections and aggregate semantics. Do not enable key access to a whole session-only route group.

- [ ] Publish the read projection field allowlist and denominator rules. Add scope-filtered fleet summary, UTC change windows, stable cursors and deterministic correlation ranking. Document per-source retention and partial results.
- [ ] Test two users with overlapping visibility, identical timestamps and groups, then remove one grant between pages. Exclude unauthorized resources before **all** counts, rankings and pagination. Separate sample percentages from policy-duration percentages.
- [ ] **Exit:** no hidden counts or names, no false causal labels and no `unknown` flattened into `up` or `down`. Provide query count and p95 measurements on representative small and large fleets, with the tested size and limits. Block rollout if work grows as an unbounded per-monitor query loop.

### W01 · Make read-only browser assistance optional

**Goal:** register a small set of in-page tools for current selection, filtering, navigation and authorized evidence. Isolate the evolving browser API in `web/src/lib/`; connect to existing Svelte 5 application state, typed REST clients, route lifecycle and localized UI. Do not put tool registration in globally rendered public layouts.

- [ ] Detect support and require both deployment enablement and user opt-in. Activate on secure, authenticated, top-level eligible routes only. No browser API key or MCP transport proxy. Use strict inputs, bounded selection and inert output.
- [ ] In tests simulate tool registration, cancellation, exceptions, logout, identity swap, navigation, two tabs and stale callbacks. A route change must not leak a previous monitor or overwrite a dirty form.
- [ ] **Exit:** test a supported browser build and document its actual API/version. Separately exercise unsupported browsers and the ordinary monitoring journey. No tools on public, login or embedded pages. A mock-only pass is not a browser compatibility claim.

### P01 · Approve the credential ceiling and migration policy

**Goal:** make the power of each credential predictable before implementing writes. This is a decision and characterization PR first. It does not silently create new roles, scopes or capabilities.

- [x] Ratify or reject explicit per-key enrollment, action and target restrictions, expiry, privileged proof and account recovery. Decide if a dedicated credential is needed to avoid issuing broad REST `write` credentials for proposal-only clients. Until approved, existing keys gain **zero** new lifecycle writes. *Ratified 2026-12-20: enrollment record on a new dedicated key, self-enrolled by its owner with a passkey, at most 30 days, administrators only in the pilot. Account recovery for owners without a passkey stays with the P02 human-verification decision.*
- [ ] Inventory users of all five legacy mutation names. *In-repo references (2026-12-20): defined in `internal/adapters/mcp/admin.go`, documented in `docs/guides/mcp.md`, exercised by `TestMCPAdminAPI`; no frontend or script calls them. External clients are unknown.* Specify an enforceable strict mode and deprecation timeline. Include `phoenix_set_extension_access`; direct callers must fail closed under strict mode rather than fall back to the gateway. Document separate authority retained by legacy native and GitOps APIs.
- [x] **Exit:** approved principal/action matrix and tests covering promotion, demotion, re-promotion, narrowed key, revoked grant, disabled account, owner transfer attempt, forged `owner` contact and a live administrator with a read-only key. Block P02 if policy approval or a workable human verification path is missing. *Matrix in [001 section 5](001-api-mcp-webmcp.md#5-authority-constraints-for-administrator-owned-credentials). `go test -race -count=1 -run 'Automation|Proposal' ./internal/core/domain` covers the policy, including owner-transfer attempts as enrollments that name another key, owner or enroller. The policy reads only stored IDs, so forged contact text cannot grant authority; `go test -race -count=1 -run '^TestNoCredentialCanProposeBeforeEnrollment$' ./internal/adapters/mcp` characterizes the production handler.*

### P02 · Make confirmation durable across pods

**Goal:** implement an internal command journal with no public write-enabled rollout. Split proof binding, database transaction and recovery tests into separate PRs. Use domain types, narrow ports and MariaDB/SQLite adapters with paired migrations. Scope execution to a small local DB-only command first; no asynchronous external effect.

- [ ] Implement normalized intent, immutable review data, revision/authority dependencies, idempotent prepare, challenge, cancel, expiry, invalidation and receipt lookup. Persist no model prompts, raw assertions, keys or secret checker data. *Storage slice (2026-12-20): enrollments with targets, `users.privilege_revision` bumped on every role or capability change (which revokes enrollments and invalidates pending plans in the same commit), and the plan journal with idempotent prepare, intent and plan digests, cancel, expiry, enrollment-revocation invalidation and owner-only lookup on both engines (MariaDB 107, SQLite 108). Since merged (2026-12-21): receipts on applied plans and every caller (MCP, REST and the session routes). Not yet: monitor revision dependencies in the digest, needed once a plan changes an existing monitor (L02).*
- [ ] Prove user-verification challenges bind action, digest, owner, original credential, session and expiry. Use fresh operation-specific proof. Refuse login/factor-management proof reuse, arbitrary `confirmed` flags and API-key-only confirmation. *Challenge storage (2026-12-20, stacked on the storage slice): single-use, 60-second, replica-safe challenges bound to the plan digest and the session token's digest (MariaDB 108, SQLite 109). Passkey approval (2026-12-20, decided passkey only): `AutomationApproval` issues a user-verification-required assertion whose challenge is stored there and verifies the answer on any replica against that stored challenge, returning the binding the applying commit must spend. A login or factor-management assertion has no stored approval challenge, so it can never be spent. Applying commit (2026-12-20/21, stacked on #413): `ApplyAutomationCreate` applies a paused local HTTP create in one transaction with authority recheck, challenge spend, monitor rows, default links, creator grant, receipt and audit, on both engines (MariaDB 109, SQLite 110). Since merged (2026-12-21): the session routes, MCP tools and review page use it. Not yet: the proof is not bound to one original passkey; any of the owner's passkeys with user verification can approve.*
- [ ] Test two concurrent confirms on different processes, duplicate request IDs with different content, cancel vs confirm, out-of-order events, DB failure before commit, response loss after commit, expiry, key revocation, changed placement, clock skew and a restart between prepare and review. *Covered on both engines (2026-12-22): concurrent approvals on two connection pools (`ConcurrentApply`, `ConcurrentConsume`), a reused request ID with different content, a canceled plan refused at approval, a failed audit write rolling back, response loss after commit, expiry, key and enrollment revocation, a deleted folder, and a new server over the same database reviewing an earlier plan (`TestAutomationJournalContract`, `TestAutomationEndToEnd`). A cancel racing an approval on two connection pools (`ConcurrentCancelAndApply`, 2026-12-22): exactly one wins, and a canceled plan never applies. Not yet: clock skew between servers (all times come from the database clock, but no test simulates skew) and out-of-order events.*
- [x] **Exit:** real MariaDB **and** SQLite show at most one committed effect, exactly one matching success receipt and audit record for each successful logical command, and no write without authority. A checked rollback leaves neither effect nor success. No precommit event. A stale plan cannot be silently refreshed or reauthorized with another key. *Met 2026-12-22 for the paused HTTP create on both engines: `ConcurrentApply` shows one effect, `ApplyCreate` and `TestAutomationEndToEnd` one receipt, audit record and post-commit event, `ApplyRollsBackWithoutAudit` and the end-to-end audit failure leave no effect or success, and `ApplyRefusals` refuses a stale plan, another approver or a changed key.*

### L01 · Deliver confirmed creation end to end

**Goal:** one paused, local, non-secret HTTP monitor created via REST or `phoenix_prepare_create_monitor`, a native review and a bound human confirmation. Nothing is scheduled until activation is separately supported and authorized.

- [ ] Extract and reuse checker validation, group placement, actor/creator outbound rules, permissions and default notification behavior. Use an explicit allowlist for safe input fields. Show the actual normalized values and implicit relationships. Reject secret-bearing URLs and undeclared options. Test the stored state, not just the preview. *Built (2026-12-21): an explicit allowlist of nine fields, refusal of user info, query strings and fragments in URLs, placement only in an enrolled folder the owner can edit, the owner's permission grant, default notifications and the local probe assignment, with the stored state checked on both engines. Shared validation (2026-12-22): on top of its own stricter allowlist, a plan passes the same checker config validation, timing rule and status-code rule as every other monitor create, both when a key prepares it and again before the owner applies it.*
- [ ] Add review route, authenticated session-only challenge and confirmation endpoints, cancellation, status and history. The link alone grants no authority. Keep browser and remote events distinguishable. Show failure, expiry and receipt states in English and Thai. *Backend (2026-12-21, stacked on #414): `/api/automation` session-only routes for plan read, cancel, passkey approval and owner self-enrollment (a new MCP key, its enrollment and the spent passkey challenge in one commit; MariaDB 110, SQLite 111). An enrolled key never lists the five older direct admin tools, even revoked; while the flag is on it lists `phoenix_prepare_create_monitor` and `phoenix_get_plan`. Switched off, enrolling and approving answer a typed 404 and owners can still read, cancel and revoke. Review page `/automation/operations/:id` and the settings section are in a stacked web PR. REST prepare (2026-12-21): `POST /api/automation/v1/plans/monitors` and `GET /api/automation/v1/plans/:id` accept only an `mcp:automation` key, record a REST origin, and answer 404 while switched off; a broad REST `write` key can never propose. Since merged (2026-12-21): the review page shows pending, applied, canceled, expired and invalidated plans in English and Thai. Not yet: a history list of the owner's past plans.*
- [x] **Exit:** exercise the real MCP SDK and Phoenix router through DB, review and post-commit events. Observe the created resource and expected links, no scheduled checks while paused, exactly one resource after a lost response, no success if an audit or dependency write fails. Disable the feature and repeat direct calls by name. *Met (merged 2026-12-22, #422): `TestAutomationEndToEnd` in `internal/adapters/repository` runs on SQLite and MariaDB through the production router, the MCP SDK client and real ES256 passkey answers checked by the WebAuthn adapter. It enrolls a key (an answer for one folder cannot enroll two), prepares over MCP and REST with replays and refusals (query string, user info, another folder, a reused request ID, a session instead of the key), reviews and approves, and checks the stored monitor (paused, not in the scheduler's active list, no checks), its grant, default notification, probe assignment, audit record and exactly one post-commit event. A lost approval answer gets 409 and a replayed prepare returns the applied plan, with still one monitor. An occupied audit row makes approval fail with no monitor, event or settled plan, and the retry applies once. Cancel ends a plan. Switched off, the enrolled key lists no write tools, direct calls by name and the REST, approval and enrollment routes are refused, and the owner can still read, cancel and revoke. Not covered: the browser review page itself (no Playwright run of it) and expiry by the clock, which the storage contract tests cover.*

### W02 · Execute browser proposals only through human review

**Goal:** connect W01 context to L01. The browser tool invokes preparation; Phoenix's native review and verified user action execute the change. Do not expose the human-only endpoints as tools.

- [ ] Freeze the target set, show a server-produced diff, initiating identity and impact, and allow review, refusal and cancel. Require re-planning after any change to target, command or permissions. Do not let a returned assistant message or UI automation claim consent.
- [ ] Test intentional confirmation, user refusal, browser cancellation, stale selection, duplicate tabs, page refresh, failed verification and timeout after successful commit. Include mislabeled content from an untrusted monitor and an attempt to confirm via tool arguments.
- [ ] **Exit:** unsupported browsers still review remote plans natively. In a supported browser one deliberate confirmed action has one externally observable effect. No-assistant, no-confirmation and stale-session cases have none. Record the actual human-verification rehearsal separately from mocked automation.

### L02 · Add day-to-day monitor operations

**Goal:** add one action family per PR: safe metadata/timing edits; clone; pause/resume; alert acknowledgment and bounded maintenance. Use specific prepare tools, existing handlers' semantics and the same journal. Keep destructive, distributed, bulk and permission-changing work out.

- [ ] Exercise omitted versus cleared fields, immutable creator, destination changes with stored credentials, clone without secret disclosure, access to source versus destination, and privileged resume after demotion. Make no-op receipts explicit.
- [ ] Test that pause actually stops checks; maintenance suppresses alerts while checks continue; resumed schedules restart; an acknowledged or resolved alert follows existing semantics. Test maintenance link failure and rollback, not merely a `201`.
- [ ] **Exit:** live session and new commands have documented parity or an explicit narrower rule. Changed data is visible via existing REST reads and authorized WebSocket updates. Legacy tool behavior matches the approved migration policy.

### L03 · Reach placement, link, probe and checker parity

**Goal:** address all supported checker types without general-purpose scripts or free-form SQL. Allow group moves, notification/tag relationships, and explicit remote assignments only when their current resource policies and transaction boundaries are preserved.

- [ ] Publish a row per registered type with create, edit, clone, pause/resume, credential completion, redaction and delete coverage. Preserve existing link-specific attributes and default rules. Verify no hidden links are removed and no forbidden proxy or target is introduced.
- [ ] For remote changes reuse the actual assignment protocol. Test stale epochs, expired ownership, concurrent configuration edits, pre-enrollment workers, reconnects and committed prerequisites. No silent local fallback, fabricated success or unsupported delivery-mode downgrade.
- [ ] **Exit:** real-engine contract and distributed regression evidence plus per-type test matrix. Explicitly identify any operation that still requires protected human input. Do not label the lifecycle complete while a supported type is unaccounted for.

### L04 · Make single-resource deletion explicit and auditable

**Goal:** one irreversible action at a time. Map actual retention and relational consequences before drafting the preview. Never infer cascade behavior from UI wording or provide bulk deletion by default.

- [ ] Show name, ID, affected references, history impact and recovery limits. Require fresh target-bound proof plus typed identifier. Invalidate the plan if a linked resource changes after review. Keep visibility filtering intact; if full safe impact cannot be computed, refuse.
- [ ] **Exit:** tests cover wrong target confirmation, mixed owners, stale links, concurrent check writers and deletion replay on both engines. Prove the resource and affected references match the approved outcome, status reads disclose only an authorized minimal receipt, and the scheduler does not resurrect deleted work.

### F01 · Federate approved extension reads

**Goal:** allow one `/api/mcp` connection to discover and call selected extension tools. Reuse registered Service resolution, live grants, key scope intersection and signed gateway identities; keep existing direct gateway and launch ticket contracts independent.

- [ ] Freeze manifest validation, namespaces, schema fingerprinting, collision rejection, budgets and revocation behavior. Explicitly cap downstream authority at read. No caller-provided URL, forwarded browser credential, global result cache or automatic tool import.
- [ ] Test a removed catalog entry, renamed tool, changed schema, duplicate ID, expired identity, mismatched audience, key with no extension scope, revoked exact grant with and without wildcard coverage, oversized response and unavailable backend. Verify cached names cannot bypass checks.
- [ ] **Exit:** healthy core tools remain available during upstream failure. A write-capable extension tool falsely labeled read-only is refused by allowlist and receiver authority. The feature-off state exposes no federated tool and does not change `/api/extensions/...` behavior.

### F02 · Prove multi-source investigation on real receivers

**Goal:** a bounded, read-only comparison using Phoenix and approved ECS/Kafka data with independently labeled evidence. Use the [interoperability research](../research/extension-api-interoperability.md) as a starting point, not as proof of the new flow.

The combined MCP tool pairs one visible monitor with one or two explicitly selected summaries. Each source retains its own coverage, timing, and failure result. The [paired receiver gate](../docs/TESTING.md#real-ecs-and-kafka-mcp-receivers-opt-in) exercises the tool with both native receivers. It is loopback evidence, not deployed acceptance.

- [ ] Confirm actual receiver versions and tool schemas, provision disposable signed fixtures, exercise initialize/list/call via the Phoenix endpoint and deployed Service network path. Verify effective subject, audience and read ceiling. Test Kafka threshold writes remain unavailable even to a write-capable owner.
- [ ] **Exit:** demonstrate complete comparison, one-source timeout, user revocation on the next call, untrusted content as inert data, disabled federation and rollback. Record which systems and live paths were exercised, without payloads or credentials. Extension writes require a separate future protocol decision.

### B01 · Bound bulk automation and provide client examples

**Goal:** fix an observed repetitive workflow without inventing a second GitOps system. Start with an explicit set of at most 20 homogeneous metadata changes. Preserve existing config-as-code clients and publish examples for script reads, declarative validation and assisted planning.

- [ ] Preview every target, reject duplicates and hidden IDs before mutation, document atomicity per operation and enforce request and result size limits. Never turn a saved filter into a changing target set. No bulk secrets, activation, delete or grants.
- [ ] **Exit:** a stopped or retried batch cannot duplicate a successful item or mask a partial outcome. Independently verify individual resource effects and publish a safe recovery example. Defer if ordinary config-as-code already satisfies the target workflow.

### G01 · Stage, verify and roll back each release

**Goal:** keep existing users unaffected and prove real operational behavior. Stage additive schema and disabled code first. Enable reads for a test installation; enable a single enrolled actor and action next. Enable browser assistance and each federation manifest independently.

- [ ] Validate single-pod, split and mixed-version behavior as applicable. Exercise cancellation, kill switch, disabled client with a cached tool list, revocation during review, cross-pod receipt lookup and rollback. Invalidate pending work when policy is disabled; do not delete evidence or revive approvals after re-enable.
- [ ] Publish tested client/browser/receiver versions, visibility and credential examples, limits, compatibility exceptions, audit and retention settings, recovery runbook and measured performance. No hard-coded rollout dates or support claims without evidence.
- [ ] **Exit:** named acceptance evidence for the specific release below. Fail closed or revert the rollout if unauthorized data appears, proof can be replayed, an effect is ambiguous without reconciliation, or disabling a feature leaves an executable cached operation.

## Common verification contract for future implementation PRs

1. Start with `git diff --stat aab844a..HEAD -- internal/core internal/adapters internal/bootstrap web/src charts/uptime-phoenix docs` and re-check the live DTOs, routes, grants, scope parsing and protocol contracts. Stop and revise the affected slice on material drift. Preserve the [project rules](../AGENTS.md) and [testing guide](../docs/TESTING.md).
2. Run the focused baselines below. Confirm the named tests actually ran, including their expected subtests. A successful Go invocation with no matching tests or optional cases skipped is not evidence for those cases.

   ```sh
   go test -race -count=1 ./internal/core/services ./internal/adapters/mcp
   go test -race -count=1 -v ./internal/adapters/repository -run '^TestMCP(Read|Admin)API$'
   go test -race -count=1 -v ./internal/adapters/http -run '^TestRegisteredGatewayAuthAndDiscovery$'
   ```

3. Add regression tests for the effects listed in the selected slice. Run `go build ./...`, `go test -race -count=1 ./...`, `golangci-lint run` and the full `make gate-full` local gate under the documented prerequisites. For frontend work run `cd web && bun run check && bun run test && bun run build && bun run lint` and the applicable Playwright journeys. For chart changes run `helm lint charts/uptime-phoenix`, inspect rendered objects and prove the relevant live path.
4. New storage, locking or fencing work must run against both SQLite and **real MariaDB**, with up/down migration evidence and a required non-skipping test inventory. Check the six `repository-race-N` jobs and the `mariadb-contract` coverage gate; `make gate-full` alone does not cover the real-engine contract. Separate mocked checks, real clients, real receivers and deployed topology in the report.
5. Record commit, commands, engine/browser versions, executed assertions, skips, failures, operator-visible effects and rollback observations. No raw credentials, secret parameters, target response dumps or user prompts in evidence. Mark an item complete only when its own exit criteria and the relevant release gate are met.

## Decision log to open before writes

| Decision owner | Question | Blocks |
|---|---|---|
| Maintainer / authorization | Approve an explicit credential enrollment model and a ceiling for old admin-owned keys? **Approved 2026-12-20:** enrollment record on a new key, owner self-enrollment, old keys never enrolled. | P01, P02 and key writes |
| Maintainer / authentication | Approve operation-bound human verification, handling for accounts without a supported factor and destructive confirmation rules? **Partly approved 2026-12-20:** passkey only, with user verification (PIN or biometric) and no password, TOTP or login fallback; an owner without a passkey adds one before approving. Destructive confirmation rules remain open. | P02, L01, W02, L04 |
| Maintainer / automation input | May a key-prepared monitor plan carry a URL with a query string? **Decided 2026-12-21: no.** Plans refuse user info, query strings and fragments in URLs so no token reaches a plan, its digest or the audit record; such monitors use the normal protected form. | L01 and later prepare tools |
| Maintainer / automation limits | Close the two gaps left after the L01 merge? **Decided 2026-12-21: yes.** Enrolled keys carry only the dedicated `mcp:automation` scope, which reads `/api/mcp` like `mcp:read`, may prepare with a live enrollment, never unlocks direct admin tools, and is refused outright by releases before it. One key may hold at most 10 plans waiting for approval and prepare at most 60 an hour (replays excluded). | L01 and later prepare tools |
| Operators / API consumers | Which direct legacy MCP mutations must remain compatible, for how long, and when is strict mode the default? | Strict rollout and deprecation, not read-only work |
| Monitoring / privacy | Admin-owned keys must explicitly opt in to per-monitor aliases, health and freshness. No probe metadata or individual timestamps. | A03 regional detail |
| Extension operators | Which extension IDs, exact tools, schema versions and deployment paths have been reviewed? | F01–F02 per extension |
| Operations | What are the tested budgets, retention period, emergency disable owner and rollback procedure? | G01 for each affected release |

**Not scheduled:** autonomous remediation, arbitrary HTTP/SQL/shell tools, bulk destructive operations, agent-managed credentials or grants, automatic import of extension tools, and cross-extension writes. These are not implied by full monitor lifecycle support.
