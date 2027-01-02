# Uptime Phoenix — Testing Instructions for Agents

> **Purpose:** This document tells any agent (AI or human) exactly how to verify
> Uptime Phoenix changes before marking a task complete. Follow every applicable gate.

> **CI is restored (owner, 2026-07-28).** `.github/workflows/ci.yml` runs the gate on
> every `pull_request` and push to `main` (backend, frontend, e2e, MariaDB contract,
> Helm, Docker, actionlint). Local `make gate-full` remains **required for thoroughness**
> and works fully offline — do not treat a green CI check as a substitute for running the
> local gate before you merge your own work.
>
> **Gate debt (cleared 2026-07-27):** the repository gate-debt sprint took Go lint from
> ~158 → 0 findings, frontend prettier/eslint baseline to clean, and `govulncheck`
> reachable stdlib issues to 0 via the Go 1.25.12 toolchain pin (see `docs/ROADMAP.md`).
> New work must not reintroduce that debt — `make gate-full` and CI should stay green.

---

## Table of Contents

1. [Quick Reference — Gate Commands](#1-quick-reference--gate-commands)
   - [Reproduce validation and create external UAT/load tests](#11-reproduce-validation-and-create-external-uatload-tests)
2. [Backend Tests (Go)](#2-backend-tests-go)
3. [Frontend Checks (Svelte)](#3-frontend-checks-svelte)
4. [Linting](#4-linting)
5. [Build Verification](#5-build-verification)
6. [Docker Compose Smoke Test](#6-docker-compose-smoke-test)
7. [Helm Chart Validation](#7-helm-chart-validation)
8. [Playwright E2E Tests](#8-playwright-e2e-tests)
9. [Manual Testing Checklist](#9-manual-testing-checklist)
10. [Regression Checklist by Area](#10-regression-checklist-by-area)
11. [Common Failures & Fixes](#11-common-failures--fixes)

---

## 1. Quick Reference — Gate Commands

Run these in order after ANY code change. All must pass. The single command that runs
all of them is `make gate-full` (see the Makefile) — use the individual commands below
when you only touched one area and want faster feedback.

```bash
# From project root

# 1. Go build (catches compile errors)
go build ./...

# 2. Go vet + gofmt
go vet ./internal/...
gofmt -l internal/    # must print nothing

# 3. Go tests (unit + integration, race detector)
go test -race -count=1 ./...

# 4. Go lint
golangci-lint run
# If not installed: go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.15.0

# 5. Go vulnerability scan
govulncheck ./...
# If not installed: go install golang.org/x/vuln/cmd/govulncheck@latest

# 6. Frontend type-check + tests + build
cd web && bun run check && bun run test && bun run build

# 7. Frontend lint (prettier + eslint)
cd web && bun run lint

# 8. Playwright E2E (spins up its own server; no external instance needed)
cd web && bun run test:e2e
# 8b. Legacy local-only journey (specs 00-08) on a hub started without probes
cd web && bun run test:e2e:legacy

# 9. Helm lint + template
helm lint charts/uptime-phoenix
helm template uptime-phoenix charts/uptime-phoenix

# 10. Whitespace/conflict-marker check
git diff --check
```

Or, in one shot:

```bash
make gate-full
```

The gate also runs `make release-image-gate`: ten fake-Docker cases check image
build, immutable base resolution, gated OCI export, extraction and architecture
failure handling; four OCI-promotion cases verify exact-digest uploads and
publish-only promotion wiring; two
fake-Helm cases check the actual chart-publish workflow; four cases check
standalone binary SBOMs.
**Independent chart publication:** Keep application tags as `vX.Y.Z`. After
the chart PR merges and CI passes for that exact commit on `main`, push
`vchart-X.Y.Z` for the version declared in `charts/uptime-phoenix/Chart.yaml`.
The Helm-only workflow uses the existing protected `release` environment. It
publishes no application images or binaries and verifies a real OCI pull against
the gated archive. For `vchart-0.6.5` it promotes the original GitHub Release
archive byte-for-byte, without moving `v0.6.5` or creating an app tag.
Argo CD uses the numeric chart version, not the Git tag.

**Chart-only CI:** A pull request or main push whose entire verified diff is
inside `charts/uptime-phoenix/` can skip application suites. Changing
`appVersion`, dependency metadata or vendored charts, application code, CI or
release tooling selects full CI. Manual CI dispatch is always full. Missing
history never selects the fast lane. The required `helm` job runs lint and
the render matrix, installs the base chart in a fresh disposable kind cluster,
upgrades to the packaged candidate with probe hub enabled and checks API readiness
before and after. Both revisions use the same published application image
fixture via a test-only override; a new `appVersion` cannot already be in the
registry when CI gates its release. The package keeps its real `appVersion`.
Full CI exercises and builds the new application separately. No production
context or Secret is used. Mixed chart changes run this smoke as well as
service CI. To reproduce the smoke locally with a running Docker daemon, kind,
kubectl, Helm and jq, run `bash scripts/ci-chart-smoke.sh <base-commit-SHA>`.

**Packaged SSH installer defaults:** App releases compute the Linux amd64 helper
and runtime sizes and SHA-256 digests from the verified binary job. Chart packaging
stamps those two pins into the staging copy of `values.yaml` for the chart's
`appVersion`. A Helm-only release (or chart publish without new binaries) reads
the exact existing app release instead; missing or invalid assets stop packaging.
No install-time lookup of `latest`, and no change to operator overrides. The
historical `vchart-0.6.5` byte-for-byte archive promotion remains exempt.
`make helm-validate` checks the rendered package and rejects invalid metadata offline.

An independently versioned chart release can use successful fast-lane evidence
only from **one main-push CI run on the exact tag commit**. Application releases
still require every service and MariaDB shard gate. App releases publish the
selected images before exposing a chart that references them. A selected chart
must actually reach OCI before the GitHub Release can be created.

Image publication copies the gated OCI layout with SHA-pinned ORAS and checks
each destination digest, both platform binaries, and then signs the index.
The offline promoter gate covers wrapped and flat BuildKit indexes and rejects
conflicting versioned tags. To exercise real registry transport, provide an
installed OCI Distribution `registry` binary via
`PHOENIX_TEST_OCI_REGISTRY_BIN` when running `python3 scripts/release/test-promote-oci-image.py`;
the test starts an isolated registry bound only to loopback.

Do not recover the incomplete `v0.6.6` release from its old build artifact.
It contains the DOMPurify version blocked by the updated advisory gate. Keep
the tag and chart as historical records and publish a new patch with the
corrected lockfile.

The tooling gate also runs `scripts/release/test-ci-gate.py`, which exercises exact-SHA CI
verification, pinned release-source propagation, moved-tag rejection and
fail-closed publication dependencies using temporary repositories and a fake
GitHub API. `make helm-validate` runs
`scripts/issue67-ext-token-checksum.sh` to assert tokenless extensions still
render while the retired static browser launch credential is rejected. It also runs
`scripts/helm-probes-check.sh` for offline all/API/split-worker renders and
rejected installer settings, and `scripts/test-helm-probe-installer.py` for the
chart’s release-fetch script against valid and corrupt fixtures. This gate does not connect to an SSH host or deploy to Kubernetes.
`make m6-backend-harness-gate` checks that the database-test result parser rejects
missing coverage, failures and unexpected skips. These are portable tooling
regressions, not actual image builds or database execution. Before a release,
run the real `STAGES=images` dry-run separately.

UAT/load/cloud campaigns are maintained outside this repository and repository CI.
Use [the reproduction recipe below](#11-reproduce-validation-and-create-external-uatload-tests).
See the [validation summary](multi-region/M6_VALIDATION_REPORT_2026-10-04.md)
for the latest executed results and outstanding acceptance checks, and the
[single-node v0.6.2 soak](multi-region/LONGRUN_SOAK_REPORT_2026-11-01.md) for long-run evidence.

`make gate-full` does **not** include the MariaDB repository contract (needs
`TEST_MARIADB_DSN` against a real database) or external UAT/load campaigns.
CI runs the parent repository contract through six isolated `repository-race-N`
jobs (each owns a `phoenix_ci` throwaway DB). The required `mariadb-contract`
check verifies their complete coverage. Use §1.1 for external campaigns and §2.6
for disposable database setup.

**Do NOT report a task complete until all applicable gates pass.** CI covers PR/main;
you still own the local gate for work-in-progress and offline verification.

### Echo v4 client-IP security

Echo 4.16.3 (and later, including the current 4.16.6) fixes [GHSA-246p-cpwv-v3jq](https://github.com/labstack/echo/security/advisories/GHSA-246p-cpwv-v3jq)
(CVE-2026-118653, `GO-2026-6872`) and [GHSA-99jh-6h7p-pp36](https://github.com/labstack/echo/security/advisories/GHSA-99jh-6h7p-pp36)
(CVE-2026-118651, `GO-2026-6875`): an unset `IPExtractor` now uses the socket peer, and the proxy
middleware always derives `X-Real-IP` itself. Phoenix still configures an explicit
extractor on both constructors, so these fixes are a second layer, not the
primary control. `vuln.go.dev` recorded the v4.16.3 fix for those advisories on
2026-11-24, so the #225 exceptions were removed from `osv-scanner.toml` and
`govulncheck-scope.toml`. `scripts/govulncheck_gate.py` still fails closed on
any fixable, unlisted, older-version or other-module finding. CI's ordinary
backend tests execute these regressions before the scanner steps:

```bash
go test -race -count=1 ./internal/adapters/http ./internal/adapters/probe ./internal/bootstrap \
  -run '^(TestEcho|TestEdgeHTTPIPExtractorSecurity|TestTrustedProxy)'
python3 -B scripts/govulncheck_gate.py --config osv-scanner.toml --scope govulncheck-scope.toml --govulncheck govulncheck ./...
osv-scanner scan source --config osv-scanner.toml --lockfile go.mod --lockfile web/bun.lock
```

- Real hub sign-in attempts cannot obtain fresh budgets by rotating XFF or
  X-Real-IP, including direct private/loopback/link-local/IPv6 clients.
- Explicitly configured proxies retain separate client budgets. A private client
  is not confused with a trusted proxy, and spoofed leftmost prefixes are ignored.
- The actual Echo proxy middleware is mounted **only in a regression fixture**
  against a loopback upstream: the configured extractor replaces spoofed
  X-Real-IP. Deliberately unset extractors (`nilExtractor=true`) must be safe
  as well, so a downgrade below Echo 4.16.3 fails these tests.
- The probe constructor uses direct extraction; all forwarding headers are ignored.
- An AST-based inventory refuses additional/moved production `echo.New`
  references until they receive security review and behavioral coverage.
- Startup rejects malformed or catch-all proxy CIDRs before opening the DB or
  initializing telemetry. Programmatic router options fail closed too.

**Operator upgrade action:** the hub no longer implicitly trusts private,
loopback or link-local networks. With no allow-list, all users behind one Ingress
share its socket-IP rate-limit bucket. Set `TRUSTED_PROXY_CIDRS` explicitly to
actual proxies; the proxy must overwrite XFF or append the actual client IP.
For example, with Helm's existing `extraEnv` (replace documentation-only values
with your actual proxy addresses):

```yaml
extraEnv:
  - name: TRUSTED_PROXY_CIDRS
    value: "192.0.2.10/32,2001:db8::10/128"
```

Prefer exact proxy addresses or an isolated proxy-only subnet. Do not trust the
whole private/client/workload network. No manifest/deployment change is automatic.
The root cause missed by earlier tests was Echo's implicit private-network trust:
public-peer-only cases passed while private clients could still rotate XFF.
The added direct/private/proxied cases exercise that boundary explicitly.

### v0.6.2 high-severity regressions (#113, #114, #115, #134)

The account-state tests use the same issued token after deactivation/deletion,
including Bearer, session-cookie, optional-auth and WebSocket admission paths.
WebSocket lifecycle tests also hold an admitted connection through its signed
expiry and deactivate a connected user through the production invalidation hook;
both paths must close with the frontend's unauthorized status.
SMTP tests cover decoded/native recipient arrays, malformed lists and actual SMTP
recipients. The local snapshot tests include the credential representation created
by `MonitorService`, not just the separate `PushToken` field.

```sh
go test -race -count=1 ./internal/core/services ./internal/adapters/http/middleware ./internal/adapters/ws ./internal/adapters/notifier ./internal/adapters/probe -run 'AuthSessionRevocation|SessionPrincipalRevocation|RevokedSession|ExpiredSession|SMTPRecipientValidation|SMTPSender_Send_MultipleRecipients|LocalConfigPushCredential|LocalConfigSMTPRecipientArray|LocalDeliveryChannelComparison|DeliveryConfigReadFailure'

# Destructive repository fixtures: use ONLY an owned disposable MariaDB database.
: "${TEST_MARIADB_DSN:?Set an owned disposable MariaDB test database}"
go test -race -count=1 -timeout=900s -json ./internal/adapters/repository -run '^TestLocal(DeliverySurvivesConfigChurn|DeliveryConfigFinalFence|ConfigRefreshWithPushAndSMTP)$'
```

Require all **32 scenario leaves** (16 SQLite, 16 MariaDB), with no engine skips.
They exercise source creation, capture/refresh, persisted heartbeats, original
queued identity, harmless changes, recovery, pause/unlink, channel rotation and
restore, damaged retained ciphertext, decoder refusal and final DB authorization.
These local regressions do not establish remote-edge compatibility or
aggregate-delivery runtime acceptance.

Remote probes have their own regressions for alerts that wait across a settings
change:

```sh
go test -race -count=1 ./internal/core/services -run 'AcrossConfigChange|EdgeDelivery(UnchangedRevision|HistoryFailure|ConfigApplied|AlertKind|Escalation)|EdgeConfigServiceLoadFrom'
go test -race -count=1 ./internal/adapters/repository/edge -run '^TestEdge(WaitingAlert|WatchdogSendAuthorization|MetadataCleanupKeepsConfigHistory)'

# Destructive repository fixtures: use ONLY an owned disposable MariaDB database.
go test -race -count=1 ./internal/adapters/repository -run '^(TestHubWatchdogUsesNewSettingsOfALostProbe|TestProbeAlertChannelsContract)$'
```

The edge cases run real snapshot decoding, encryption, activation, the SQLite outbox
and a restart; only the check result and provider are controlled. The repository tests
need both engines, and `WaitingAlertAfterListChange` publishes each change of a probe's
own channel list from the hub. None of them runs a released probe binary.

A check can carry an outage, a certificate and capacity measurements at once. An error
in one part discards the whole check, and an error in the current-state snapshot
disconnects the probe, so these combinations have their own regressions:

```sh
go test -race -count=1 ./internal/core/services -run 'CertAlertPaging|CapacityPaging'
go test -race -count=1 ./internal/adapters/probe -run '^Test(CurrentSnapshotWithoutNewCapacitySamples|ConditionWireRoundTrip)$'
go test -race -count=1 ./internal/adapters/repository/edge -run '^TestEdge(FailingSiteWithExpiringCertificate|BothCapacityChecksChangeTogether|CapacityAlertChangesAfterSettingsSave|UpsideDownDatabaseWithCapacityWarning|TypeChangeRetiresCapacityState|WaitingAlertKindTurnedOff)$'

# Destructive repository fixtures: use ONLY an owned disposable MariaDB database.
: "${TEST_MARIADB_DSN:?Set an owned disposable MariaDB test database}"
go test -race -count=1 -v ./internal/adapters/repository -run '^TestProbeCapacityStateAcceptance$'
```

The last one needs both engines, with no skips. When you change this path, also run a
real hub and probe for at least 45 seconds with a database monitor that has a session or
storage check. The probe sends a snapshot every 15 seconds and must stay online. Repeat it
with the database stopped and in a maintenance window.

An alert that was dropped before it was sent has to be raised again while its problem
lasts, once and only for its own channel. The hub must also keep accepting the rest of a
probe's history when it refuses one delivery report:

```sh
go test -race -count=1 ./internal/core/services -run 'CertAlertPaging|CapacityPaging|TestAccessReplayDelivery'
go test -race -count=1 ./internal/adapters/repository/edge -run '^TestEdge(AlertDropped|Dropped|Cleanup|CheckWithThousands|CapacityAlertWaits|UnknownHealth|StreamReset|MigrationRemoves)'

# Destructive repository fixtures: use ONLY an owned disposable MariaDB database.
: "${TEST_MARIADB_DSN:?Set an owned disposable MariaDB test database}"
go test -race -count=1 -v ./internal/adapters/repository -run '^(TestLocalDeliveryDroppedAlertIsRaisedAgain|TestLocalDeliveryContract|TestProbeReplayAcceptance)$'
```

The repository tests need both engines, with no skips. When you change this path, also run
a real hub and probe. Let the first send of an outage alert fail, start a maintenance
window before the retry and end it again. Expect one alert once the monitor's retries have
failed again, for a monitor on the hub and for one on the probe.

### Late and missing alerts

An alert must not wait for another channel, for the database's clock or for a settings
save. It must stay due until a channel could be told:

```sh
go test -race -count=1 ./internal/core/services -run '^Test(DeliveryConsumer|CertificateAlert|GroupAlert)_'
go test -race -count=1 ./internal/adapters/repository/edge -run '^TestEdgeCertificateAlert'

# Destructive repository fixtures: use ONLY an owned disposable MariaDB database.
: "${TEST_MARIADB_DSN:?Set an owned disposable MariaDB test database}"
go test -race -count=1 -v ./internal/adapters/repository -run '^(TestLocalDelivery(WithOtherDatabaseClock|HangingChannelDelaysOnlyItself|BurstLetsSavesIn|AcknowledgedWhileSending|WhileSettings(AreSaved|KeepChanging)|OpensAppliedRevisionsOnce|SurvivesConfigChurn)|TestHubOutageWithoutActiveChannelStaysDue|TestDeliveryOutboxContract|TestDeliveryFinishLockOrder|TestProbeReplayAcceptance)$'
```

The repository tests need both engines, with no skips. The clock test gives its MariaDB
sessions a clock that is ten minutes or 200 milliseconds off. When you change this path,
also run a real hub with remote probes set up. Take down several monitors that share a
working channel and one that never answers. The working channel must get every alert
within a few seconds of the check, also while a script adds, changes or deletes another
monitor or links a channel several times per second. No change or deletion may fail, and
none may wait for the last alert.

### Settings saved while checks run

On a hub with remote probes set up, a check result must be stored although somebody saved
settings during the check, unless the monitor is now checked in another way. The same holds
on a remote probe. A save must not fail because the hub stores a result, sends an alert or
applies other settings at that moment:

```sh
go test -race -count=1 ./internal/core/domain -run '^TestCheckDigest'
go test -race -count=1 ./internal/core/services -run '^Test(LocalHeartbeat|Record|ResultsOfAMonitor|EdgeRecording)'
go test -race -count=1 ./internal/adapters/scheduler -run '^Test(Edge|TickWaitsForSavedSettings)'

# Destructive repository fixtures: use ONLY an owned disposable MariaDB database.
: "${TEST_MARIADB_DSN:?Set an owned disposable MariaDB test database}"
go test -race -count=1 -v ./internal/adapters/repository -run '^(TestResultAfterASettingsChange|TestResultWaitsForSavedSettings|TestResultReadsItsSettingsAgain|TestSlowChecksAreStoredWhileSettingsChange|TestNewRevisionIsOpenedOnce|TestSettingsAreSavedAfterADeadlock|TestFolderIsDeletedWhile.*|TestResultsAndSettingsLockInTheSameOrder|TestMonitorIs(Added|Saved)While.*)$'
```

The first five repository tests need both engines. The others need MariaDB, because SQLite
has one writer at a time. When you change this path, also run a real hub on MariaDB with
remote probes set up. Let one check take longer than the pause between two saves, and let
several people add, change and delete monitors, channels and policies at the same time.
Every finished check must be stored, and no save may fail. On a hub with hundreds of
monitors, a script that saves without any pause still keeps new checks and alerts waiting:
they need settings that are saved and applied. They have to go on a few seconds after its
last save.

### Probe connection alerts and the alert queue

An alert about a lost probe must stay due while it had no channel to go to, and it must use
the settings that are saved now, not the ones the lost probe has. The hub must not walk through
its finished alerts, and it deletes them after 7 days, except the ones that tell whether
somebody knows about an open outage:

```sh
go test -race -count=1 ./internal/core/services -run 'ProbeWatchdog'
go test -race -count=1 ./internal/adapters/repository/edge -run 'EdgeWatchdog'
go test -race -count=1 ./internal/bootstrap -run '^TestProbeCleanupLoop$'

# Destructive repository fixtures: use ONLY an owned disposable MariaDB database.
: "${TEST_MARIADB_DSN:?Set an owned disposable MariaDB test database}"
go test -race -count=1 -v ./internal/adapters/repository -run '^(TestHubWatchdog.*|TestFinishedDeliveriesAreDeleted|TestCleanup.*|TestDeliveriesAreFoundWithTheirIndex|TestDeliveryQueueCleanupMigration)$'
```

The repository tests need both engines, with no skips. When you change this path, also stop
a real probe while the channel for its connection alerts is off, and turn the channel on
again. The alert has to arrive within a minute, although the probe is still away.

### Maintenance windows, slow channels and old settings copies

A repair during a maintenance window has to end the outage. A channel that hangs or fails must
not delay or repeat other alerts. The cleanup must keep every settings copy that an alert or a
probe still needs:

```sh
go test -race -count=1 ./internal/core/services -run 'OutageThroughMaintenance|RepairInMaintenance|TestEscalation|Condition|OldRecovery|CapacityPaging'
go test -race -count=1 ./internal/adapters/repository/edge -run '^TestEdge(ReplacedChannel|OldRecovery)'

# Destructive repository fixtures: use ONLY an owned disposable MariaDB database.
: "${TEST_MARIADB_DSN:?Set an owned disposable MariaDB test database}"
go test -race -count=1 -v ./internal/adapters/repository -run '^Test(EscalationContract_.*|LastConfirmedHeartbeat|Hub(OutageThroughMaintenance|ReplacedChannel.*|OldRecovery.*|OutageWithoutActiveChannel.*)|UnusedConfigurations.*|ManyUnusedConfigurations.*|WaitingAlertAfterTheConfigCleanup|ConfigurationsOfARemoteProbe|ConfigCleanupAfterADeadlock)$'
```

The repository tests need both engines. `web/tests/e2e/07-outage-alerts.spec.ts` plays the same
outages on a real hub, with and without remote probes, and looks at what a channel receives.

### API key last use

```sh
go test -race -count=1 -v -run '^TestAPIKeyLastUsed$' ./internal/adapters/http/middleware
# Destructive repository fixtures: use ONLY an owned disposable MariaDB database.
: "${TEST_MARIADB_DSN:?Set an owned disposable MariaDB test database}"
go test -race -count=1 -v -run '^TestAPIKeyLastUsedContract$' ./internal/adapters/repository
```

The middleware test requires that a request refused for scope records
nothing, an accepted one exactly one write, repeat requests within the
minute no write at all, and a due request a new one. A failing write must
not refuse the request. On **each** engine the contract requires
`NeverUsedIsNull`, `FirstUse` (a sub-second UTC+7 instant stored as its
UTC second), `WithinInterval`, `NeverBackward` (a ten-minute-slow clock),
`AfterInterval`, `MissingKey` and `ProductionMiddleware`. Later calls
alternate zones, as differently configured replicas would. The MariaDB gate
requires all seven. The scoped-access browser test checks that the
admin's key list shows the key's last use after an accepted read.

### MCP key automation storage (P02)

```sh
go test -race -count=1 -run 'Automation|SamePrivileges|OperationID|Pilot|Proposal' ./internal/core/domain
go test -race -count=1 -run '^TestAutomationApproval' ./internal/core/services
# Destructive repository fixtures: use ONLY an owned disposable MariaDB database.
: "${TEST_MARIADB_DSN:?Set an owned disposable MariaDB test database}"
go test -race -count=1 -v -run '^TestAutomationJournalContract$' ./internal/adapters/repository
```

The domain tests pin intent validation, the operation ID shape, both
digests (every binding changes them; the request ID and state do not) and
`SamePrivileges`, which fails when a new boolean capability is added to
`User` without a decision. On **each** engine the contract requires
`EnrollmentInvariants`, `PrepareAndReplay`, `PrepareNeedsLiveEnrollment`,
`PrivilegeChangeEndsAutomation`, `CancelExpireAndPrune`, `ConcurrentPrepare`,
`RevokeEnrollment`, `ChallengeLifecycle`, `ChallengeBindings`,
`ConcurrentConsume`, `ApplyCreate`, `ApplyRefusals`,
`ApplyRollsBackWithoutAudit`, `ConcurrentApply`, `EnrolledKeyLifecycle`,
`EnrolledKeyRefusals`, `PlanLimits` and `JournalMigration`, and on MariaDB also
`ApplyAfterDeadlock`; the MariaDB gate requires all of them. `PlanLimits` requires a key to stop at 10 plans waiting
for approval and 60 new plans an hour, never to refuse a replay, and to count
each key separately. The enrolled-key cases require one owner passkey challenge, answered
on another replica, to store exactly one new key with its enrollment, a replay
to store nothing, and every refusal (other session, other owner, stale
privileges, over-long lifetime, expired challenge, a key that is not new, a
disabled owner) to leave no key and, where the challenge matched, the
challenge unspent. The apply cases require one approved plan
to create exactly one paused HTTP monitor with its local assignment, only the
owner's active default notifications, the creator grant, a settled plan with
its receipt, a spent challenge and an audit record that outlives pruning; a
repeat to create nothing; every refusal (other approver, key deactivated,
narrowed or expired, enrollment revoked, capability changed, plan expired or
canceled, folder deleted, other session or plan digest, expired or spent challenge, disabled
owner, non-admin under the pilot) to leave no effect; a failed audit write
to roll everything back; and two concurrent approvals to commit once. The challenge cases require a challenge to last at most 60 seconds
and never past its plan, to be spent once across replicas, to be refused for
another owner, session, plan digest or challenge, and to die with a settled
or invalidated plan. Nothing calls this storage from a route or tool, so no
credential gains a power from it.

### MCP key plan approval with a passkey (P02)

```sh
go test -race -count=1 -run '^TestWebAuthnProvider_Approval$' ./internal/adapters/auth
go test -race -count=1 -run '^TestAutomationApproval' ./internal/core/services
```

The adapter test signs real ES256 assertions with a software passkey. It
requires approval options to demand user verification and to embed the
returned challenge, accepts a verified answer, and refuses presence without
verification, an answer to another challenge, another key's signature and a
malformed answer. The service tests require the stored challenge to bind the
plan digest, the session token's digest and the challenge's digest, refuse an
owner without a passkey, an inactive owner, a settled or expired plan,
another owner's plan, a missing session, an unconfigured relying party, a
failed assertion and another user's passkey, and never spend a challenge.


Run only on an **owned disposable MariaDB database**: the fixture resets
tables and exercises down/up migrations.

```sh
: "${TEST_MARIADB_DSN:?Set an owned disposable MariaDB test database}"
go test -race -count=1 -v -run '^TestMCPOAuthDecisionContract$' ./internal/adapters/repository
```

Require all eight decision cases on **each** of SQLite and MariaDB: `ApproveAndExchange`,
`DenyAndReplay`, `ConcurrentDecisions`, `FailedInsert`, `DeadlineAndOwner`,
`PruneDecisions`, `BrowserChoice`, and `DecisionMigration`. Different active users on separate
pools must not both claim one request. Verify the winning code can be exchanged,
denial issues nothing, code insertion failure rolls back consumption, and
deleting the owner or pruning a pending code cannot reopen a request.
`BrowserChoice` uses two Echo test routers, independent pools and real
session middleware. Check both choices, switched users, replay from a
second review and a copied cookie, then exchange only the approved code
through the service and verify the resulting read-only principal.

### MCP OAuth retention and rotation budget

Use an **owned disposable database only**; these fixtures reset tables.
The repository suite also tests down/up migrations with the code-grant suite.

```sh
go test -race -count=1 -run '^TestMCPRefreshSchedule$' ./internal/core/domain
: "${TEST_MARIADB_DSN:?Set an owned disposable MariaDB test database}"
go test -race -count=1 -v -run '^TestMCPOAuth(Retention|CodeGrant)Contract$' ./internal/adapters/repository
```

Require `RotationBudget`, `BudgetRollback`, `PruneLifecycle`, and `PruneBounds`
on **both** engines, in addition to the code-grant cases below. Check separate
pools and restarts against one budget, replay when throttled, rollback of a
failed rotation, and independent cleanup batches. An expired access token
must not cost an issued grant its refresh or replay protection.

### MCP OAuth code and grant storage

These are internal service and repository contracts, not a browser login test.
The database fixture resets tables and exercises a down/up migration. Use
**only an owned, disposable MariaDB database**.

```sh
go test -race -count=1 -run '^TestMCPOAuth' ./internal/core/services
: "${TEST_MARIADB_DSN:?Set an owned disposable MariaDB test database}"
go test -race -count=1 -v -run '^TestMCPOAuthCodeGrantContract$' ./internal/adapters/repository
```

Require all 15 named cases on **each** of SQLite and MariaDB:
`BindingAndReplay`, `ConcurrentRedemption`, `FailedActivation`,
`ExpiryAndOwner`, `MigrationDownUp`, `RefreshReplay`, `ConcurrentRefresh`,
`RefreshRollback`, `RefreshDeadlines`, `RefreshMigration`, `LiveAccess`,
`AccessDeadlines`, `LiveOwner`, `OwnerRevocation`, and `RevokeVersusRefresh`.
The shard gate requires the MariaDB leaves explicitly.

Two independent pools must produce one
successful exchange and one denial; the proven replay revokes the winner.
A wrong verifier must leave the grant unchanged. The uniqueness failure
must leave the original code usable. A refresh history collision must roll
back both replacement digests. Replay two generations back must revoke the
current grant without affecting an unrelated one. Verify the absolute
deadline, owner deactivation, cascade cleanup, backfill and downgrade
revocation. A rotated, expired or revoked credential must fail both a new
lookup and the original in-flight recheck. Another owner (even an admin)
cannot revoke the grant. Racing refresh with owner revocation must leave
neither generation usable, regardless of which operation committed first.
No skipped engine counts as a pass.

### MCP OAuth connected applications

Use an **owned disposable database only**; these fixtures reset tables.

```sh
go test -race -count=1 -run '^TestMCPOAuthApplications$' ./internal/core/services
: "${TEST_MARIADB_DSN:?Set an owned disposable MariaDB test database}"
go test -race -count=1 -v -run '^TestMCPOAuthApplicationsContract$' ./internal/adapters/repository
```

Require `OwnedPage`, `RevokeSession` and `StaleRegistration` on **each**
engine. Exercise the session middleware, closed response shape, cursor
continuation across an insert, refreshable grants with expired access,
admin isolation, origin checks, and revocation after a callback change.
Check that the previous in-flight read and refresh both stop working on a
separate pool, while a second grant for the same client stays usable.
This is not public OAuth endpoint or bearer-transport acceptance.

The settings section has its own tests (rebuild the frontend first; the
Playwright server serves `web/dist`):

```sh
cd web && bun test src/lib/oauth/applications.test.ts
bun run build && bun run test:e2e e2e/15-connected-apps.spec.ts
```

The unit tests pin canonical int64 grant IDs, strict page parsing (name and
scope only together, strictly descending IDs below the cursor, and a cursor
only on a full page and equal to its last ID), and the status mapping. They
also check one GET or DELETE per call, with no request for a malformed ID.
The browser spec's first case runs against the real server: the probe gets
404 and settings shows no section and no jump-nav entry. The others stub
just the list and revoke endpoints. They check paging by the exact cursor,
the "no longer configured" row, that cancelling sends nothing, and that one
confirmed disconnect removes only that connection. They also check that an
unclear answer keeps the row and sends no second request until the user
retries, and that the retry treats a 404 as already disconnected.

### MCP OAuth grant activity

Use an **owned disposable database only**; these fixtures reset tables.

```sh
go test -race -count=1 -run '^TestMCPOAuth(AccessRecheck|Applications)$' ./internal/core/services
: "${TEST_MARIADB_DSN:?Set an owned disposable MariaDB test database}"
go test -race -count=1 -v -run '^TestMCPOAuth(Activity|Applications|CodeGrant)Contract$' ./internal/adapters/repository
```

Require `NoInferredUse`, `RecordedUse`, `OwnerLockOrder`,
`ConcurrentRefresh` and `ActivityMigration` on **each** engine. Only an
accepted, current access token records use: issuance, refresh, expiry,
revocation, a superseded token, an inactive owner and a pending code must
leave `last_used_at` null. Check database time bounds, the 60-second write
interval, no rewind after a backward clock, the listing and a down/up
migration without backfill. The service test requires one record per
acceptance, none from the recheck, and denial when the write fails.

`OwnerLockOrder` is the regression guard for an InnoDB deadlock (`Error
1213`) between recording and refresh. A lock-free update reproduced it
only after hundreds of races, so repetition cannot guard it. The case holds
the owner row and requires a due write to wait. SQLite serializes all
writers and cannot distinguish the orders; only the MariaDB leaf counts.

### MCP OAuth configuration and cleanup

```sh
go test -race -count=1 -v -run 'MCPOAuth' ./internal/bootstrap
```

`TestLoadConfigMCPOAuth` drives `LoadConfig` through the environment. OAuth
is off by default and needs nothing else to stay off. A registry is
validated as soon as `MCP_OAUTH_CLIENTS` is set: it needs an https
`PUBLIC_URL` and a well-formed document. A complete, valid configuration
turns OAuth on; without `TRUSTED_PROXY_CIDRS` it is refused, since Phoenix
would never see HTTPS.
The parser and origin tests pin the accepted shapes: unknown fields, null
entries, trailing data, size and count are rejected, and host case and a
default port are normalized.

The apps Phoenix knows are covered by `TestMCPOAuthKnownApp*`
(`internal/core/services`): the exact callbacks each one uses, lookalikes that
must be refused, and a whole sign-in on a port chosen by the app. Before a
release that changes them, connect the real tools: they can change what they send.

`TestNewMCPOAuthRuntime` builds the runtime as `run.go` does and mounts it
in the production router. Discovery and an authorization redirect must work
through the trusted proxy, and the same HTTPS claim from another peer must
get 403. A weak browser key must be refused.

`TestMCPOAuthCleanupLoop` checks that cleanup survives failed passes,
logging one warning each. It waits a full interval before its first pass
and stops with its context. The prune itself is covered by
`PruneLifecycle` and `PruneBounds` in the retention contract.

### MCP OAuth enablement

```sh
go test -race -count=1 -v -run '^TestMCPOAuthRoutesOff$' ./internal/adapters/http
go test -race -count=1 -v -run '^TestMCPOAuth(Token|Authorize)Admission$' ./internal/adapters/http/middleware
python3 -B scripts/test-helm-mcp-oauth.py
# Destructive repository fixtures: use ONLY an owned disposable MariaDB database.
: "${TEST_MARIADB_DSN:?Set an owned disposable MariaDB test database}"
go test -race -count=1 -v -run '^TestMCPOAuthEnablement$' ./internal/adapters/repository
```

`TestMCPOAuthRoutesOff` checks that with OAuth off, the three metadata
paths, `GET /oauth/authorize` and `POST /oauth/token` answer a bare 404
from their own routes rather than the SPA shell. The session APIs the
consent page and the Connected apps section probe must answer 404 or 405
to a signed-in user, so both stay hidden. Routes passed without the bearer
check stay off too.

`TestMCPOAuthEnablement` mounts OAuth in the production router as bootstrap
does, behind a trusted TLS-terminating proxy, on two replicas with separate
database handles. Each step runs on a different replica from the one before.
On **each** engine require:
- `Discovery`: both metadata documents, and the resource-metadata challenge
  on an unauthenticated `/api/mcp` call.
- `ConsentAndExchange`: authorize, review, allow, then exchange the code.
- `BearerAcrossReplicas`: `phoenix_whoami` reports the OAuth caller on both
  replicas, and the owner's visibility applies.
- `ConnectedApplications`: the session lists the connection, with its
  recorded use. The OAuth token and an API key can neither list nor revoke
  it.
- `RevocationEverywhere`: after a session revokes it, the access token gets
  `invalid_token` on the other replica and the refresh token `invalid_grant`.
- `Admission`: 30 token requests and 30 authorizations per client IP, as the
  proxy reports it, then 429; each budget is separate.

The MariaDB gate requires all six. The Helm test renders `mcpOAuth` and
requires `MCP_OAUTH_ENABLED` only in the pods that serve the API. Render
must fail without an https `config.publicUrl` or `TRUSTED_PROXY_CIDRS`, or with
an unknown client field. Without clients, the known apps are allowed.

### MCP OAuth token endpoint

```sh
go test -race -count=1 -v -run '^TestMCPOAuthTokenHTTP$' ./internal/adapters/http/handlers
go test -race -count=1 -v -run '^TestMCPOAuthTokenAdmission$' ./internal/adapters/http/middleware
# Destructive repository fixtures: use ONLY an owned disposable MariaDB database.
: "${TEST_MARIADB_DSN:?Set an owned disposable MariaDB test database}"
go test -race -count=1 -v -run '^TestMCPOAuthDecisionContract$' ./internal/adapters/repository
```

The handler test proves every malformed request is rejected before storage:
- a query string, or a wrong or repeated content type or charset
- content encoding, an oversized body or too many parameters
- a semicolon separator, or a duplicate parameter (also after
  percent-decoding)
- client authentication of any kind
- a missing or empty required field, or an unsupported grant

It also checks the HTTPS and host checks for both direct TLS and a trusted
proxy, the exact success and error shapes, and that `invalid_grant`, 503
and 429 come with `Retry-After` only for the rotation budget.

The admission test checks that failures also spend the per-IP budget, and
that a forwarded header from an untrusted peer cannot move it.

`TokenTransport` runs the whole flow over HTTP on two replicas: authorize,
consent, exchange and refresh. It requires that a code works once on either
replica, and that rotation supersedes the old pair. Replaying the spent
code, or reusing a superseded refresh token, must revoke the grant's newest
pair. The fourth rotation in a burst gets 429 with `Retry-After` and leaves
the token current. The MariaDB gate requires this case.

### MCP OAuth discovery metadata

```sh
go test -race -count=1 -v -run '^TestMCPOAuthDiscoveryHTTP$' ./internal/adapters/http/handlers
```

The test mounts discovery, authorize and token at the exported paths. It
compares both metadata documents field for field, with a hostile `Host`,
`X-Forwarded-Host` and `X-Forwarded-Proto` that must change nothing. It
then follows the advertised endpoints: S256 and `mcp:read` are accepted,
and `plain` PKCE, another scope, client authentication and unadvertised
grants are refused. Advertising `plain` or an extra grant, or taking the
issuer from the request, fails it.

### MCP OAuth bearer access at `/api/mcp`

```sh
go test -race -count=1 -v -run '^TestMCPCredential$' ./internal/adapters/http/middleware
go test -race -count=1 -v -run '^TestOAuthPrincipalIsReadOnly$' ./internal/adapters/mcp
# Destructive repository fixtures: use ONLY an owned disposable MariaDB database.
: "${TEST_MARIADB_DSN:?Set an owned disposable MariaDB test database}"
go test -race -count=1 -v -run '^TestMCPOAuthBearerContract$' ./internal/adapters/repository
```

The middleware test checks that without OAuth wired nothing changes, and
that with it every 401 carries the resource-metadata challenge. A valid
token sets only the OAuth caller, never the session user or key. A refused
token gets `invalid_token`, storage failure 503, a second credential 400,
and a cross-origin browser request 403 without touching storage.

The MCP test compares an admin's OAuth tool list with the same admin's
full-scope key: the admin tools, extensions and the incident list must be
missing for OAuth. `phoenix_whoami` must show kind `oauth` with no
extension grants. A recheck that fails after the tool ran must return 401
or 503 with none of the tool's answer, and a request claiming two principal
kinds is refused.

`TestMCPOAuthBearerContract` goes through the production router on two
replicas with separate database handles. On **each** engine require
`ReadOnlyTools`, `LiveVisibility` (a withdrawn grant hides the monitor on
the next call), `FailedRefreshKeepsToken`, `RefreshSupersedes`,
`ReplayRevokesEverywhere`, `OwnerRevocation`, `SessionAndKeyUnchanged` and
`InactiveOwner`. The MariaDB gate requires all eight.

### MCP OAuth browser handoff

```sh
go test -race -count=1 -v -run '^Test(MCPOAuthBrowserHandoff|MCPOAuthBrowserDecision|MCPOAuthBrowserHTTP|ExtensionTicketHTTP)$' \
  ./internal/core/services ./internal/adapters/http/handlers
```

Require all four named passes. The service tests use independent replicas
and a controlled clock to check cookie integrity, expiry, changed registration,
audience, account, session and replacement requests. The HTTP fixture uses
real Phoenix login and session middleware. Assert the fixed redirect, proxy
trust boundary, host-only cookie, duplicate/malformed query rejection,
same-origin review, no private state in the response, and denial after account
deactivation. Check that malformed or duplicate decision fields, a stale
review and storage errors cannot release a callback. The extension test
protects the shared HTTPS check. These checks do not exercise a public
token endpoint, MCP bearer access or discovery.

The consent page has its own tests:

```sh
cd web && bun test src/lib/oauth && bun run test:e2e e2e/14-oauth-consent.spec.ts
```

The unit tests pin the single continuation, the SSO marker's lifetime and
format, strict review parsing, status mapping (5xx and network failures are
"unknown", never retried), the callback-prefix check, the exact decision body
and the four permission spellings. The browser spec runs against a real server. Its first case proves
sign-in returns only to `/oauth/consent` and that the server still reports
the endpoints as not enabled. The others stub just the two consent endpoints.
They check one exact decision, no resend after an unclear answer, expiry,
another tab's account change, and that an administrator's extra permissions
start unticked and are sent only when ticked.

What each permission allows is tested in Go:

```sh
go test -race -count=1 -run 'MCPOAuth|Enrollment|Enrolled|Catalog' \
  ./internal/core/domain ./internal/core/services ./internal/adapters/mcp
```

Require that an account that is not an administrator is never offered or given
more than `mcp:read`, that losing the administrator role removes the extra
tools at once, and that `phoenix_set_extension_access` is never available to a
connected app.

### TOTP replay protection (#123, migration 090)

The service tests pin reuse across tickets, `LoginWith2FA`, the enrolment code,
older steps after a newer one, rotation during a ticket, stale profile updates,
deactivation, storage failure (no session; the step stays usable), re-enrolment,
and disabling 2FA: a missing, wrong or already-consumed code is refused and a fresh
one is required (`TestDisableTOTP_RequiresAFreshCodeAndConsumesIt`). The handler test
`TestAuthHandlers_Disable2FA_RequiresAFreshCode` drives `/api/auth/disable-2fa` with
real TOTP codes: no code (400), wrong code, the enrolment code and a wrong password
(401, 2FA stays on), then password plus a fresh code (200).
The repository contract runs two or more independent connection pools (separate
hubs, or one hub before and after a restart) against one real database.

```sh
go test -race -count=1 ./internal/adapters/auth ./internal/core/services ./internal/adapters/http/handlers -run 'TOTP|2FA'

# Destructive repository fixtures: use ONLY an owned disposable MariaDB database.
: "${TEST_MARIADB_DSN:?Set an owned disposable MariaDB test database}"
go test -race -count=1 -json ./internal/adapters/repository -run '^TestTOTPReplayContract$'
```

Require all **18 scenario leaves** (9 SQLite, 9 MariaDB), with no engine skips.
The 9 MariaDB leaves are in `REQUIRED` in `scripts/m6_dual_engine_gate.py`, so the
`mariadb-contract` CI job fails if any of them is skipped or missing.

### Factor-management step-up

`TestFactorManagementPasswordProofProtectsTOTPRotation` asserts that a bearer
session, wrong password, missing current TOTP, cross-user ticket, and replayed
ticket cannot rotate TOTP. `TestFactorManagementTicketExpiresBeforeMutation`
pins expiry without changing credential state.
`TestPasskey_FactorManagementProofIsPurposeBoundAndSingleUse` asserts that a
login assertion challenge cannot mint factor-management authority, while an
existing passkey can authorize one registration. The handler contract
`TestAuthHandlers_FactorMutationsRequireRecentProof` covers the HTTP boundary
for session-only TOTP setup and passkey enrollment. The dual-engine TOTP
contract issues a ticket through one connection and consumes it through
another, covering the shared database replay fence used by multiple hubs.

### Aggregate delivery restart recovery (#213)

Use a disposable MariaDB database (repository fixtures delete data), never a
production DSN. The same tests exercise SQLite and MariaDB:

```bash
: "${TEST_MARIADB_DSN:?Set a disposable MariaDB test database}"
go test -race -count=1 -json ./internal/adapters/repository \
  -run 'TestOperativeAggregate(Restart|ReceiptLoss|BoundedRetry)$'
```

Require all ten `TestOperativeAggregateRestart/mariadb/*` cases, both
`TestOperativeAggregateReceiptLoss/mariadb/*` cases and
`TestOperativeAggregateBoundedRetry/mariadb` to pass, with zero MariaDB skips. The dual-engine gate requires these exact leaves. They cover unknown and
successful provider outcomes with a lost queue receipt, pre-I/O retry controls,
explicit bounded retry, drained work, recovery after an unknown DOWN, live
budgets, concurrent cold consumers, unrelated channel progress and stale fences.
The journal deliberately retains unfinished grants; `provider_outcome_unknown`
is a terminal queue decision, not a fabricated provider completion. This is
persistence-boundary fault injection, not the four-probe process-kill UAT run.

The separate [2026-11-04 four-region AWS campaign](multi-region/M7_ISSUE213_AWS_VERIFICATION_2026-11-04.md)
verified original-delivery terminality, no same-delivery replay, honest provider
history and later-monitor cutover progress on merged #214. It also reproduced
restart-driven incident closure/re-paging: the original incident drained without
recovery, and a replacement incident sent another DOWN for the same outage.
A green queue-regression or CI gate does not establish incident continuity
across a restart-driven evidence drain; #216 addresses that failure below.

### Aggregate claims under snapshot isolation

```bash
: "${TEST_MARIADB_DSN:?Set a disposable MariaDB test database}"
go test -race -count=1 ./internal/adapters/repository -run 'TestAggregateClaim'
```

`TestAggregateClaimSnapshotConflict/mariadb` needs a server that enforces
`innodb_snapshot_isolation`: the CI and chart image `mariadb:11` (11.8) does,
11.4 does not, and the test skips there. One due delivery is claimed 300 times
while eight unpaced writers keep changing the 63 leased deliveries the claim
never takes; it counts only rows actually changed, since rewriting an equal value
is not churn. The claim that locked through a full-table scan failed 41–57 of the
300. Now every claim must succeed, raise the attempt exactly once, and leave the
leased rows untouched. The other three run on both engines:
`SkipsInFlight` puts 21 deliveries with live grants ahead of a free one, which
must still be claimed; `RechecksUnderLock` hands the locked phase a stale choice
through `ClaimAggregateCandidatesForTest` and expects nothing from it, not even
an earlier unlisted delivery; `ConcurrentWorkers` starts eight claims at once,
three times, and each must lease a distinct delivery. The MariaDB gate requires
all four MariaDB leaves.

`TestOperativeSessionLapse` (#213, #221, #222) runs on both engines: an ACTIVE barrier
holds through an expired lease, a session the hub released on disconnect,
failed reconnect attempts, or a not-yet-re-attested reconnect within grace, and drains past
`operativeSessionLapseGrace` (including when a newer connected generation never re-attests capability), on a released session with no recorded contact,
or on withdrawn capability, while reconnect resets backed-off `delivery.resume` commands so a draining barrier releases promptly. The dual-engine gate requires all eleven
`TestOperativeSessionLapse/mariadb/*` leaves and all five `TestOperativeCutoverDeadline/mariadb/*` leaves (including `StalledPreparingDrains` for #217):

```bash
: "${TEST_MARIADB_DSN:?Set a disposable MariaDB test database}"
go test -race -count=1 ./internal/adapters/repository -run 'TestOperative(SessionLapse|CutoverDeadline)$'
```

`TestOperativeStreamResetResume` (#228) drives a barrier member through the
real hub stream reset (prepare, operator receipt, reconnect, confirmation), then
dispatches and confirms its `delivery.resume` through the production
`ProbeCommandService`. It covers both orderings: a resume queued before
activation (canceled with the retired stream, then reissued at once on the new
stream) and one issued after activation (queued on the new stream directly). In
both, the dispatched payload must still name the stored barrier tuple, including
the retired stream that the edge gate authenticates, and the barrier must
release. The dual-engine gate requires both `TestOperativeStreamResetResume/mariadb/*`
leaves:

```bash
: "${TEST_MARIADB_DSN:?Set a disposable MariaDB test database}"
go test -race -count=1 ./internal/adapters/repository -run 'TestOperativeStreamResetResume$'
```

### M8 Docker install (migration 089)

See [Docker install](multi-region/M8_DOCKER_INSTALL.md).
- **Gate.** The 32 `TestM8DockerHostActions/mariadb/…` leaves are part of the
  `m8-stage-authorization` scope, which now requires 324 leaves.
- **AWS.** On AWS, `scripts/m8_aws_matrix.py <run_dir> <run_id> <arm64_ip> <amd64_ip> docker-preflight`
  must run before Docker is installed. `… docker` then runs the Docker cases. It needs:
  - `<run_dir>/image_pin.json`;
  - the OCI layout `artifacts/uptime-phoenix-probe_<version>_oci/blobs/sha256/…`.

```sh
go test -race -count=1 ./internal/adapters/provisioning -run 'Docker|ImageCache|OpenProbeImageLayout'
go test -race -count=1 ./internal/bootstrap -run 'Docker|ImagePayload|HostAction'
go test -race -count=1 -timeout 1800s ./internal/adapters/repository -run '^TestM8DockerHostActions$'
```

### M8 install cleanup (migration 088)

See [cleanup](multi-region/M8_CLEANUP.md). Its 77 MariaDB leaves
(`TestM8InstallCleanup/mariadb/…`) are part of the `m8-stage-authorization` scope.
That scope now requires 292 MariaDB leaves and runs `go test` with a 1800 s timeout.

```sh
go test -race -count=1 -timeout 1800s ./internal/adapters/repository -run '^TestM8InstallCleanup'
go test -race -count=1 ./internal/adapters/provisioning -run 'Cleanup'
go test -race -count=1 ./internal/core/services -run 'ProbeCleanup'
go test -race -count=1 ./internal/adapters/http/handlers -run 'ProbeCleanup'
go test -race -count=1 ./internal/bootstrap -run 'TestProbeInstallAPI'
```

### M8 host-authorized systemd actions (data_directory, unit_file, service)

See [the host-action record](multi-region/M8_HOST_ACTIONS.md). Migration `086` adds
`probe_host_action_admissions`; its 72 MariaDB leaves are part of the
`m8-stage-authorization` gate scope above and need a real disposable MariaDB.

```sh
go test -race -count=1 -timeout 900s ./internal/adapters/repository -run '^TestM8HostAction(Authorization|AdmissionSchema)$'
go test -race -count=1 ./internal/core/domain ./internal/adapters/provisioning -run 'HostAction|ProbeSystemdUnit|ProbeInstallExecutor|ApplyProbe'
go test -race -count=1 ./internal/bootstrap -run 'HostAction|AuthorizedProbeDispatch'
python3 -B -m unittest scripts/test_m8_aws_acceptance.py
```

The full unsharded repository package now needs `-timeout 3600s` (or run sharded via `scripts/repository_test_shards.py --count 6`, as CI does with `-timeout 40m` per shard).

**Bounded load driver (`single-probe-N`, #270).** `scripts/bounded_load_driver.py` is a paced,
fail-fast driver with allowlisted per-request evidence and an unpaced 429 control. See
[scripts/BOUNDED_LOAD_DRIVER.md](../scripts/BOUNDED_LOAD_DRIVER.md). Its offline tests use a
loopback fake hub: `make bounded-load-driver-test`.

**M6 load-window analyzer.** `scripts/m6_load_analyzer.py` scores heartbeat completeness
against the observed per-pair cadence (capped at 1.1 × configured, exact and 1 ms-near duplicates counted once).
See [scripts/M6_LOAD_ANALYZER.md](../scripts/M6_LOAD_ANALYZER.md). Offline tests:
`make m6-load-analyzer-test`. CI's `backend` job and `make gate-full` run both this and
`make bounded-load-driver-test`.

**M8 acceptance matrix (AWS, operator-approved only).**
- **Run.** `python3 -B scripts/m8_aws_matrix.py <run_dir> <run_id> <arm64_ip> <amd64_ip>`
  drives every §11 case through a locally running hub's REST API.
- **Hosts.** First prepare each host with the helper, the stage-authority public key
  and the restricted staging key. Either use the one-time password
  [host bootstrap](multi-region/M8_HOST_BOOTSTRAP.md) (`POST /api/probe-host-bootstraps`)
  or do it by hand as root:

  ```sh
  install -o root -g root -m 0755 phoenix-probe-admin /usr/local/bin/phoenix-probe-admin
  install -d -o root -g root -m 0755 /etc/phoenix-probe
  install -o root -g root -m 0644 stage-authority.pub /etc/phoenix-probe/stage-authority.pub
  printf 'restrict,command="/usr/local/bin/phoenix-probe-admin authorized-dispatch" %s\n' "$(cat staging_key.pub)" > /root/.ssh/authorized_keys
  chmod 0600 /root/.ssh/authorized_keys
  ```
- **Run directory.** `<run_dir>` holds:
  - the hub's `admin.password` and `hub.db`;
  - `staging_key`, plus an `unauthorized_key` that root does not accept;
  - `artifacts/` with the pinned probe releases (version `0.9.2-m8matrix`).
- **Output.** It prints one JSON line per case and exits nonzero on any failure.
- **Hub requirement.** The hub must reach 8443 on the hosts.
- **Operator IP.** If your public IP rotates mid-run, update the run's tagged security
  group to the new /32.

**Real-host acceptance (AWS, operator-approved only).** `scripts/m8_aws_acceptance.py`
runs `plan` (offline; prints a run id), then `up --approve-run-id <id> --expect-account
<id> --operator-cidr <ip>/32 [--profile <p>]`, `ssh`, `down --run-id <id>` and `sweep`.
The lifecycle driver is `go test -c -tags m8aws ./internal/bootstrap` with
`M8AWS_*` inputs (pin any of the host's key fingerprints; the pinned family is learned). Remote MariaDB output
converted with `go tool test2json` is judged by
`python3 -B scripts/m8_remote_gate_evaluate.py <events>`. Every launch creates billable
resources and needs fresh owner approval.

### M8 one-time SSH password host bootstrap

See [the host bootstrap record](multi-region/M8_HOST_BOOTSTRAP.md). No DB or schema
change. The adapter tests run the real root/upload scripts through a loopback
password SSH server against a private prefix (POSIX `/bin/sh` required):

```sh
go test -race -count=1 ./internal/adapters/provisioning -run 'TestSSHHostBootstrap'
go test -race -count=1 ./internal/core/services ./internal/adapters/http/handlers -run 'TestProbeHostBootstrap'
go test -race -count=1 ./internal/bootstrap -run 'TestProbeHostBootstrapAPI'
```

Opt-in real-host gate (`-tags m8bootstrap`, `M8BOOT_*` inputs; it fails rather than
skips when an input is missing). It writes root-owned files in the production
layout, so point it only at a disposable OpenSSH + sudo host. See the record for
the exact command.

### M8 stage grant verification and authorized delivery (increments B/C)

The [grant record](multi-region/M8_BINARY_STAGE_GRANT.md) adds the host verb
`stage-binary-authorized` and `SSHBinaryStageSender.SendAuthorized`. No DB, schema
or HTTP change. Run the codec, helper, sender and end-to-end composition tests:

```sh
go test -race -count=1 ./internal/adapters/provisioning \
  -run 'ProbeBinaryStageGrantFrame|ProbeBinaryStageChallengeLine|ProbeBinaryStageAuthorityKey|SSHBinaryStageSenderAuthorized'
go test -race -count=1 ./internal/bootstrap \
  -run 'AuthorizedProbeBinaryStage|VerifyProbeBinaryStageGrant|ProbeBinaryStageAuthorityReadKey'
```

The end-to-end tests (`TestAuthorizedProbeBinaryStageSSH*`) run the real sender
against a loopback Go SSH server that executes the real helper, the real
authorization service and Ed25519 signer, and a real temporary parent. This is
protocol and effect evidence, **not** OpenSSH or Linux `/etc`/`/opt` acceptance: the
Linux key loader is only cross-compiled and vetted. Generated keys only.

### M8 one-shot stage admission (increment A; not host authorization)

This increment consumes one exact reserved artifact attempt before an injected
Ed25519 signer may issue a grant. It adds no helper/sender, HTTP or startup wiring.
Admission is authority at commit, **not** continuous remote fencing, an applied
resource, or proof of remote termination.

Run the offline parser regressions and SQLite semantic controls:

```sh
python3 -B -m unittest discover -s scripts -p test_m6_dual_engine_gate.py
python3 -B scripts/test_m6_dual_engine_gate.py --stage-authorization-mutations
```

The mutation command uses the exact cached compiler named by `go.mod`, disables
downloads and ambient integration credentials, and uses Go overlays rather than
editing production files. Five fixed mutants must fail at their intended effect
assertions; ten unchanged-source controls must pass. Build errors, timeouts,
races, panics, missing events and surviving mutants are not successful controls.
Evidence goes to a new private directory under `tmp/`. This is SQLite-only
negative-control evidence, never MariaDB acceptance.

After fresh explicit approval for a task-owned disposable database, execute:

```sh
python3 -B scripts/m6_dual_engine_gate.py --scope m8-stage-authorization \
  --mariadb-image mariadb@sha256:6422478cb8e159f080fb1d8ccf65101e26fe51385787fde7d16c3b165a331f15 \
  --go-json tmp/m8-stage-authorization-NEW-events.jsonl
```

The image and exact Go 1.27.5 compiler/modules must already be cached. The gate
refuses remote Docker endpoints and pulls, generates its own database credentials,
binds only a random loopback port, and verifies the container ID and per-run
ownership label before removal. No existing DSN is accepted. The event path must
not exist. Raw logs can contain connection details: keep them private and redact
before publishing. No host bind, shared-volume pruning or VM management is needed.

Require all **63 MariaDB leaves** (34 journal, 11 runner, 18 stage admission), all
18 new SQLite stage leaves, and ordered package/test lifecycles across domain,
services, repository and provisioning. Missing or duplicate events, wrong package,
truncation, parent-only or zero selection, skips, abnormal completion and nonzero
process exit fail closed. This strict lifecycle validation applies to this scope;
it does not establish equivalent evidence for older scopes. A native full-suite
pass with MariaDB skips cannot replace this gate. These checks do not establish
B/C host authorization, remote termination, executor integration or broad M6/M7
operational acceptance.

**Local increment-A verification checkpoint:** the canonical strict scope passed
306 named tests, all 63 MariaDB requirements and 18 new SQLite leaves, four complete
package lifecycles, and zero skips/failures. The client used exact Go 1.26.9 with
race detection on Darwin/arm64; the disposable pinned MariaDB ran Linux/arm64.
The final no-DSN full native suite passed 6,834 named tests / 565 audited skips;
it is separate evidence, not a full MariaDB backend run. Parser regressions passed
44 tests; five SQLite semantic mutants were caught and ten controls passed.

The first actual engine run exposed a parser false rejection for
`t.Run("attempts are copied before I/O", ...)`: slash-bearing names do not imply
intermediate parent events. Validation now checks the nearest emitted ancestor
while independently requiring repository root/engine lifecycles; regressions also
reject missing engine parents and starts beneath completed ancestors. Its original
failed result was retained, and a fresh canonical replacement passed. Evidence:
`tmp/m8-stage-admission-verification/acceptance-04/`. Neither these runs nor their
resource approvals authorize future pulls, database campaigns or deployment.

### M8 pinned binary preparation (offline; no execution)

The [binary prerequisite](multi-region/M8_PINNED_BINARY_ARTIFACTS.md) adds no DB,
HTTP surface or dependency. Run its real ELF/build-info, copy/cancellation and
subprocess CLI tests with the pinned Go toolchain:

```sh
go test -race -count=1 ./internal/core/domain ./internal/core/services \
  ./internal/adapters/provisioning ./internal/bootstrap ./cmd/phoenix-probe-admin \
  -run 'TestProbe(Binary|AdminBinary)'
```

The tests build Linux amd64/arm64 release-shaped fixtures and an actual probe
binary, but never execute those artifacts. Assert digest/size/component/platform
refusal, source ownership and private-copy independence, source/metadata/read
cancellation, read revocation and replacement-directory cleanup refusal. The
subprocess CLI must run before invalid hub configuration and remove snapshots
before success. A version label is explicitly `operator_pin`, not an inferred
runtime version; `-trimpath` omits `-ldflags` from Go metadata. No VM, Docker
install, publisher authenticity, enrollment or config activation is established.

### M8 digest-bound Docker metadata (offline; no daemon)

The [image metadata prerequisite](multi-region/M8_DIGEST_PINNED_IMAGES.md) adds no
DB, dependency, registry request or Docker execution. Run its actual CLI and
bound JSON-chain tests, including the binary source-opener regression:

```sh
go test -race -count=1 ./internal/core/domain ./internal/core/services \
  ./internal/adapters/provisioning ./internal/bootstrap ./cmd/phoenix-probe-admin \
  -run 'TestProbe(Image|AdminImage|Binary|AdminBinary)'
```

Cover OCI and Docker schema-2 chains on both supported architectures, BuildKit
attestation selection, exact byte/digest/size identity, duplicate target refusal,
startup/version/rootfs constraints, bounded duplicate/case-alias/UTF-8/depth/token
JSON guards, all-stream closure and joined cancellation at every input and during
parsing. Subprocesses must succeed despite invalid hub settings, never execute a
Docker canary, preserve input files and expose an explicit DTO with both
`layers_verified` and `runtime_version_verified` false. Negative tests retain an
otherwise valid chain so removing the tested guard produces a genuine acceptance
or intended-effect failure, not a substitute rejection on missing metadata.

Fixtures are digest-linked metadata, not a downloaded/publisher-authenticated
image. A real image-build correspondence check (including inherited base config),
registry pull/daemon results, layers and runtime evidence remain unverified before
installer use. Existing M7 broad MariaDB acceptance remains separately blocked.

### M8 supplied image content (offline; no extraction or daemon)

The [content verifier](multi-region/M8_IMAGE_CONTENT.md) reuses the metadata chain
and source opener, then checks exact supplied raw/gzip layer hashes/sizes and
bounded uncompressed diff IDs. No registry/daemon, artifact execution, extraction,
retention, remote host or DB is used. Run its actual service/adapter/CLI paths:

```sh
go test -race -count=3 ./internal/core/domain ./internal/core/services \
  ./internal/adapters/provisioning ./internal/bootstrap ./cmd/phoenix-probe-admin \
  -run 'ProbeImageContent|ProbeAdminImageContent'
```

Use real small tar/gzip fixtures for both schemas/architectures, multiple ordered
layers, rebound wrong diff IDs, valid compressed bytes with a wrong declared size,
and a gzip-header-only change (same decoded bytes) to isolate compressed identity.
Keep exact-size and digest-order assertions independent: layer compression sizes
may differ even when the fixture strings/tar sizes match. Test exact/one-over
per-layer and aggregate compressed/inflated bounds with smaller per-instance
budgets; unsupported later zstd and over-limit declarations must refuse before
any layer read. Include footer/truncation/trailing-invalid/multimember gzip,
reader secrecy, all-stream ownership, cancel during read/inflate/Close, joined
closure, and unchanged inputs. A digest-bound opaque non-tar fixture should still
prove the deliberate non-claim of rootfs safety.

The subprocess CLI must dispatch before invalid hub config, refuse FIFO/device
inputs without blocking or leaking paths, and report `rootfs_verified=false`,
`runtime_version_verified=false`, `content_retained=false`. FD growth assertions
must execute on both supported hosts; macOS `/dev/fd` enumeration is not reliable.
Synthetic tar/gzip verification does not close actual image correspondence or
authorize loading mutable source files into a daemon. The separate gate below
records genuine local builds under explicit public-pull approval. Existing M7
MariaDB and M6/M8 operational/release/installation gates remain separate.

### M8 actual local image correspondence (explicit network approval)

Read [the contract and runbook](multi-region/M8_IMAGE_CORRESPONDENCE.md).
`make release-image-gate` now includes its **24 offline unit controls**, also run
by existing backend CI and local `gate-full`; they never contact Docker/network.
Actual image acceptance separately requires an available local Unix Docker
endpoint, matching installed Go compiler, explicit `--allow-public-pulls`, a new
private work directory and the built-in builder. Follow the complete command in
the runbook rather than inheriting Docker auth, application secrets or DSNs.

The gate builds tracked source with only digest-pinned base references; an
intentional uncommitted Dockerfile fix needs `--allow-working-dockerfile` and is
recorded as an overlay, never attributed falsely to the Git commit. Build each
platform sequentially on small Docker VMs; do not drop arm64 or silently prune
shared caches to obtain green. Read bounded OCI archive blobs without rootfs
extraction. For each architecture require original index/manifest/config/layers,
all three real artifact CLIs, actual copied ELF machine and three intended
negative refusals. Fake-CLI unit passes never substitute for these executions.

The first actual run found that `ARG TARGETARCH=amd64` overrode BuildKit's target
and placed the same amd64 ELF under the arm64 label. The fix uses unvalued
TARGETOS/TARGETARCH declarations, and both fast regression and real copied-byte
checks now cover it. Existing direct Go cross-builds or image labels alone
cannot establish this. Local per-platform export proof is not combined registry
index, publisher/runtime identity, rootfs safety, delivery or installation proof.

### M8 private image snapshots (local filesystem; no network/daemon)

Read [the snapshot contract](multi-region/M8_IMAGE_SNAPSHOT.md). This separate
internal API retains supplied metadata/layers and re-runs the existing verifier
against sealed private copies. Verification-only CLIs and their
`content_retained=false` response remain unchanged. Use the cached locked compiler
with offline modules; no DB, registry, Docker or SSH endpoint is required:

```sh
go test -race -count=3 -timeout 300s \
  ./internal/core/services ./internal/adapters/provisioning \
  -run '^TestProbeImageSnapshot'
```

Exercise the real service→adapter→private-copy/readback→Open/Close path, not just
mock results. Cover raw/gzip OCI and Docker schemas on both declared architectures,
source independence, copied-byte corruption, exact/one-over limits, typed-nil and
dynamically non-comparable handles, metadata refusal before layer reads, all
closures/callback joins, one active bundle, the full 131-reader bound, partial
opens, cancellation, concurrent disposal and ownership/unknown-file refusal with
cleanup retry. No recursive deletion of unknown/replacement content is permitted.
A confirmed disposal failure must remain fixed `ErrProbeImageSnapshotStorage`
even if cancellation also occurred; never lose retained storage behind a generic
canceled response. Compare assertions against intended mutants, then rerun
untouched-source control.

These Go tests are included in existing backend CI automatically. Report which
filesystem OS actually executed them: native host success plus Linux cross-builds
are not Linux filesystem-runtime acceptance. Snapshots neither export a complete
OCI layout nor establish actual delivery, publisher/runtime identity, host fencing
or installation. Broad M7 MariaDB and M6/M8 operational gates remain separate.

### M8 closed single-platform archives (offline; no daemon importer)

Read [the archive contract](multi-region/M8_IMAGE_ARCHIVE.md). The packer borrows
rather than closes a verified snapshot, re-verifies its original pinned graph,
and streams deterministic USTAR with a separately identified one-target root.
Use the locked cached compiler and offline modules; no network/DB/SSH is needed:

```sh
go test -race -count=3 -timeout 300s \
  ./internal/core/domain ./internal/core/services ./internal/adapters/provisioning \
  -run '^TestProbeImageArchive'
```

Parse the real service→packer output independently. Assert unique closed blob
graphs and unchanged bytes, repeated ordered-layer verification, original versus
generated index identities, deterministic headers/terminators, both schemas,
raw/gzip and both declared architectures. Exercise actual filesystem readers,
not only byte mocks: EOF must remain EOF after source closure. Include exact and
one-over archive budgets, private readback corruption, partial Open ownership,
fixed errors, borrowed-source usability, joined cancellation, one active reader,
automatic reader revocation, maximum 128-layer graphs, concurrent disposal and
replacement/unknown-file refusal with cleanup retry. Mutants require the intended
assertion failure and an untouched control; compiler errors/timeouts do not count.
These tests join existing backend CI automatically. Native host filesystem tests
and Linux cross-builds are not Linux runtime acceptance. No Docker-load support,
registry/publisher/runtime identity, remote delivery or installation is asserted.

### M8 read-only binary staging inspection (loopback SSH/SFTP)

Read [the staging inspection contract](multi-region/M8_BINARY_STAGE_INSPECTION.md).
This separate read-only API uses generated test keys and an in-process loopback
SSH/SFTP server; no installed SSH daemon, home credentials, external destination,
DB, remote writes or privilege changes are required. Use offline locked Go:

```sh
go test -race -count=3 -timeout 300s \
  ./internal/core/domain ./internal/core/services ./internal/adapters/provisioning \
  -run 'BinaryStage'
```

Use that selector to include codec tests whose names lack the `Probe` prefix;
the broader artifact selector is not a substitute for this complete focused gate.
Test service→real SSH→SFTP framing, not only mocked observations or scripted byte
buffers. Assert host trust before authentication, client/request pins before dial,
one DNS resolution and numeric policy-bound dial, only the `sftp` subsystem,
read-only OPEN and bounded LSTAT/FSTAT/READ/CLOSE with exact IDs. Cover absence vs
permission errors, marker/attempt/binary mismatches, symlink/special refusal,
size+1/EOF/progress/packet/handle/attrs/version limits, CLOSE acknowledgement,
bounded stderr, fixed error secrecy, typed-nil contexts and short-write refusal.
Cancel at handshake, channel, subsystem and read phases; hold the cancellation
callback to prove inspection cannot return before it joins. Run intended mutants
and then untouched control. Existing backend CI discovers these tests unchanged.
Simulated-server success is not OpenSSH deployment compatibility or Linux runtime
acceptance, host fencing, upload, cleanup authority or installation. No DB gate
or broad MariaDB acceptance is closed by this slice.

### M8 fresh-only local binary staging (disposable directory fd)

Read [the local staging contract](multi-region/M8_LOCAL_BINARY_STAGE.md). This is
an actual local filesystem write under an already-open disposable parent, not
an SSH uploader, /opt writer, cleanup path or DB resource executor. The service
borrows a prepared binary; only its opened stream and duplicated descriptors are
owned. Never run these tests against an operator data directory.

```sh
go test -race -count=3 -timeout 300s \
  ./internal/core/domain ./internal/core/services ./internal/adapters/provisioning \
  -run 'LocalBinaryStage|BinaryStageWrite|BinaryStageSeal'
```

Assert real prepared input→fd-relative fresh graph→independent binary/marker
readback, both ELF architectures without execution, exact modes/identity/hash,
source/parent survival, EEXIST for prior dir/file/symlink and concurrent callers,
parent-path rename safety and child-replacement refusal. Include confirmed EOF
(not 0,nil), bounded no progress, before-marker cancel, source-close failure/join,
unknown entry preservation and sync/close faults. After create, every uncertainty
must retain partial files and return zero seal/Unknown—never not_started or replay.
Existing preflight/inspection/journal/runner and their Go bytes remain unchanged.
Use the whole CI-source race gate and `LocalBinaryStage` in broad artifact selection.
Actual Linux filesystem acceptance is separate from a cross-build: the documented
isolated scratch test image runs only static test code with network disabled,
read-only fixture mounts and a non-root tmpfs. Do not execute the staged probe,
pull/publish images or infer OpenSSH/host-fencing/installer acceptance from it.

### M8 exact-stream receive to fresh local staging

Read [the receive contract](multi-region/M8_BINARY_STAGE_RECEIVE.md). This composes
the existing preparer and writer for a typed intent plus raw bytes, not another
wire format or host-helper executable. The caller transfers input ownership;
real outer EOF and joined input Close must precede the first writer call.

```sh
go test -race -count=3 -timeout 300s \
  ./internal/core/services ./internal/adapters/provisioning \
  -run BinaryStageReceive
```

The real preparer→receive→fd writer tests must inspect both ELF fixtures as data,
exact staged graph/modes/marker, source closed before writer, empty private
preparation scratch, borrowed parent survival and conflict on repeated receive.
Short/extra/paused-extra/no-progress/error-bearing input and absent EOF with cancel
must never stage. A joined EOF plus another cause is a failure, not completion;
a single wrapped EOF remains supported. Source context errors and overlapping
reads remain sticky even if a broken preparer ignores Read's error. Hold Close/
Read blocked during a bounded no-return observation, then release and join them;
a default-only select is not a sufficient blocked-lifetime assertion. Mutation
controls include active-read join and actual snapshot disposal, not just mocks.
After a Stage attempt, cleanup/cancel/malformed receipt means zero seal/Unknown
and preserves all staged effects. No SSH/DB/host authority or installation proof.
Run whole CI-source race and existing harness gates. No new Linux runtime claim
from cross-builds or the preceding writer's narrower Linux effect evidence.

### M8 inherited-fd one-shot local binary helper

Read [the process contract](multi-region/M8_BINARY_STAGE_HELPER.md). Receive is
locally committed as `eb0dd00`; this separate continuation adds only a concrete
local process boundary, not SSH transport or an install executor.

```sh
go test -race -count=3 -timeout 300s \
  ./internal/adapters/provisioning ./internal/bootstrap ./cmd/phoenix-probe-admin \
  -run 'BinaryStageHeader|BinaryStageHelper|StageBinary'
```

The command fixture builds and runs the actual admin executable with invalid hub
environment, disposable ExtraFiles fd3 and one stdin header+payload stream. Require
normal exit0 plus the exact bounded9-field response and real graph/hash/marker/modes.
Refusals require exact normal exit1 and their fixed sentinel (usage exit2); child
signal/deadline kills are failures, not refusal. Corrupted existing markers must
remain untouched on conflict. Do not use /opt, real hosts or shared directories.

Withholding real pipe EOF must not stage; signal cancellation must join and exit1,
not wait for a test kill. Generic io.Pipe is not proof that inherited os.Stdin is
closable: test the blocking-to-pollable duplicate and restore flags on Close.
Owned source Close is once; parent fd3 is borrowed. Test failed response-buffer
discard, parent-close-before-output and partial/short/error output as Unknown,
retaining actual effects. Isolate malformed header counts with nil source errors,
and inject mixed EOF errors only in the selected header read so payload refusal
cannot hide a missing guard. Hold actual read/callback lifetimes; the final callback
tail also has an explicitly synthetic preemption test, not an OS scheduling claim.

Linux ELF fixtures are read as data, not executed by tests. A missing fixture
execution canary is runtime evidence only on matching Linux hosts, not Darwin.
Native process verification does not establish new Linux runtime or OpenSSH
acceptance; cross-builds and the prior writer's Linux cases do not extend this.
Run the full frozen-source race, build/vet/format, existing Make harness and
intended assertion mutants with untouched control. Default MariaDB skips leave
broad M7/real-engine acceptance open. No new DB/container/VM action is required.

### M8 fixed Linux host-local binary launcher

The inherited-fd helper is locally committed as `718e3b8`. The separate
[fixed-parent contract](multi-region/M8_BINARY_STAGE_HOST_LAUNCHER.md) adds
`phoenix-probe-admin stage-binary-host`, zero arguments, Linux effective uid0.
It opens retained literal `/` then `opt`, requiring live root-owned directories
without group/world write and with no-follow/directory/CLOEXEC. This is a local
namespace selector, not SSH/current DB authority, a hostile-root/mount fence,
artifact_directory/applied or installation. Native Darwin must refuse without
opening host `/opt`; native wrapper tests alone are not Linux acceptance.

Committed fresh-checkout commands (no local agent skill required):

```sh
python3 -B -m unittest discover -s scripts -p 'test_m8_binary_stage_host*.py'

# Requires explicit permission for task-owned local Docker fixtures. Set GO_BIN
# to an already installed compiler binary; the runner uses offline local mode.
: "${GO_BIN:?set the installed Go compiler binary}"
DOCKER_ENDPOINT="$(docker context inspect --format '{{.Endpoints.docker.Host}}')"
python3 -B scripts/m8_binary_stage_host_sandbox.py \
  --allow-local-docker --docker-endpoint "$DOCKER_ENDPOINT" --go "$GO_BIN" \
  --work-dir "tmp/m8-host-stage-$(date +%s)"
```

The runner refuses remote endpoints, missing local sockets and an existing work
folder; it does not start/reconfigure a VM or pull any image. It imports only
private task-authored scratch images, runs no network, binds no host path/socket,
executes the actual prebuilt admin (not either probe ELF), and verifies/cleans only
nonce-labelled owned images/containers/fixture volume. Read-only rootfs and
all-dropped capabilities are normal. Two explicitly approved root-inode fixture
setups instead use writable **private** container layers and a read-only task
volume; only the owner setup starts with CHOWN. PID1 validates nonce/isolation,
changes that private inode, clears capabilities and reexecs the test; `/proc`
checks zero effective/permitted/inheritable/ambient capabilities plus sticky
no-new-privileges before invoking the helper. Never run setup on a host root.
No shared-VM stop, host `/opt`, cache prune, deployment or probe execution.

Whole-matrix acceptance requires `result.json` **passed=true, full_matrix=true**,
all eight scenarios and no cleanup errors. Explicit `--scenario` diagnostics
have full_matrix=false, diagnostic_passed=true only for a passing subset, and
exit nonzero/passed=false: a diagnostic can never masquerade as acceptance.
The strict parser requires normal process exit0, package completion, every
mandatory leaf and top-level exactly3 passes with zero skips/failures; it rejects
missing/zero/parent-only/malformed/wrong-package/timeout/race coverage. Require
actual /opt dev+ino and kernel UID/mode/CLOEXEC, graph/hash/marker/modes/exact
receipt, preserved foreign marker bytes/inode/mtime, source close before mutation,
withheld real EOF plus joined normal signal refusal (not deadline kill), and
post-effect output failure retaining the graph as Unknown. Refusals separately
prove nonroot, unsafe parent owner, absent/symlink/regular parent and unsafe root
owner/mode without masking fixtures. Fresh frozen-source build/vet/full-race,
Linux CGO0 cross-builds and intended assertion mutants remain required. This
scoped Linux evidence does not close OpenSSH/Linux-amd64 runtime or broad M7
MariaDB acceptance, and it never turns local receipts into current authority.

### M8 one-shot pinned SSH binary-stage delivery

Read the [delivery contract](multi-region/M8_BINARY_STAGE_SSH_DELIVERY.md).
`NewSSHBinaryStageSender` is an internal concrete adapter, not a runner, HTTP,
startup or installer entry point. It calls only the trusted preinstalled
`/usr/local/bin/phoenix-probe-admin stage-binary-host` as root. Host-key pinning
is not helper/root-shell provenance or current database/reservation authority.
No live host, real SSH credential or helper deployment is part of this gate.

```sh
go test -race -count=3 -json -timeout 180s \
  ./internal/adapters/provisioning -run 'SSHBinaryStage|ParseSSHBinaryStageAck'
python3 -B -m unittest discover -s scripts -p 'test_m8_binary_stage_ssh*.py'

# Explicit approval and a cached digest-pinned public fixture image are required.
# SOURCE_DIR is a disposable frozen copy with the normal frontend build or CI
# embed placeholder; do not overwrite a real frontend build to run this gate.
: "${GO_BIN:?set an installed compiler binary}"
: "${GO_MODULE_CACHE:?set its populated offline module cache}"
: "${DOCKER_ENDPOINT:?set the approved local unix Docker socket}"
: "${FIXTURE_IMAGE:?set the cached approved Linux/OpenSSH image@sha256:digest}"
: "${SOURCE_DIR:?set the disposable frozen source copy}"
python3 -B scripts/m8_binary_stage_ssh_sandbox.py \
  --allow-local-docker --docker-endpoint "$DOCKER_ENDPOINT" \
  --fixture-image "$FIXTURE_IMAGE" --go "$GO_BIN" \
  --module-cache "$GO_MODULE_CACHE" --source-dir "$SOURCE_DIR" \
  --work-dir "tmp/m8-ssh-stage-$(date +%s)"
```

Public acquisition is separate from runtime: the runner never pulls, starts a VM,
uses user Docker credentials, accepts a remote socket or falls back from a missing
image. The recorded Linux/arm64 fixture is
`docker.io/linuxserver/openssh-server@sha256:d9b26e329e4ca14a1dd57029c4b18bf31035ef2bd9a573abe7fc5781e71a9739`.
It supplies `/usr/sbin/sshd.pam`; the generated sshd configuration explicitly
sets `UsePAM no`, key-only authentication, protected generated key paths and
invalid hub environment values. Do not substitute an unapproved image or imply
Linux-amd64 runtime acceptance from cross-builds.

Only task-labelled never-started carrier/derived images and isolated runtime
containers are used. The runtime has PID1 test ownership, private network/PID
namespaces, loopback-only SSH, read-only root, no binds/volumes/added host devices
or privileged mode, bounded tmpfs/CPU/memory/PIDs, no-new-privileges and only SETUID, SETGID,
SYS_CHROOT and KILL capabilities. Inspect daemon facts and actual kernel state,
not just create arguments. Fixture teardown joins sshd and reaps only its private
namespace children; it is not evidence the sender can reap a remote process.
Both ELF architectures are data. Modes and noexec mounts prohibit staged-probe
execution; an absent execution canary alone is not proof of no attempted exec.

Require `result.json` passed=true, normal exit0, no cleanup errors and strict
per-repetition completion: all eight exact required names run/pass three times
(24 required completions, 27 total named passes including the extra parent), one
normal package completion, no skips/failures/subset/parent-only/zero selection,
malformed/truncated output, wrong package/case, panic/race or timeout. Container
binaries are CGO0/non-race; native race evidence is separate.

Actual helper cases verify persisted `/opt` binary/marker bytes, hash, size and
modes, plus preservation of a foreign marker's bytes/inode/mtime on replay.
Controlled ForceCommand faults first require the exact original command, run the
unchanged helper, then change only exit status or receipt delivery: the graph
must remain while Send returns zero ack/Unknown. Positive cases use ordinary exec,
not ForceCommand. Last-byte disconnect must return Unknown; absent, partial or
complete effects are all possible and are not converted to a no-effect claim.
Native direct-stdin/source-close and callback-tail models supplement, not replace,
these real effects. Keep source-count/hash/real-EOF, pre-exec close-error priority,
short writes, output abort, Start uncertainty and post-join context checks.
Run intended assertion mutants with untouched native/Python/OpenSSH controls.
No acknowledgment grants artifact_directory/applied, ownership, cleanup authority
or installation. Current-host fencing and concrete executor integration remain
separate. Default MariaDB skips still leave broad M7 acceptance open.

### M8 restricted staging-key authorization (actual OpenSSH; no policy installer)

Read the [restricted-key contract](multi-region/M8_BINARY_STAGE_SSH_AUTHORIZATION.md).
Reuse the preceding section's approved cached digest, installed compiler, populated
module cache, disposable frozen source and local Unix Docker endpoint. This is a
second **whole matrix**, not a subset of the default sender acceptance:

```sh
python3 -B -m unittest discover -s scripts -p 'test_m8_binary_stage_ssh*.py'
python3 -B scripts/m8_binary_stage_ssh_sandbox.py --authorization \
  --allow-local-docker --docker-endpoint "${DOCKER_ENDPOINT:?approved local Unix socket}" \
  --fixture-image "${FIXTURE_IMAGE:?approved cached digest-pinned fixture}" \
  --go "${GO_BIN:?installed compiler}" \
  --module-cache "${GO_MODULE_CACHE:?populated offline module cache}" \
  --source-dir "${SOURCE_DIR:?disposable frozen source}" \
  --work-dir "tmp/m8-ssh-authorization-$(date +%s)"
```

The selector binds `TestSSHBinaryStageAuthorization`, its second explicit runtime
opt-in, strict fixed parser and `actual-linux-openssh-restricted-key` scope together.
Require all **12 exact required names three times: 36 required completions,
39 named passes including Sender's parent, one normal package/process completion,
zero skips/failures/cleanup errors**. All lifecycle/refusal rules of the default
gate apply. Run the default 24-required/27-named sender matrix too; its API/default
behavior must not be silently replaced by this selector.

Generated restricted/control keys share a protected private authorized_keys file.
The actual unchanged sender must stage both ELF architectures. Different exec and
shell requests with valid frames are **replaced**, not rejected: require fixed
helper receipts and exact persisted graphs, plus absence of the independently
working control canary. SFTP controls perform only INIT/VERSION, no file operations;
the restricted key must refuse that packet and stage a valid frame through a fresh
subsystem request. OpenSSH intentionally discards subsystem stderr. Do not infer
refusal identity from a missing diagnostic or a synthetic exit1.

Enable TCP forwarding globally only in this disposable control profile; prove a
real unrestricted loopback echo, then require restricted direct-tcpip
`ssh.Prohibited`. Do not credit global PTY/agent/X11 denials to per-key `restrict`.
For `PermitRootLogin forced-commands-only`, check effective sshd policy, successful
restricted staging, no accepted unforced session and a **new privileged-monitor
root refusal**. A client-visible handshake can precede monitor denial; generic
EOF, failed setup or a stale/child log does not establish policy enforcement.
Replay preserves foreign marker bytes/inode/mtime, without adoption/deletion rights.

Keep positive default/authorization controls after intended policy/effect/schema
mutants. Check the actual container/test process exit (`run-openssh`), separately
from the JSON converter's exit; converter exit0 does not mean test success. Guard
metadata-only checks must not mask actual-effect mutations. Probe ELFs remain data
under the same noexec/mode restrictions and no extra capabilities/network/binds.
No real key/account policy is installed. Key possession permits fixed staging, not
current reservation authority, storage admission/quota, host fencing or installation.

### M8 one-shot resource coordinator (real DB; no remote executor)

The [internal resource coordinator](multi-region/M8_INSTALL_RUNNER.md) calls an
executor port only after acknowledged Begin and a new committed reservation,
then joins the invocation before recording or completing. No SSH/Docker/systemd
adapter, installer endpoint or startup worker is included. Use a cached toolchain,
modules and MariaDB image; the gate creates and removes its own disposable DB:

```sh
mkdir -p tmp/m8-runner-acceptance
chmod 700 tmp/m8-runner-acceptance
python3 -B scripts/m6_dual_engine_gate.py --scope m8-install-runner \
  --go-json tmp/m8-runner-acceptance/NEW-events.jsonl
python3 -B -m unittest discover -s scripts -p test_m6_dual_engine_gate.py
```

A new private event path is required. All **45 exact MariaDB leaves** must run:
34 original journal leaves plus 11 runner leaves. No skipped/failed/missing or
parent-only/SQLite substitutes count; malformed JSON and nonzero Go exit fail.
The default full gate retains M7 requirements and also requires all runner leaves.
A scoped pass does not close the existing whole-backend MariaDB blocker.

Callbacks must read actual committed intent/predecessors on another connection.
Hold an invocation after cancellation to prove no terminal state or Run return
precedes joining. Test lost Begin/reservation/report acknowledgements, cold
retries, malformed/private executor errors, observer loss, DB expiry and late
applied reports. Test owner loss at **both the first and last applied resource**:
a final readiness fast path must not bypass cancellation just because there is
no next loop iteration. Preserve definite applied history but interrupt the owner.
Final acknowledgements must retain the entire expected immutable identity, not
only matching operation ID/owner/outcome. Unit fakes are supplementary; real-store
leaves exercise the actual facade→runner→store path on both engines.

### M8 internal install journal (real DB, no remote installer)

The [install-intent/resource journal](multi-region/M8_INSTALL_JOURNAL.md) has a
service facade and migration 084 on both engines, but no executor/startup/HTTP
wiring. Use the repository's fail-closed bounded gate; it creates a fresh disposable
local MariaDB and never accepts an existing DSN, pulls an image or provisions a
host. The Go toolchain/modules and MariaDB image must already be cached:

```sh
mkdir -p tmp/m8-journal-acceptance
chmod 700 tmp/m8-journal-acceptance
python3 -B scripts/m6_dual_engine_gate.py --scope m8-install-journal \
  --go-json tmp/m8-journal-acceptance/NEW-events.jsonl
python3 -B -m unittest discover -s scripts -p test_m6_dual_engine_gate.py
```

The log path must be new (exclusive private creation). All **34 exact MariaDB
leaves** are mandatory: 13 store, seven schema/precision, eight lifecycle, six
clock-after-lock cases. Missing configuration/execution, skipped/failed leaves,
parent-only or SQLite substitutes fail. Scoped acceptance allows no named skips
and requires no PROCESS/migration-schema grants. The default full-backend gate
also requires these leaves and retains the separate existing M7 requirements.

Test the actual facade→store path, independent connections, lost commit
acknowledgements (never fresh re-execution), committed prerequisites, immutable
outcomes, cancellation races, cold expiry, and corrupt-graph refusal. Hold
unchanged authority until the **DB** clock passes its committed deadline; inspect
raw persisted rows before an Observe call can reconcile again. Direct SQL must
reject NULL terminal codes on both engines. SQLite precision corruption must
really be persisted as nanosecond strings (Bun time.Time bindings truncate to
microseconds); MariaDB DATETIME(6) precision is asserted from its actual schema.

A three-repeat package race run needs a 900-second budget (300 per repetition);
`go test -timeout` covers all repetitions together. Tests report resource intent
only: no real host mutation/ownership, cleanup, image-build correspondence,
enrollment or config activation is proved. Broad M7 MariaDB acceptance and full
M8/M6 operational/release gates remain separate and open.

### M8 SSH preflight (no external host or credentials)

The first [M8 slice](multi-region/M8_SSH_PREFLIGHT.md) has no database changes.
Its effect-based tests run a real loopback SSH protocol server with temporary
keys, execute the fixed discovery script with controlled shell fixtures, and
exercise the actual operator CLI before hub configuration loading:

```bash
GOTOOLCHAIN=go1.27.5 go test -race -count=1 \
  ./cmd/phoenix-probe-admin ./internal/bootstrap \
  ./internal/adapters/provisioning ./internal/core/domain ./internal/core/services \
  -run 'Test(ProbeAdminSSHPreflight|ProbeSSHPreflight|SSHPreflight|ProbeHostPreflight|ProbeSSHHost)'
```

Assert wrong/unknown/revoked host keys cause **zero public-key authentication
attempts**, numeric-IP dialing enforces the existing destination policy, and
cancellation closes stalled handshake/channel/exec/execution transports. Check
combined stdout/stderr overflow, nonzero remote exits, invalid discovery,
unsupported platform, missing privilege, private input validation and nonsecret
CLI output. `preflight_passed` is not proof of installation, Docker daemon
health, runtime-port reachability, enrollment or config activation. A real-host
installation matrix remains a future M8 gate, not coverage from these fixtures.

### M8 asynchronous preflight (disposable DB required for acceptance)

The [async preflight contract](multi-region/M8_ASYNC_PREFLIGHT.md) adds migration
083 and admin-only operation routes, not installation. Run focused race coverage:

```sh
# Set TEST_MARIADB_DSN only to a newly created disposable test database;
# repository fixtures modify/delete its data. Never print or reuse a live DSN.
: "${TEST_MARIADB_DSN:?Set an owned disposable MariaDB test database}"
GOTOOLCHAIN=go1.27.5 go test -race -count=1 -json \
  ./internal/core/domain ./internal/core/services ./internal/bootstrap \
  ./internal/adapters/provisioning ./internal/adapters/http/handlers \
  ./internal/adapters/repository \
  -run 'Test(ProbePreflight|M8Preflight|SSHPreflightFactory)'
```

Require every new `/mariadb` leaf to have a pass event with zero selected skips.
The committed `scripts/m6_dual_engine_gate.py` creates its own database and now
requires all 14 M8 real-engine leaves; its parser regressions refuse absent,
skipped, failed, parent-only and SQLite-only substitutes. In addition to strict
input/auth/secret-safe DTO checks, assert commit-before-dispatch, saturated exact
retries, separate-connection races, expired/corrupt cancellation, hard-clock
sampling after a held row lock, cold interruption and guarded downgrade. The
actual router/service/store lifecycle uses a controlled discovery port; real
loopback SSH factory tests separately verify borrowed-key lifetime and policy/
trust refusal. No real-host installer, enrollment or config activation is proved.

### Repository CI shards and future test growth

The expensive `internal/adapters/repository` package exceeded the former single
40-minute CI test-binary budget. CI now discovers its **compiled** top-level test,
example and fuzz-seed names, sorts them, and distributes whole parents round-robin
across six runners (`--count 6`, the script default; five until shard 0 reached the 50-minute job limit). Every selected parent runs **all** its subtests with `-race`,
`-count=1` and the unchanged `-timeout 40m` per shard (while unsharded full-suite runs in `make gate-full` and `scripts/m6_dual_engine_gate.py` use `-timeout 3600s`; avoid running an unsharded `Operative|Cutover|AggregateStandby|AlertDeliveryGate|Delivery|Preparation|Probe` mega-regex with `-timeout 40m`, as it selects 92 of 236 top-level parents and can hit the 40m ceiling during `TestLocalDeliveryConfigContract` (#224)). Do not split assertions or skip slow
cases to meet the budget. With `-race`, applying every migration again took several
seconds for each SQLite case, which was most of the time of these jobs.
`newProbeRegistryFixture` therefore migrates SQLite once per test binary and gives
every test its own copy of that file. Use it for new tests. The `backend` check still builds, vets, lints, scans
vulnerabilities and runs every other Go package, including repository subpackages.
Shard 0 also runs all current/future repository subpackages with the disposable
MariaDB configuration, preserving the original actual-engine contract surface.

New parents are automatically included; no name-prefix allowlist needs maintenance.
`mariadb-contract` runs even after matrix failure/cancellation and refuses missing,
extra, duplicate or wrong-commit reports, incomplete parent execution, malformed
Go events, unrecognized skips, any MariaDB skip and missing exact real-engine
leaves from the strict gate. It compares reports to a freshly compiled inventory.
Coverage artifacts contain only names, timings and commit provenance—not test
output, settings or DSNs. Release gating requires all six expanded matrix check
names **as well as** the stable aggregate and other required checks.

```bash
# Inspect the exhaustive plan without connecting to a database:
python3 -B scripts/repository_test_shards.py plan --count 6
# Offline parser, shard coverage and release-gate regressions:
make m6-backend-harness-gate release-image-gate
# Execute one shard ONLY against a disposable DB (never print its DSN):
: "${TEST_MARIADB_DSN:?Set a dedicated disposable MariaDB test database}"
python3 -B scripts/repository_test_shards.py run --index 0 --count 6 \
  --source-sha "$(git rev-parse HEAD)" --report tmp/repository-shard-0.json
# After all six reports from this exact commit:
python3 -B scripts/repository_test_shards.py verify --count 6 \
  --source-sha "$(git rev-parse HEAD)" --reports tmp/repository-coverage
```

**Never run concurrent shards against one DSN.** Fixtures reset/migrate the DB;
GitHub gives every shard its own service instance. For local runs, execute serially
or give each shard a separate disposable instance. Monitor the per-parent timings
in the artifacts. If workload grows further, increase the literal matrix and both
`--count` values together, update release required check names and regressions,
and prove complete coverage again. Splitting an individual parent is needed only
if that parent itself approaches the timeout. The local unsharded `gate-full` and
strict disposable dual-engine gate remain available and unchanged.

### 1.1 Reproduce validation and create external UAT/load tests

This is the single instruction guide for the current validation work. Keep
regression tests beside the code. Keep environment-specific runners, UAT/load
scripts and raw results in a separate local directory or a separate test repository.
They are not prerequisites for building Phoenix or running repository CI.
The old smoke/evidence/rehearsal scripts and `tests/load/` are no longer tracked.
Historical milestone reports may name them; those are records of past runs, not
commands available in a fresh checkout. If adapting an old runner, inspect its
version at commit `1802219` with `git show 1802219:scripts/<filename>` and save
it outside the repository. Replace its repository-root and environment assumptions
with explicit parameters before running it against current code.

The retained Python scripts have specific repository responsibilities:
`helm-db-secret-check.py` validates rendered chart secrets; `m6_dual_engine_gate.py`
runs the committed backend tests and rejects missing real-engine coverage; its
`test_m6_dual_engine_gate.py` parser tests run in CI. `repository_test_shards.py`
partitions complete repository parents and verifies real-engine matrix coverage;
`test_repository_test_shards.py` checks exhaustive selection and fail-closed fan-in.
The Python tests under
`scripts/release/` validate release tooling. Colima is not required by these checks.

**Prepare.** Use the Go version in `go.mod`, Bun 1.3.14 (matching CI), Python 3,
Helm, and a C compiler for Go's race detector. Install the frontend dependencies
and browser before the full gate. Actual-engine tests also need Docker with a
local Unix socket; Colima is optional. Select your disposable local Docker context
and inspect its endpoint before running a database or disk-full harness. Cache
Go modules/toolchain and the required images first; the strict database harness
refuses downloads during execution. The strict runner currently expects cached
Go 1.27.5. The disk-full recipe in the final section uses the installed Go toolchain.

Run the following from the repository root in **Bash**. The output directory is
outside the repository; keep this shell open for the subsequent commands.

```bash
set -euo pipefail
umask 077
export VALIDATION_DIR="$(mktemp -d "${TMPDIR:-/tmp}/phoenix-validation.XXXXXX")"
git rev-parse HEAD > "$VALIDATION_DIR/commit.txt"
git status --porcelain > "$VALIDATION_DIR/worktree.txt"
go version > "$VALIDATION_DIR/go-version.txt"
bun --version > "$VALIDATION_DIR/bun-version.txt"
go mod download
(cd web && bun install --frozen-lockfile && bunx playwright install chromium && bun run build)
make gate-full 2>&1 | tee "$VALIDATION_DIR/code-gate.log"
```

On Linux, Playwright may also need its documented OS dependencies (CI uses
`bunx playwright install --with-deps chromium`). `pipefail` ensures that logging
does not turn a failed gate into a successful shell command. Record a failed run
before retrying; use a new output directory for each candidate or attempt.

**Exercise real storage.** These commands run the committed Go tests through
isolated wrappers; they do not launch a UAT/cloud campaign. The image tags below
are the runner's supported inputs. Record their resolved image IDs and the engine
versions printed in the results, because tags can change.

```bash
docker pull mariadb:11
docker pull mariadb:12.3
docker image inspect mariadb:11 mariadb:12.3 > "$VALIDATION_DIR/database-images.json"
python3 -B scripts/m6_dual_engine_gate.py --mariadb-image mariadb:11 \
  --go-json "$VALIDATION_DIR/mariadb11.jsonl" 2>&1 | tee "$VALIDATION_DIR/mariadb11.log"
python3 -B scripts/m6_dual_engine_gate.py --mariadb-image mariadb:12.3 \
  --go-json "$VALIDATION_DIR/mariadb12.jsonl" 2>&1 | tee "$VALIDATION_DIR/mariadb12.log"
```

Require the actual MariaDB cases and required named cases to pass, with no
MariaDB skips. Ordinary package success with skipped integration tests is
insufficient. For storage exhaustion, use the final section
[M6 edge disk-full and process-kill acceptance](#m6-edge-disk-full-and-process-kill-acceptance-t20--t06-slices),
which runs the committed Go tests directly in an isolated Linux tmpfs.

**Create an external campaign.** Build a scenario table before writing a runner:
case ID, setup, action, observable assertion, timeout and exact cleanup resources.
Derive API requests from the current handler DTOs and use disposable accounts,
databases, monitor targets and notification sinks. Build API/worker/probe binaries
from one commit and record their hashes, selected DB version, CPU/RAM/disk limits,
monitor interval, retry settings and assignment topology. Configure endpoints,
Docker/Kubernetes contexts, credentials and output paths through parameters;
do not embed a personal Colima profile, cloud account, IP or temporary path.

| Campaign | Reproduction steps and required assertions |
| --- | --- |
| UAT | Sign in, create a monitor, observe real checks, force target failure and recovery, and assert actual notification delivery. For one remote source, verify Recent Checks shows source observations; switching to overall shows health intervals. Verify permission denial, backup review, theme and locale behavior. Browser/API success alone is insufficient. |
| Load | Use a fresh disposable deployment per case. Start with 100 monitors, then 1,000 assignments across ten real probe processes. Include one shared monitor observed by ten sources. Keep checking intervals shorter than observation time, count nonzero heartbeat samples, and record API/control/ingest p95, CPU/memory, DB growth and queue depth. An external k6 runner can seed API/WebSocket load; it must separately create the ten-source topology and assert replay effects. |
| Fault/replay | Measure connected baseline, partition only the owned probe-to-hub path, retain observation IDs/timestamps, then heal while new checks continue. Verify eventual delivery without duplicate effects, current-state freshness, alert behavior and queue drain rate. A short trial does not establish the separate 24-hour fault/recovery criterion. |
| Upgrade | Start published 0.4.5 on disposable MariaDB 11, seed 100 monitors, 100,000 heartbeats and all three rollups, then stop old writers and start the candidate on the same data. Verify ledger 34→74, IDs/counts, API ordering and no-op restart. For the MariaDB 12 path, logically transfer the populated old schema to a fresh target before candidate startup; 0.4.5 cannot bootstrap an empty 12.3 schema. Hold a reader transaction for a separate lock test and observe the actual metadata-lock wait. Record sampled disk use as sampled, not peak. |
| Backup/restore | Back up the database and required installation/probe material, restore to an isolated destination, then prove monitoring, enrollment and delivery work. A successful backup HTTP response or downloaded export does not establish recovery. |

For a load run, declare latency/resource limits and minimum drain rate before
execution. Missing samples, incomplete duration, mismatched candidate versions,
timeouts or failed cleanup mean incomplete/failed coverage. Historical uptime
lag may be recorded as an accepted exception; it is not a current-state or alert
correctness exception. Use an explicit run ID, ownership labels, stop deadline
and cleanup inventory. New cloud resources or spend require owner authorization.

**Report.** Keep logs, Go JSON events, screenshots, load samples and cleanup
receipts outside Git. Update the single validation summary with the commit and
versions, commands, engines, pass/fail/skip counts, failures, accepted exceptions
and unverified criteria. For release binaries/images use `docs/RELEASING.md`;
mocked release-tool tests do not establish actual image builds or runtime health.

---

## 2. Backend Tests (Go)

### Issue #52–#67 regression coverage

See [the fix and verification record](ISSUE_FIXES_52_67.md) for the issue-to-test
mapping and the executed dual-engine/browser evidence. The lease-fencing
regressions require real MariaDB in addition to SQLite; a package pass with
MariaDB skips is not sufficient. With `TEST_MARIADB_DSN` set to a **disposable**
database, run the following focused gate (never print the DSN):

```bash
go test -race -count=1 -timeout 40m -v ./internal/adapters/repository/ \
  -run 'Lease|LocalHeartbeat|ClaimBatch|ConfigApplyPushLookupLifecycle|BackupImportNotificationLinkFidelity|MariaDBMigrationOwnership'
```

Require named `/mariadb` passes for the expired-lease refresh, same-worker
reacquisition and lock-wait cases. The renewal fixtures deliberately backdate a
still-live lease: MariaDB's second-precision `leased_at` can otherwise make an
immediate refresh a no-op with zero changed rows.

Rebuild the frontend **before** browser tests: the Playwright server builds Go
but can reuse an existing `web/dist`. New browser regressions live in
`web/tests/e2e/issue-monitor-form.spec.ts` and `issue-live-monitor.spec.ts`.
The latter explicitly labels mocked WebSocket/history/chart inputs; it tests
browser behavior, not real probe-to-hub transport.

### 2.1 Run All Tests

```bash
cd /path/to/uptime-phoenix
go test -race -count=1 ./...
```

- `-race` enables the Go race detector — catches data races in concurrent code
- `-count=1` disables test caching — always run fresh
- Expected: `Go test: NNN passed in M packages` with 0 failures

### 2.2 Run Specific Package Tests

```bash
# Only core services
go test -v ./internal/core/services/...

# Only a specific test
go test -v -run TestRollup1m ./internal/core/services/

# Checker tests
go test -v ./internal/adapters/checker/...

# Uptime Kuma importer (SQLite fixtures; engine=sqlite default)
go test -race -count=1 ./internal/adapters/importer/uptimekuma/

# Manual Kuma conversion (never against production Phoenix DB):
#   go run ./cmd/kuma-import --input /path/kuma.db --output /tmp/phx.json
#   go run ./cmd/kuma-import --engine mariadb --dsn "$KUMA_RO_DSN" --output /tmp/phx.json
# See docs/KUMA-IMPORT.md.

# Certificate-alert + maintenance timezone unit tests live under:
#   go test -race -count=1 ./internal/core/services/ -run 'Certificate|Maintenance|Timezone|Cron'
# Subscription + OG meta:
#   go test -race -count=1 ./internal/core/services/ -run 'Subscribe|NotifyIncident|NotifyMaintenance'
#   go test -race -count=1 ./internal/adapters/http/ -run 'StatusPageMeta|Inject'
#   go test -race -count=1 ./internal/adapters/auth/ -run 'SubscriberToken'

# Repository tests
go test -v ./internal/adapters/repository/...

# Probe key provisioning: real filesystem creation/load/restart, concurrent
# no-replace publication, permissions and CLI; encrypted DB/key reopen runs
# SQLite and MariaDB when TEST_MARIADB_DSN is set.
go test -race -count=1 ./internal/adapters/auth ./cmd/phoenix-probe-key ./internal/adapters/repository -run 'ProbeSecretKey|KeyCommand|PreparedProbeConfigFileKey'

# HTTP handler tests
go test -v ./internal/adapters/http/...

# Middleware tests
go test -v ./internal/adapters/http/middleware/...
```

### 2.3 Run with Coverage

```bash
go test -race -count=1 -coverprofile=coverage.out ./...
go tool cover -func=coverage.out | tail -1
# Shows: total: (statements) XX.X%
```

### 2.4 Test File Locations

| Area | Test Files |
|---|---|
| Domain services | `internal/core/services/*_test.go` |
| Auth | `internal/core/services/auth_service_test.go` |
| Heartbeat | `internal/core/services/heartbeat_service_test.go` |
| Aggregate | `internal/core/services/aggregate_service_test.go` |
| HTTP checker | `internal/adapters/checker/http_test.go` |
| DNS checker | `internal/adapters/checker/dns_test.go` |
| Monitor handler | `internal/adapters/http/handlers/monitor_test.go` |
| Auth handler | `internal/adapters/http/handlers/auth_test.go` |
| Rate limit | `internal/adapters/http/middleware/ratelimit_test.go` |
| Request ID | `internal/adapters/http/middleware/requestid_test.go` |
| WebSocket wire | `internal/adapters/ws/wire_test.go` |
| WebSocket hub connect / `monitor.list` | `internal/adapters/ws/hub_monitorlist_connect_test.go` |

### 2.5 Writing New Tests

Follow existing patterns in the same package. Key rules:
- **Domain services:** mock ports with in-memory fakes (no DB, no HTTP)
- **Adapters:** integration tests with real DB when possible
- **Every exported function** should have at least one test
- Test names: `TestFunctionName_Scenario` (e.g., `TestRollup1m_EmptyHeartbeats`)

---

### 2.6 Multi-region contracts and disposable MariaDB

The local configuration semantic-validation contracts run with:

~~~bash
go test -race -count=1 ./internal/adapters/probe ./internal/core/services ./internal/adapters/repository -run 'LocalConfigValidation|ValidateNotificationTemplateDoesNot'
~~~

They cover the installed checker/provider inventory, the local token-free push
exception, effective checker overrides, disabled entries, structured templates,
timezone/cron/proxy syntax, unsupported capabilities, cancellation and secret-safe
errors. No checker `Check` or provider `Send` is invoked. With `TEST_MARIADB_DSN`
set, both engines prove exact encrypted revision validation after reconnect,
rejection of invalid newer content without fallback, and unchanged protected history.
Validation grants no activation or delivery authority; network/resource readiness,
current source/assignment fencing and durable activation require separate tests.

The local configuration construction contracts run with:

~~~bash
go test -race -count=1 ./internal/adapters/repository ./internal/adapters/probe ./internal/core/services -run 'LocalConfig'
~~~

Set `TEST_MARIADB_DSN` as below to execute both source-read engines. The tests
build protected snapshots from persisted assignments and dependencies, including
paused work, removed/re-added generations, inherited contact, disabled/empty
escalation policies, target visibility, templates, proxy credentials and exact
maintenance links. Unlinked and remote-only windows cover no local monitor.
A coordinated writer edits monitor and channel configuration between source reads;
the read transaction must return one complete version on both databases, including
MariaDB with a READ COMMITTED session default. Exact retries preserve ciphertext,
source changes at the same revision conflict, and a higher revision retains old
bytes. These tests do not activate configuration or authorize provider I/O.

The protected prepared-configuration contracts run with:

~~~bash
go test -race -count=1 ./internal/adapters/repository/... ./internal/adapters/auth ./internal/adapters/probe ./internal/core/services -run 'PreparedProbeConfig|ProbeConfig|ConfigInspector|ConfigSnapshot|ConfigTransfer|ProbeRegistryContract'
~~~

Set `TEST_MARIADB_DSN` as below to execute both engines. Migration 047 retains
complete original documents as AES-256-GCM ciphertext with authenticated identity
metadata. Tests cover exact-byte restart readback, local/remote decoder isolation,
randomized encryption, wrong-key/tamper rejection, immutable/idempotent revisions,
concurrent writers over two connections, stale revisions, changed authority,
failed-insert rollback, SQL constraints, migration cycles and guarded downgrade.
No snapshot is activated and no delivery work is created. Latest corruption must
fail without falling back to old credentials. The down migration refuses every
retained row; stop all writers for either direction. These tests inject a key;
durable key provisioning and runtime activation remain separate work.

The source alert identity and populated migration contracts run with:

~~~bash
go test -race -count=1 ./internal/adapters/repository/... -run 'AlertSource|RegionalAlert|SQLiteMigrationRebuild'
~~~

Migration 046 preserves legacy alert IDs/tokens and escalation progress while
adding stable source UUIDs and lifecycle versions. Contracts exercise failed
writes, concurrent/idempotent transitions, restart, version exhaustion, scoped
source lookup, deleted-ID preservation and a failed SQLite rebuild. Downgrade
refuses IDs referenced by regional incidents. Unreferenced mappings may reset on
an explicit downgrade/re-upgrade; stop all writers for either direction.

The atomic delivery-outbox storage contracts run with:

~~~bash
go test -race -count=1 ./internal/adapters/repository/... -run 'DeliveryOutbox|DeliveryClaimSnapshotConflict|RegionalIncidents|LocalHeartbeat|ProbeRegistryContract'
~~~

`TestDeliveryClaimSnapshotConflict/mariadb` needs a server that enforces
`innodb_snapshot_isolation`: the CI and chart image `mariadb:11` (11.8) does,
11.4 does not, and the test skips there. The MariaDB gate requires it. One due
row is claimed 200 times while four paced writers commit changes to the 63
leased rows the claim's locking scan must pass. Without the claim's retry, the
scan fails with Error 1020 within a few rounds. With it, every claim must
succeed, raise the attempt exactly once, and leave the passed rows untouched.

Set `TEST_MARIADB_DSN` as below to run both engines. Migration 045 adds source
work without changing legacy alerts or heartbeat partitions. Tests inject failures
at incident, queue, outcome and completion writes; verify complete rollback,
expired-lease restart, stale-worker rejection, idempotent completion, due-time
boundaries, immutable context after history pruning, cross-probe/generation
isolation, concurrent claims from independent connections, and guarded downgrade.
The migration refuses downgrade with any queued work or source receipt, including
terminal rows. Stop all application writers for schema changes. The tests call
the storage ports directly; they do not establish a running provider consumer or
close the existing dispatcher's crash gap.

Assignment-scoped alert contracts run with:

~~~bash
go test -race -count=1 ./internal/adapters/repository/... -run 'RegionalAlert|SQLiteMigrationRebuild'
go test -race -count=1 ./internal/core/services -run 'Assignment|Alert|Escalation|Throttle'
~~~

Set TEST_MARIADB_DSN as below to execute both engines. Migration 044 tests
preserve populated alerts, acknowledgement metadata, escalation leases, foreign
keys and deleted-ID high-water marks across upgrade/downgrade. Remote or later
assignment-generation history blocks downgrade. SQLite rebuilds must execute
inside one transaction; startup does this automatically. Stop application writers
before schema changes on either engine.


Use a disposable MariaDB container for repository tests, which truncate their
database. The example credentials below are only for this localhost-bound test
server. Docker Desktop, Colima or a Linux Docker daemon can supply the selected
context; no personal context name is required.

```bash
docker run -d --name phoenix-mr-validation \
  -p 127.0.0.1:43306:3306 --tmpfs /var/lib/mysql \
  -e MARIADB_ROOT_PASSWORD=phoenix-local-test-root \
  -e MARIADB_DATABASE=phoenix_ci -e MARIADB_USER=phoenix \
  -e MARIADB_PASSWORD=phoenix mariadb:11

# Wait until this succeeds before continuing.
docker exec phoenix-mr-validation healthcheck.sh --connect --innodb_initialized
docker exec -i -e MYSQL_PWD=phoenix-local-test-root phoenix-mr-validation mariadb -uroot <<'SQL'
GRANT ALL PRIVILEGES ON `phoenix_migration_%`.* TO 'phoenix'@'%';
GRANT PROCESS ON *.* TO 'phoenix'@'%';
SQL

GOTOOLCHAIN=go1.27.5 TEST_MARIADB_DSN='phoenix:phoenix@tcp(127.0.0.1:43306)/phoenix_ci?parseTime=true&loc=UTC&multiStatements=true' \
  go test -race -count=1 -timeout 40m ./internal/adapters/repository/...

# Remove only this disposable test container.
docker rm -f phoenix-mr-validation
```

Use a separate fresh database for each external runtime campaign. Build the app,
probe and administration binaries from the same candidate and follow §1.1 to
exercise enrollment, sharded ownership, real delivery and partition recovery.

The environment name is exactly `TEST_MARIADB_DSN`. The unsupported spelling
`MARIADB_TEST_DSN` now makes the repository test process fail. Without either
variable, ordinary local tests deliberately skip MariaDB; a package-level PASS
therefore does not prove both engines ran. For acceptance, capture `go test -json`
and verify the relevant `/mariadb` or `_MariaDB` cases have `pass` events, not
`skip` events. Also confirm the selected test names ran: a malformed `-run`
expression can return success with `[no tests to run]`.

Startup migration tests create and drop isolated `phoenix_migration_*` schemas
on that disposable server. The test principal needs the prefix-scoped grant
above in addition to access to `phoenix_ci`. Missing permissions fail these
tests; they do not silently skip them. CI and `m6_dual_engine_gate.py` provision
the same grant. This grant is for test servers only, not application deployment.
The replay/delete lock-observer tests also require `GRANT PROCESS ON *.* TO
'phoenix'@'%';` on that disposable server. Both automated paths supply it. CI
allows 40 minutes per race-test package; the former 15-minute repository limit
could expire while ordinary migration fixtures were still making progress.

### Lease deadlock, reconnect and watchdog regressions (#256–#258)

The reconnect tests exercise a failed dial, a short session following a
validated health frame, another failed dial, and an immediate post-health close.
The expected failure counts are `[1, 1, 2, 3]`. The TLS/WebSocket test uses a
degraded frame to establish contact. The watchdog test covers a cut 13 seconds
after a healthy frame, leaving 77 seconds on the 90-second loss timer.

```sh
go test -race -count=1 ./internal/core/services ./internal/adapters/probe ./internal/bootstrap \
  -run 'Issue257|Issue258|ReconnectDelay|ProbeWatchdog|ProbeConnector'
```

Use the disposable MariaDB setup above for the lease tests. The test user
needs `PROCESS` to observe native lock waits. Set the database session time
zone to UTC. The Go driver's `loc=UTC` parameter controls Go timestamp decoding.

```sh
: "${TEST_MARIADB_DSN:?Set an owned disposable MariaDB test database}"
go test -race -count=1 -timeout 40m -json ./internal/adapters/repository \
  -run '^TestIssue256|^TestMonitorDeleteConcurrencyDiagnostic$'
```

Check the JSON for zero skips. `TestIssue256NativeClaimDeadlock` observes a
real lock wait and exactly one 1213 victim, then checks that both leases
committed with epoch 1. `TestIssue256NativeSnapshotConflict` exercises MariaDB
error 1020 through a stale snapshot. The driver-injection tests cover retry
limits, cancellation, fresh authority checks and ambiguous commits. Check the
`/mariadb/claim` and `/mariadb/refresh` cases of
`TestIssue256LeaseAmbiguousCommitDoesNotReplay` and the
`DeleteVersusWorkerLeaseLifecycle` case of `TestMonitorDeleteConcurrencyDiagnostic`.

### 2.7 External fixture tests (Redis, MongoDB, edge disk-full)

These tests skip unless their fixture is supplied, so an ordinary `go test ./...`
does not prove them. Point each one only at a scratch server or an isolated
filesystem you own; none of them needs Docker.

| Fixture | Env var | Tests | Runs |
|---|---|---|---|
| Redis | `PHOENIX_TEST_REDIS_URL` (for example `redis://127.0.0.1:6379/15`) | `TestCredentialRedis*` (middleware), `TestDatabaseChecker_Check_Redis_RealServer` (checker) | `go test -race ./internal/adapters/http/middleware ./internal/adapters/checker -run 'Redis'` |
| MongoDB | `UPTIME_PHOENIX_TEST_MONGODB_URI` (for example `mongodb://127.0.0.1:27017/`) | `TestDatabaseChecker_Check_MongoDB_RealServer*` | `go test -race ./internal/adapters/checker -run 'MongoDB'` |
| Edge disk-full (T20) | `PHOENIX_EDGE_DISK_FULL_TEST=1` with `TMPDIR=/data` on a private tmpfs | `TestEdgeDiskFullCriticalCommit` | see below |

The checker cases expect `UP` plus exactly one session-pool and one storage
observation. A Redis server with `maxmemory 0` reports the storage observation as
an `error` condition (capacity unknown); that is the documented behavior, not a
failure, and availability stays `UP`.

The disk-full test refuses to run unless `/data` is a tmpfs and `TMPDIR=/data`.
On Linux without Docker, give it a private mount namespace so the tmpfs is
invisible to the host and disappears when the test exits:

~~~bash
go test -c -race -o /tmp/edge.test ./internal/adapters/repository/edge
sudo unshare --mount --propagation private sh -c '
  mkdir -p /data && mount -t tmpfs -o size=48m,mode=0700 tmpfs /data &&
  chown "$SUDO_UID:$SUDO_GID" /data &&
  cd internal/adapters/repository/edge &&
  exec setpriv --reuid="$SUDO_UID" --regid="$SUDO_GID" --init-groups \
    env TMPDIR=/data PHOENIX_EDGE_DISK_FULL_TEST=1 \
    /tmp/edge.test -test.run "^TestEdgeDiskFullCriticalCommit$" -test.count=3 -test.v'
sudo rmdir /data   # only if the mkdir above created it
~~~

The OpenSSH sandbox tests (`PHOENIX_M8_SSH_SANDBOX`) are different: they need
the pinned fixture image and the Docker runner in
`scripts/m8_binary_stage_ssh_sandbox.py`, as described in the M8 sections above.


### Real ECS and Kafka MCP receivers (opt-in)

Run the paired receiver gate from a Phoenix checkout with Go, Python 3, and
the three projects' Go module caches available. Pass clean receiver worktrees
at ECS `381dba1` and Kafka `204891a`; the script checks the exact revisions and
does not fetch or modify either worktree.

```bash
bash scripts/test-federation-receivers.sh ../ecs-phoenix-ext ../kafka-phoenix-ext
```

The gate uses Go test overlays to run both production receiver muxes with
in-memory snapshots and test-only signing material. A real MCP client uses
one Phoenix `/api/mcp` endpoint to list and call both summaries. It checks the
registered Service target before mapping it to an IPv4 loopback listener, then
exercises schema/identity compatibility, redaction, the Kafka read ceiling,
one-source timeout, a revoked grant with a cached tool name, and federation
disabled. It also runs the combined tool with a SQLite-backed monitor and
verifies that an ECS timeout preserves the monitor and Kafka evidence.

`TestFederationRollbackRealReceivers` switches between two instances of the
production HTTP router at the same origin. Only the federation IDs change.
With the same read-scoped key, grants and clients, it checks the published
`/api/extensions/:id/call/mcp` paths and reads the fixture values from both
direct gateways before and after rollback. The federated summaries must
match the direct readings before rollback. Afterwards, both federated names
disappear from `/api/mcp`, and calling the cached names must return an
unknown-tool error. A test-only DNS resolver and loopback bridge verify the Service host
and path, then use the local receiver's Host for its MCP listener.

The gate requires explicit passes for both Phoenix tests and both receivers.
It preserves logs in its temporary directory on failure. Normal `go test ./...`
skips the two opt-in Phoenix tests.

This gate does **not** test cluster DNS, Kubernetes Service routing,
NetworkPolicy enforcement, or a live Kafka broker or ECS backend. For deployed
acceptance, use a disposable namespace in an explicitly selected test context
with a policy-enforcing CNI. Verify the actual API pod can call both registered
Services with the intended egress and ingress rules, and that removing a
required receiver ingress rule makes only that receiver unavailable. Repeat
revocation across API pods and roll the pilot off while keeping both direct
gateways available. Record versions and outcomes, not credentials or payloads.

`scripts/f02-cluster/` automates that deployed acceptance (#385). Run it as
root on a disposable host only:

```bash
sudo HELM=$(command -v helm) scripts/f02-cluster/run.sh /var/tmp/f02-work \
  ../ecs-phoenix-ext ../kafka-phoenix-ext
```

The harness covers the following:

- **Cluster.** It provisions a throwaway k3s cluster with Calico and a
  private kubeconfig. It proves policy enforcement with positive and
  negative controls before deploying.
- **Deployment.** It installs the chart in modes `all` and `split`, with two
  API pods and the pinned receiver handlers serving fixtures behind real
  ClusterIP Services.
- **Checks.** It runs `acceptance.py` against each mode. The script covers
  federation, receiver claims, DNS, endpoints and traffic, a per-receiver
  deny and restore, revocation across replicas (including in-flight), and
  rollback.
- **Cleanup.** It removes only what the run created.

The fixtures are synthetic: this exercises the production handlers, not live
ECS or Kafka backends. See `scripts/f02-cluster/README.md` for the safety
model, host adjustments and the policy gaps the run reports.

## 3. Frontend Checks (Svelte)

### 3.1 Build

```bash
cd web
bun install --frozen-lockfile   # Install deps (if node_modules missing)
bun run build                   # Production build — catches TS errors, missing imports
```

Expected: `✓ built in X.XXs` with no errors. Warnings about pre-existing
issues (paraglide, async_hooks) are acceptable.

### 3.2 Type Check

```bash
cd web
bunx svelte-kit sync && bunx svelte-check --tsconfig ./tsconfig.json
```

Known pre-existing errors (NOT blockers):
- `Cannot find name 'process'` in test files — missing `@types/node`
- `File .../paraglide/messages/_index.js is not a module` — paraglide build artifact
- `.ts extension` warnings — SvelteKit handles this

**Blockers:** any error in `src/routes/` or `src/lib/` (NOT in `tests/` or `node_modules/`).

### 3.3 Lint

```bash
cd web
bun run lint    # prettier --check . && eslint .
```

To auto-fix formatting:
```bash
bun run format  # prettier --write .
```

---

## 4. Linting

### 4.1 Go (golangci-lint)

```bash
cd /path/to/uptime-phoenix
golangci-lint run
```

Install if missing:
```bash
go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.15.0
```

Match CI instead of drifting: CI pins `v2.15.0`
(`.github/workflows/ci.yml`, `golangci/golangci-lint-action`). Install that exact version
when you want local results to agree with the PR gate.
The `/v2` module path is required for v2 releases; the old path cannot install
this version. `make lint-backend` and `make gate-full` use the same pinned installer
when the binary is missing.

**If it panics rather than linting.** A build of `golangci-lint` older than the Go
stdlib it is asked to analyse crashes with a type-checker error inside the standard
library (e.g. `could not import math/rand/v2 ... method must have no type
parameters`) followed by a `go/types` stack dump and exit 2. That is a toolchain
mismatch, not a code defect, and it is easy to misread as "the linter is broken
here, use the `go vet` fallback". Align the toolchain with `go.mod` (currently
`go 1.27.5`) instead:

```bash
GOTOOLCHAIN=go1.27.5 golangci-lint run
```

The same pin the MariaDB contract suites in §2 use. `go vet` and `gofmt -l`
are unaffected by this and remain the fallback only when the binary is genuinely
absent.
Common warnings to fix:
- `unparam` — unused function parameters → use `_` or remove
- `SA1029` — using string as context key → define custom type
- `SA1019` — using deprecated API → find replacement
- `errcheck` — unchecked errors → add `if err != nil`

Pre-existing warnings (do NOT fix unless touching that file):
- `grpc.go` — deprecated `grpc.DialContext` / `grpc.WithBlock`
- `ws.go` — string context key for JWT

### 4.2 Frontend (ESLint + Prettier)

```bash
cd web
bun run lint
bun run format  # auto-fix
```

---

## 5. Build Verification

### 5.1 Go Binary (CGO_ENABLED=0)

```bash
cd /path/to/uptime-phoenix
CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o bin/uptime-phoenix ./cmd/app
```

This verifies:
- No CGO dependency slipped in
- All imports resolve
- The binary compiles for the target platform

### 5.2 Frontend Production Build

```bash
cd web
bun install --frozen-lockfile && bun run build
```

Output goes to `web/build/` (or `.svelte-kit/output/`). This is what gets
embedded into the Go binary via `//go:embed web/dist`.

### 5.3 Full Stack Build

```bash
cd /path/to/uptime-phoenix
make build
```

This runs both `build-backend` and `build-frontend`.

---

## 6. Docker Compose Smoke Test

```bash
cd /path/to/uptime-phoenix

# Build and start (detached)
docker compose up -d --build

# Wait for healthy
docker compose ps    # Both should show "healthy"

# Test health endpoint
curl -sf http://localhost:3000/api/health/live
# Expected: {"status":"ok"}

# Test bootstrap login
curl -sf -X POST http://localhost:3000/api/auth/login \
  -H 'Content-Type: application/json' \
  -d '{"username":"admin","password":"ChangeMe123!"}'
# Expected: {"token":"..."}

# Open in browser
open http://localhost:3000

# Cleanup
docker compose down -v
```

### Environment Variables (defaults in docker-compose.yml)

| Variable | Default | Description |
|---|---|---|
| `DB_ENGINE` | `mariadb` | `mariadb` or `sqlite` |
| `DB_DSN` | auto-set | Connection string |
| `BOOTSTRAP_USERNAME` | `admin` | First user |
| `BOOTSTRAP_PASSWORD` | `ChangeMe123!` | First password |
| `JWT_SECRET` | auto-set | JWT signing key |
| `LOG_LEVEL` | `debug` | `debug/info/warn/error` |
| `MODE` | `all` | `all/api/worker` |

---

## 7. Helm Chart Validation

```bash
cd /path/to/uptime-phoenix

# Lint
helm lint charts/uptime-phoenix

# Template (dry-run, single mode)
helm template uptime-phoenix charts/uptime-phoenix

# Template (multi-pod mode)
helm template uptime-phoenix charts/uptime-phoenix \
  --set scaling.mode=multi \
  --set redis.enabled=true \
  --set redis.host=redis.example.internal

# Template (CPU HPA; add hpa.wsConnections.enabled=true only with prometheus-adapter)
helm template uptime-phoenix charts/uptime-phoenix \
  --set mode=api \
  --set hpa.enabled=true

# Template (official Valkey subchart)
helm template uptime-phoenix charts/uptime-phoenix \
  --set mode=split \
  --set database.engine=mariadb \
  --set mariadb.enabled=true \
  --set valkey.enabled=true

# Template (production split + shards + Valkey overlay)
helm template uptime-phoenix charts/uptime-phoenix \
  -f charts/uptime-phoenix/values-production-split.yaml \
  --set mariadbExternal.password=ci

# Template (external Redis URL from an existing Secret)
helm template uptime-phoenix charts/uptime-phoenix \
  --set redis.enabled=true \
  --set redis.existingSecret=phoenix-redis

# Template (MariaDB mode, in-release server + persistence)
helm template uptime-phoenix charts/uptime-phoenix \
  --set database.engine=mariadb \
  --set mariadb.enabled=true

# Template (the checked-in in-release MariaDB overlay)
helm template uptime-phoenix charts/uptime-phoenix \
  -f charts/uptime-phoenix/values-internal-mariadb.yaml

# Render matrix + assertions (what gate-full and CI run).
# This is more than "does it render": it fails if mariadb.enabled=true does not
# produce a StatefulSet/PVC/NetworkPolicy, if the DSN is not wired to the
# in-release Service, if the MariaDB Pod carries the labels the all-in-one
# Service selects on, or if the ambiguous database configs stop failing loudly.
make helm-validate
```

### 7.1 Live MariaDB check (kind / minikube / any cluster with a StorageClass)

`helm template` cannot see the two failure modes that mattered here: a generated
credential that differs between the Secret and the ConfigMap, and a client binary
that does not exist in the image the chart pins. Deploy it:

```bash
minikube start --driver=docker
kubectl create namespace phoenix-mariadb
helm upgrade --install e2e ./charts/uptime-phoenix -n phoenix-mariadb \
  --set database.engine=mariadb --set mariadb.enabled=true --set ingress.enabled=false \
  --set mariadb.persistence.size=1Gi --set mariadb.resources.requests.memory=256Mi

# 1. Both Pods Ready (the app Pod only becomes Ready if /api/health/ready, which
#    pings the database, passes).
kubectl -n phoenix-mariadb get pods,pvc

# 2. Migrations really ran on the PVC-backed server.
kubectl -n phoenix-mariadb logs deploy/e2e-uptime-phoenix | grep -c 'Applying migration'   # 34

# 3. The initContainer gated on an authenticated connection, not on TCP.
kubectl -n phoenix-mariadb logs deploy/e2e-uptime-phoenix -c wait-for-mariadb

# 4. Persistence: delete the database Pod and confirm the schema survives the
#    rescheduled Pod's re-attach of the same claim.
kubectl -n phoenix-mariadb delete pod e2e-uptime-phoenix-mariadb-0
kubectl -n phoenix-mariadb wait --for=condition=Ready pod/e2e-uptime-phoenix-mariadb-0

# 5. Chart smoke tests (API health + authenticated DB probe).
helm test e2e -n phoenix-mariadb --logs

# 6. Credential retention: an upgrade must not change the generated values.
helm upgrade e2e ./charts/uptime-phoenix -n phoenix-mariadb --reuse-values
kubectl -n phoenix-mariadb get secret e2e-uptime-phoenix -o go-template \
  '{{ len .data.mariadb-root-password }}'   # still 44 (32 chars, base64)
```

**Verify:**
- No template rendering errors
- All YAML is valid
- ConfigMap has correct env vars
- `mariadb.enabled=true` renders `statefulset-mariadb.yaml`,
  `service-mariadb.yaml` and the MariaDB PVC, and `db-dsn` targets
  `<release>-mariadb:3306` (until 2026-09 this flag rendered a PVC and a DSN for
  a server that nothing deployed — `make helm-validate` now asserts it)
- The MariaDB Pod does **not** carry `app.kubernetes.io/name: uptime-phoenix`
  alone: the all-in-one Service selects on name+instance, so a colliding label
  would send Phoenix HTTP traffic to the database
- Deployment has correct image, ports, probes
- API / worker / all-in-one pod templates have `checksum/config` and
  `checksum/secret` annotations; changing `config.logLevel` (or a secret
  value such as `oidc.clientSecret`) changes those hashes
- Internal Redis mode renders a Redis StatefulSet/Service/Secret and Phoenix's
  `REDIS_URL` references the Secret's `uri` key
- Service matches Deployment ports

---

## 8. Playwright E2E Tests

### 8.1 Prerequisites

```bash
cd web
bun install --frozen-lockfile
bunx playwright install --with-deps chromium
```

### 8.2 Running E2E Tests

**Requires a running Uptime Phoenix instance** (either `docker compose up` or `make run`).

```bash
cd web

# Set the API URL (default: http://localhost:3000)
export PHOENIX_API_URL=http://localhost:3000

# Run all E2E tests
bun run test:e2e

# Run specific test
npx playwright test --config=tests/e2e.config.ts tests/e2e/01-auth.spec.ts

# Run with UI (interactive)
npx playwright test --config=tests/e2e.config.ts --ui

# Run headed (see browser)
npx playwright test --config=tests/e2e.config.ts --headed
```

### 8.3 Existing E2E Specs

| Spec | What It Tests |
|---|---|
| `01-auth.spec.ts` | Login flow, JWT, 2FA challenge |
| `02-monitor-crud.spec.ts` | Create/edit/delete monitors |
| `14-oauth-consent.spec.ts` | MCP app consent page: fixed sign-in continuation, not-enabled state on the real server, and (with only the two consent endpoints stubbed) one exact decision, an administrator's chosen permissions, no resend after an unclear answer, expiry and another tab's account change |
| `15-connected-apps.spec.ts` | Settings "Connected apps": hidden while the backend is disabled (real server), exact-cursor paging, unavailable registrations, one confirmed DELETE per disconnect, no automatic resend, and choosing each app without the page scrolling away |
| `issue-status-display.spec.ts` | Maintenance status and filter, pause and resume messages, folder status after a pause and a folder delete, an unanswered session check, a refused two-factor code, and the public status page: refresh, errors, custom CSS and tags |
| `16-probe-alert-channels.spec.ts` | A probe's own alert channels on its page: no list, save, hide target, refused stale save, clear, probe paused before or during a save, refusal for a pause that is already over, Local probe, non-admin |

### 8.4 Writing New E2E Tests

Create a new file in `web/tests/e2e/` following the naming pattern `NN-descriptive-name.spec.ts`.

```typescript
import { test, expect } from '@playwright/test';
import { login, API_BASE } from './helpers';

test.describe('Feature Name', () => {
  test.beforeEach(async ({ page }) => {
    await login(page); // Login first
  });

  test('should do something', async ({ page }) => {
    await page.goto('/dashboard');
    await expect(page.locator('h1')).toHaveText('Dashboard');
  });
});
```

---

## 9. Manual Testing Checklist

When automated tests aren't sufficient, verify these flows manually.

### 9.1 Auth Flow
- [ ] Register a new user
- [ ] Login with correct credentials
- [ ] Login with wrong password → error message
- [ ] Enable 2FA → scan QR → verify TOTP code
- [ ] Logout → redirected to login page
- [ ] JWT expires → redirected to login

### 9.2 Monitor CRUD
- [ ] Create HTTP monitor (https://example.com, GET, 200-299)
- [ ] Create TCP monitor (hostname:port)
- [ ] Create Ping monitor (requires ICMP permissions on Linux)
- [ ] Edit monitor name/config
- [ ] Delete monitor
- [ ] Monitor appears on dashboard with status pill
- [ ] Heartbeats appear after check interval

### 9.3 Dashboard
- [ ] Stats cards show correct counts (total/up/down)
- [ ] Monitor cards update in real-time via WebSocket
- [ ] Connection indicator shows "connected"
- [ ] Reconnection works after server restart
- [ ] Dashboard leaves skeleton cards once monitors exist (must not hang on "No monitors" after WS connect; `monitor.list` must not be drop-on-full)

### 9.4 Notifications
- [ ] Add Telegram notification (bot_token + chat_id)
- [ ] Add Discord notification (webhook_url)
- [ ] Add Webhook notification (custom URL)
- [ ] Create Discord, SMTP, Webhook, and LINE message templates; insert Uptime Phoenix variables and verify the rendered preview
- [ ] Discord template: customize UP/DOWN/PENDING/MAINTENANCE/certificate colors, title link, footer, timestamp, and ordered inline/full-width fields
- [ ] Switch the Discord preview between Monitor alert and Group alert; monitor-only fields disappear for groups and group condition/threshold fields disappear for monitors
- [ ] Send monitor and folder transitions through the same Discord template; verify the delivered embed matches the preview structure and uses the correct scope variables
- [ ] Create an SMTP HTML template with a plain-text fallback; verify the preview switches between desktop, mobile, and fallback text without loading remote images
- [ ] Send monitor and folder transitions through the SMTP HTML template; verify the message is `multipart/alternative`, dynamic values are escaped in HTML, and both MIME parts contain the correct scope values
- [ ] Preview and deliver a monitor recovery: `started_at`, `duration`, and `tags` match the persisted outage/tag data; switch to a folder alert and verify lifecycle, tag, and acknowledgement-only values are empty rather than sample data
- [ ] Reopen a legacy SMTP template with no provider config; verify it remains plain text and delivers exactly one `text/plain` body
- [ ] Select a matching template while creating/editing each supported notification; mismatched providers are not offered and the API rejects them
- [ ] Delete a selected template → the notification falls back to the provider default layout
- [ ] Webhook `json.*` variables remain valid JSON when monitor/message values contain quotes
- [ ] Test-send button fires test notification
- [ ] Edit notification config
- [ ] Leave "Include acknowledgement link" off (the default), trigger a DOWN, and confirm no ack URL/button is sent; turn it on and confirm Discord gets an Acknowledge button while other providers append `Acknowledge: …`
- [ ] On a monitor's detail page, leave "Include target" on (default) and confirm its alert carries the URL/host; turn it off for one monitor sharing a channel and confirm its alert omits the target while the sibling monitor still includes it
- [ ] On a Discord webhook, add extra Link buttons (label + URL or `{{ ack_url }}`) and confirm they appear under the embed
- [ ] Delete notification
- [ ] Assign notification to monitor
- [ ] Monitor goes DOWN → notification fires

### 9.5 Status Pages
- [ ] Create status page (slug, title, description)
- [ ] Assign monitors to status page
- [ ] Create incident on status page
- [ ] Resolve incident
- [ ] Active incident cannot be deleted; after resolution an admin can delete it from incident history
- [ ] View public status page at `/{slug}`
- [ ] Public page shows monitor statuses + uptime bars
- [ ] Public page shows monitors before a compact active-only incident section
- [ ] Resolved incidents do not consume space on the public status page
- [ ] Password-protected page requires access code
- [ ] Custom domain resolves correctly (if configured)

### 9.6 Aggregate Rollups
- [ ] After 1 minute: `heartbeat_1m` table has data
- [ ] After 10 minutes: `heartbeat_1h` table has data
- [ ] After 1 hour: `heartbeat_1d` table has data
- [ ] Uptime percentage is NOT hardcoded 100% (shows real data)

### 9.7 Settings
- [ ] Update user profile
- [ ] Change password
- [ ] Enable/disable 2FA (disable asks for the password and a current code)
- [ ] App settings persist

### 9.8 Maintenance Windows
- [ ] Create maintenance window (single or cron)
- [ ] Monitor shows "maintenance" status during window
- [ ] Notifications suppressed during maintenance

---

## 10. Regression Checklist by Area

When you change code in a specific area, run the corresponding checks.

### If you changed `internal/core/domain/`:
```bash
go build ./...                              # Domain compiles
go test ./internal/core/services/...        # Services still work
go test ./internal/adapters/...             # Adapters still work
```

### If you changed `internal/core/ports/`:
```bash
go build ./...                              # Everything compiles
go test ./...                               # All tests pass
```

### If you changed `internal/core/services/`:
```bash
go test -v ./internal/core/services/...     # Service tests pass
go build ./...                              # Adapters compile
```

### If you changed `internal/adapters/checker/`:
```bash
go test -v ./internal/adapters/checker/...  # Checker tests pass
go build ./...                              # Everything compiles
```

S3 health checks (`head_bucket` / `head_object` / `get_object`) must test
effects, not only status codes:

- `Validate` accepts hyphen and underscore bucket names; `_` cannot be used
  with `path_style=false`.
- A 200 signed probe is UP; 403 / 404 / connect errors / 301 redirects are DOWN.
- Underscore buckets send path-style (`/bucket` on the endpoint host), never
  `bucket.endpoint` as the Host header.
- `Authorization` is SigV4 (`AWS4-HMAC-SHA256`). Secrets never appear in
  `Message`. Redirects are not followed.
- `tls_ignore` against a self-signed target is UP; verification on is DOWN.
- No usage/quota config keys (`check_storage`) and no full-bucket listing.

Database capacity conditions (`check_session_pool` / `check_storage`) must test
effects, not only messages/status codes. `storage_scope=instance` must use the
instance-wide fixed query (not `current_database()` / `DATABASE()`) and report
condition scope `instance` for PostgreSQL/MySQL:

- `Validate` accepts only `ping` / `select_1`; no operator SQL is executed.
- Primary connect/ping/select failure is DOWN and emits no speculative capacity row.
- Over-threshold stays heartbeat UP and emits typed condition `warning` only after two consecutive samples.
- A `74%` then `77%` sequence after an 80% warning must **not** recover (hysteresis uses the stable state).
- Query/privilege failure stays heartbeat UP and emits condition `error` (never a silent skip).
- `LatencyMs` stops after the primary probe; `DurationMs` includes auxiliary queries.
- Capacity queries run on every primary check. Recommend a 30s+ monitor interval on busy engines.
- Warning/error and recovery require two consecutive samples; recovery also crosses the 5-point hysteresis boundary.
- The first warning/error sample stays unconfirmed (`state` empty): no chip, no REST row, no notify.
- Typed `condition.delete` must reach a memory-bus WebSocket client; REST snapshots must not overwrite newer live updates.
- Paused and maintenance monitors do not enter Needs attention merely because an unsampled condition becomes stale.
- Maintenance suppresses send without marking delivered; an all-channel failure remains retryable.
- Repository/API/WS tests assert UTC freshness, RBAC filtering, snake-case views, cursor secrecy, and stale derivation.
- Availability Insights, uptime, folders, badges, and public status are unchanged by a capacity warning.
- Dashboard **Card: Capacity** replaces the ping sparkline with session/storage meters on monitors that have conditions; other cards stay on response. The same preference applies to the wallboard.

### If you changed `internal/adapters/http/handlers/`:
```bash
go test -v ./internal/adapters/http/...     # Handler tests pass
go build ./...                              # Router compiles
```

### If you changed `internal/adapters/repository/`:
```bash
go test -v ./internal/adapters/repository/...  # Repo tests pass
go build ./...                                 # Everything compiles
```

### If you changed `web/src/routes/`:
```bash
cd web && bun run build                     # Build succeeds
cd web && bun run lint                      # Lint passes
```

### If you changed `web/src/lib/components/`:
```bash
cd web && bun run build                     # Build succeeds
cd web && bun run lint                      # Lint passes
```

### If you changed `web/src/lib/stores/`:
```bash
cd web && bun run build                     # Build succeeds
```

### If you changed `charts/`:
```bash
helm lint charts/uptime-phoenix                    # Chart is valid
helm template uptime-phoenix charts/uptime-phoenix        # Templates render
```

---

## 11. Common Failures & Fixes

### `go build` fails with import cycle
**Cause:** Code in `internal/core/` imported an adapter.
**Fix:** The hexagonal boundary is violated. Move the logic to the service layer
and use a port interface.

### `go test` fails with "interface not satisfied"
**Cause:** A mock/fake doesn't implement all methods of a port interface.
**Fix:** Check the interface definition in `internal/core/ports/` and add the
missing methods to your test double.

### `golangci-lint` reports `unparam` on new code
**Cause:** A function parameter is unused.
**Fix:** Use `_` for unused params: `func Foo(ctx context.Context, _ string) error`

### `bun run build` fails with "Cannot find module"
**Cause:** Missing import or package not installed.
**Fix:** `cd web && bun install --frozen-lockfile` then retry. If still failing, check the import path.

### `helm lint` fails
**Cause:** Template syntax error or invalid values.
**Fix:** `helm template uptime-phoenix charts/uptime-phoenix --debug` for detailed error output.

### Playwright test times out
**Cause:** Uptime Phoenix server not running or wrong URL.
**Fix:** Ensure `docker compose up` or `make run` is running, and
`PHOENIX_API_URL` is set correctly.

### Docker build fails on `go:embed`
**Cause:** Frontend build output not at `web/dist/`.
**Fix:** The Dockerfile must run `bun install --frozen-lockfile && bun run build` in the web/ directory
before the Go build stage. Check the Dockerfile multi-stage setup.

---

## Checklist for Agents

Before reporting ANY task complete, run through this. CI catches failures on PR/main,
but you still own this list for local work and for areas CI does not cover (smoke
suites, load, manual UI).

- [ ] `go build ./...` passes
- [ ] `go test -race -count=1 ./...` passes (all tests)
- [ ] `golangci-lint run` has zero warnings on NEW code (the codebase as a whole
      currently has pre-existing findings — see the banner at the top of this file;
      do not let new code add to that count, and do not feel obligated to fix
      unrelated pre-existing findings outside files you're already touching)
- [ ] `govulncheck ./...` reports no NEW reachable vulnerability introduced by your
      change (the toolchain/stdlib backlog described in the banner above is a
      separate, known issue)
- [ ] `cd web && bun run build` passes (if you touched frontend)
- [ ] `cd web && bun run lint` passes (if you touched frontend)
- [ ] `cd web && bun run test:e2e` passes (if you touched a critical user journey)
- [ ] `helm lint charts/uptime-phoenix` and `helm template uptime-phoenix charts/uptime-phoenix` pass
      (if you touched charts)
- [ ] No framework imports in `internal/core/` (hexagonal boundary)
- [ ] No new external dependencies without checking CGO-free
- [ ] If you added a monitor type: one file + one line in `registry.go`
- [ ] If you added a notification provider: one file + one line in `registry.go`
- [ ] If you touched the database: migration files (up + down) exist
- [ ] Error wrapping: `fmt.Errorf("doing X: %w", err)` preserves the chain
- [ ] Every exported function has a doc comment
- [ ] If this is a release: follow `docs/RELEASING.md` — release is a local, manual,
      owner-triggered procedure, never automated


### Local delivery cutover regression gate (2026-09-20)

`TestLocalDeliveryContract` composes the real heartbeat, alert, throttle and outbox
repositories with the dispatcher/consumer and a recording provider. It exercises
both SQLite and MariaDB when `TEST_MARIADB_DSN` is supplied. Keep the normal
bootstrap dispatcher enabled until the full M1 cutover acceptance work in
`docs/multi-region/IMPLEMENTATION_STATUS.md` is complete.

```bash
go test -race -count=1 ./internal/adapters/repository -run 'TestLocalDeliveryContract|TestProbeActivationLocksSourceThroughCommit|TestProbeInstallationRacesSnapshotWriter'
```

This gate asserts actual sends and their captured settings, maintenance continuity,
reminders, acknowledgement before a first send, recovery after acknowledgement,
durable summary retries, applied revision changes during an outage, immutable
channel selection, existing-045 lease preservation, and the 050 downgrade guard.
The activation test attempts writes on a second connection after the source read
and before receipt commit; a pre-activation edit alone does not prove this property.

Migration 050 requires stopping **all** API/worker writers on MariaDB while copying
and atomically replacing the outbox table. It preserves delivery IDs and leases.
Do not edit an already-applied migration to change an existing installation.
A populated attempt-zero cancellation intentionally blocks downgrade to 049.

Use an external UAT runner following §1.1 with a disposable database to
exercise bootstrap, two sharded workers, actual webhook calls, step-zero escalation,
acknowledgement, process restart and recovery. Record an initial failure and any fresh-database
retry separately, rather than describing a retry as an uninterrupted pass.

## M3 source stream-reset checkpoint

Run `rtk proxy go test -race -count=1 ./internal/adapters/repository/edge ./internal/adapters/probe ./internal/adapters/auth -run 'TestEdgeStreamReset|TestStreamReset'`.
These cases use real SQLite, protected certificate material and TLS/WebSocket
connections. They cover WAL-only evidence, authenticated archives, sync/backup/
late-transaction failure, exact retry, capacity, guarded downgrade, epoch chains,
certificate resealing and restart with unchanged pin/token/bootstrap files.
The publication retry regression keeps directory sync failing after an archive
is already visible; reset must preserve the original live epoch. Tests do not
claim to simulate an actual machine power cut. See
[source reset evidence](multi-region/M3_SOURCE_RESET_ACCEPTANCE.md) and the hub/CLI
acceptance below; the older compiled replay/certificate run was only a source
checkpoint regression check.

## M3 hub stream reset and operator recovery

Run `rtk proxy go test -race -count=1 ./internal/adapters/repository ./internal/adapters/probe ./cmd/probe -run 'TestProbeStreamReset|TestStreamReset|TestProbeResetCLI'`.
Set the documented `TEST_MARIADB_DSN` to a disposable live engine and verify its
named cases ran; a skipped engine is not acceptance. Tests cover stale parent/
child leases, both transaction rollback boundaries, history/ciphertext retention,
UNKNOWN current state, exact retries, closed metadata, unresolved rotations and
populated downgrade refusal. The source CLI exercises a pending archive failure
and lost post-commit output through real startup.

Build the app, probe and phoenix-probe-admin binaries and exercise replay and
stream reset through an external process runner (§1.1) on a fresh disposable DB.
Keep reset and rotation scenarios separate; their unresolved overlap intentionally
blocks reset. This process test exercises both recoverable restart orderings,
metadata-only receipts, archive integrity, UNKNOWN before peer confirmation,
actual authenticated completion and independent sequence one in old/new streams.
Diagnostic SQLite readers must close explicitly; read a published archive with
`mode=ro&immutable=1` so verification cannot create sidecars. See
[hub reset acceptance](multi-region/M3_HUB_RESET_ACCEPTANCE.md).

## M3 bounded shutdown and pressure

Run `rtk proxy go test -race -count=1 ./cmd/probe ./internal/adapters/probe ./internal/adapters/scheduler ./internal/core/services ./internal/adapters/notifier -run 'EdgeHealthPressure|EdgeRuntime_RealTLS_ReplayBatchAndACK|EdgeRuntimeQuiescence|EdgeDrainRejects|EdgeSchedulerAndProviderQuiescence|SourceDeliveryQuiescence|SMTP'`.
The real SQLite/TLS cases test withheld versus committed ACKs, rejected new
sessions, joined management callbacks and a fixed source prefix. Real HTTP checks
and provider calls must finish and commit during quiescence, or honor cancellation
when their grace ends. A canceled check must not invent a DOWN observation.
Pressure crosses the exact 80% threshold; declared gaps clear only after ACK.
SMTP cases cover cancellation before a greeting, during DATA receipt and before
connecting, plus existing MIME/recipient/template behavior and TLS refusal.

Add `--verify-shutdown` to the compiled `--verify-replay` process smoke. Each edge
termination must finish within 25 seconds; the report captures actual latency,
durable target/cursor, flushed versus retained state and exact remaining bytes.
Both healthy flush and offline retention must occur. Completed in-flight checks
may legitimately advance the high-water mark during shutdown; compare retained
bytes and monotonic progress rather than assuming no new final result commits.
See [shutdown acceptance](multi-region/M3_SHUTDOWN_ACCEPTANCE.md). This does not
prove metadata cleanup or the complete fifteen-minute M3 partition.

## M3 source metadata and physical storage bounds

Run `rtk proxy go test -race -count=1 -v ./internal/adapters/repository/edge -run 'TestEdgeMetadata|TestEdgeStorage'`.
Use real encrypted payloads to exhaust the separate 64 MiB metadata quota. Assert
the selected revision and counter roll back, old eligible history frees capacity,
active references and pending/leased deliveries survive, and queued telemetry
stays byte-for-byte unchanged. Exercise populated migration 010 down/up and refusal
after old config retirement, including an existing oversized store.

The physical tests log actual DB/WAL sizes over repeated cycles. An independent
SQLite reader pins a snapshot across writes: once the WAL admission threshold is
reached, `CheckWritable` and new writes must fail without growing the file, then
recover after the reader releases. The 16 MiB admission threshold allows one
transaction's additional frames; `journal_size_limit` alone is not a hard quota.
See [storage acceptance](multi-region/M3_STORAGE_BOUNDS_ACCEPTANCE.md).

## M3 complete partition process acceptance

Use fresh app/probe/admin binaries and a new disposable MariaDB schema with an
external runner (§1.1). Cover replay, history, watchdog, command delivery and
bounded shutdown across a 900-second partition.
The transparent relay interrupts the management link while retaining end-to-end
TLS. A second target fails during the partition, survives an edge restart and
recovers before reconnection. The first target keeps its original pending ACK.

The report must show at least 900 measured monotonic seconds, exact retained
payload digests and original observation microseconds, one receipt per source
sequence, no hub sends for mirrored edge incidents, and initial fresh state applied
before newly received history beyond the pre-reconnect hub cursor. Legitimate hub
watchdog sends are identified by the durable hub incident-ownership table. A lost
ACK may leave already-received events on the edge; their earlier receipt times
must remain unchanged. The private `partition-prefix.json` preserves input digests
and timestamps before ACK pruning. The original ACK must have one
source receipt and one accepted transition, and cannot silence a later incident.
Check every enabled verification flag and process exit, not only a printed PASS.
A 30-second rehearsal is useful but its `milestone_duration_met` is false.

Keep the workers active during assignment setup. The real MariaDB
`TestProbeAssignmentReplacementUsesConfigurationLockOrder` regression covers the
publication/replacement deadlock discovered by this scenario. Do not hide that
failure with an unconditional retry in the harness or by stopping workers.

## M3 ordered replay integration

`TestProbeReplayAcceptance` in `internal/adapters/repository` runs the same mixed
replay/receipt contract on SQLite and MariaDB when `TEST_MARIADB_DSN` points to a
disposable test database. It covers stale and expired leases, exact retained
configuration and channel authority, historical/future state separation, rejected
and duplicate prefixes, concurrent ingestion, timestamp precision, final-write
rollback and guarded migration 054 downgrade. Run with `-race -count=1`.

The private edge `TestReplay*` tests cover byte preservation, bounds, holes,
exhaustion, ACK fences, both rollback directions and reopen. Probe adapter
`TestReplayAcceptance*`, `TestEdgeReplay*` and
`TestEdgeRuntime_RealTLS_ReplayBatchAndACK` exercise ACK/retry loops and real TLS
lost-ACK reconnect through the production path. Local socket access is required.

For full processes, build `cmd/app`, `cmd/probe`, `cmd/phoenix-probe-admin` with
`CGO_ENABLED=0` and pass their paths to an external replay runner (§1.1), with
a new private output directory and a fresh disposable localhost database. This checks two
hub workers, offline DOWN/provider retry, edge restart, UP recovery, exact backlog
mirrors and durable cursors, zero hub send intents, then a second cold restart.
It stops its child processes. See [replay acceptance](multi-region/M3_REPLAY_ACCEPTANCE.md).

## M3 historical recomputation

`TestProbeHistory*` in `internal/adapters/repository` exercises the transactional
history worker, bounded gap/backward-clock range expansion, parent dependencies,
last-write rollback, restart, assignment boundaries, legacy statistics and
on-demand read consistency. Supply `TEST_MARIADB_DSN` to run the real MariaDB
cases, including the deterministic source/parent transaction barriers. SQLite
separately verifies serialization through independent connections. Use `-json`
and inspect actual engine pass/skip events; a package PASS or an unmatched `-run`
expression is not proof of execution.

The core `TestProbeHistory*` tests exercise gap/freshness/sequence rules, per-region
sample weighting and independent overall policy. Migration 057 guards downgrade
when duration coverage or pending repair ranges would be lost. Migration fixture
restore lists must include 057; a 037 SQLite table rebuild removes later columns.

Add `--verify-history` to the process command above (it requires `--verify-replay`).
It waits for a closed minute and checks source sample count, persisted duration,
complete overall coverage and consumed work through real restarted hub workers.
This smoke is shorter than the final required M3 15-minute partition acceptance.
See [history acceptance](multi-region/M3_HISTORY_ACCEPTANCE.md) and its linked
retrospective for exact validation evidence and remaining milestone work.

## M3 runtime ownership and watchdog timer

`TestProbeRuntime*` and `TestProbeConnectorLeaseContract` in the shared repository
package cover both engines with `TEST_MARIADB_DSN`: competing owners, same-worker
duplicate loops, reconnect retention, stale release/renewal, child expiry bounds,
backward-clock deadlines, rollback, disable, legacy adoption and takeover during
replay. Migration 058 refuses to discard even released owner epochs. Keep fixture
migration restore lists current when rebuilding prior schemas.

`TestProbeConnectorRuntime*`, `TestProbeConnectorEnrollment*` and
`TestProbeWatchdog*` in core services cover lifecycle cancellation, enrollment
while a worker already owns retries, monotonic loss/recovery timing and measured
handoff checkpoints. A timer unit test is not watchdog notification acceptance.

The runtime process smoke with `--verify-replay` now starts both workers before
operator enrollment and proves that an edge restart advances connection generation
without changing runtime ownership. It continues the offline delivery/replay and
history assertions above. See [runtime acceptance](multi-region/M3_RUNTIME_ACCEPTANCE.md)
and [the retrospective](postmortems/2026-09-21-m3-integration.md#assignment-and-authority). Both watchdogs,
commands/offline ACK and the fifteen-minute partition remain separate M3 gates.

## M3 edge watchdog source transaction

Run `go test -race -count=1 ./internal/core/domain ./internal/adapters/repository/edge -run 'Test(Edge|Probe)Watchdog'`
for exact lifecycle validation and the real edge SQLite transaction. These cases
cover competing commits, stale config/session/version, counter and final-write
rollback, restart with ACK, backward source wall clocks, duplicate delivery IDs,
disable/re-enable, migration rollback and existing lease/telemetry preservation.
`TestProbeWatchdogRecoveryCannotInventAcknowledgement` and
`TestProbeWatchdogRecoveryCheckpointCannotPageAgain` are regressions for rejected
source effects, not just status-code checks.

This gate supplements the full Go race suite with `TEST_MARIADB_DSN` set to a
disposable test DB, CGO-free build and lint. See
[source acceptance](multi-region/M3_WATCHDOG_SOURCE_ACCEPTANCE.md) and its evidence.
It does not by itself prove a running watchdog. Exercise the integrated hub
ownership/replay, health callbacks and provider reconciliation through the enabled
both-side process acceptance above.

## M3 hub watchdog source transaction

Run `go test -race -count=1 ./internal/adapters/repository -run '^TestHubWatchdog'`
with `TEST_MARIADB_DSN` set to a disposable local database. Verify actual
MariaDB-named pass events and no engine skips. The contract covers source and
mirror ownership, runtime/session/config fences, late rollback, competing writers,
restart/ACK, exact timestamp precision, typed delivery collisions and DB-clock
expiry during encoding. Migration tests preserve availability leases across
SQLite rollback and MariaDB interrupted copy/atomic rename.

Legacy outbox migration tests must restore 059 after reconstructing 045/050/051;
otherwise the shared MariaDB schema no longer matches `_migrations`. See
[hub watchdog acceptance](multi-region/M3_HUB_WATCHDOG_ACCEPTANCE.md) for the full
gate and its checkpoint-specific config/runtime/provider boundaries. Storage tests do not
constitute both-side watchdog process acceptance.

### M3 independent incoming health

Run `go test -race -count=1 ./internal/adapters/probe` for the real WebSocket/TLS
regressions. `TestSessionHealth*` covers blocked callbacks, original monotonic
receipt time, unhealthy sample order, overload/join, duplicate Run and stale/wrong
role rejection. `TestHubHealthConfirmsConfigImmediatelyAfterDurableReceipt` must
observe fresh health authority while its config receipt callback remains blocked,
and must still withhold the applied revision until commit. This is transport
acceptance; the complete watchdog runtime/provider and M3 partition checks remain.


### M3 saved watchdog settings and real operator command

Run `go test -race -count=1 ./internal/adapters/repository -run '^TestProbeWatchdogSettingsContract$'`
with `TEST_MARIADB_DSN` naming a disposable local DB. Both engine branches must
execute: complete watchdog-only dependencies, zero-assignment snapshots,
concurrent CAS, restart/no-op, disabled registration reads, missing references,
late link-write rollback, notification deletion and migration constraints.
The legacy 035 boundary fixture must downgrade/reapply 060 before its parent.

Run `go test -race -count=1 ./cmd/phoenix-probe-admin` for the actual command in
separate processes over a fresh SQLite DB. It checks single-JSON stdout during
initial migrations, durable settings across restart, explicit enable selection,
revision conflict, numeric overflow and no invented applied receipt. Migration
diagnostics belong to slog/stderr, not the command's result stream.

`TestConfigProbeMetadataUsesExactBoundedFields` rejects null, missing, overlong
and case-alias metadata; `TestProbeWatchdogCustomTimingPreservesPositiveWireIntervals`
keeps the V1 positive timing range with a lower suspect threshold only when a
custom loss interval is 45 seconds or shorter. These prerequisites do not prove
running watchdogs, provider delivery, commands or full partition recovery.

### Alert channels for one probe

Run `go test -race -count=1 ./internal/adapters/repository -run '^TestProbeAlertChannels'`
with `TEST_MARIADB_DSN` naming a disposable local DB. Both engine branches must
execute. `ProbeAlertsOwnListWithoutHub` publishes a real snapshot, applies it to an
edge store, reopens that store with no hub connection, and requires down, reminder,
certificate and recovery alerts to use only the probe's channels while an
escalation step keeps its own. `NoListKeepsDocument` requires a byte-identical snapshot for a probe with
no list. The others cover scope, channel deletion, concurrent CAS and restart,
late rollback, bounds, and the migration round trip. The API contract runs the
production router. `python3 -B scripts/m6_dual_engine_gate.py` requires every
MariaDB leaf. These tests use the current edge code, not a released probe binary.

For config-as-code, run `go test -race -count=1 ./internal/core/services -run '^TestConfigProbeChannels'`
and `go test -race -count=1 ./internal/adapters/repository -run '^TestConfigProbeAlertChannelsContract$'`.
The second takes YAML through the handlers and the stores of both engines: first apply,
second apply without a change, export and apply again, a list that is left out or empty, a
pruned channel, and a disabled probe.

For the page, run `cd web && bun test src/lib/probe-alert-channels.test.ts` and
`bun run test:e2e e2e/16-probe-alert-channels.spec.ts`. The browser test uses a
real hub and reads each save back through the API. It covers no list, saving,
hiding the target, a refused stale save, clearing, a probe that is paused before or
during a save, the Local probe and a user who is not an admin. Only the refusal for a
pause that is already over is stubbed. It does not send an alert.

## M3 certificate source storage

Run `go test -race -count=1 ./internal/adapters/auth ./internal/adapters/probe ./internal/adapters/repository/edge -run 'TestEdgeCertificate|TestEdgeCredentialRotation|TestRuntimeIdentity'`.
These tests use actual generated certificates, authenticated encryption and private
SQLite databases. They assert effect/receipt atomicity, reopened-store recovery,
metadata/ciphertext validation, no plaintext persisted private keys, version/pin
matching, session fences, overlap expiry/clock rollback, mutual exclusion with
credential rotation, capacity and active-material preservation. Populated migration
checks preserve an existing ACK and reject destructive certificate downgrade.

The full live `TEST_MARIADB_DSN` gate also exercises strict existing hub receipt
validation: certificate-only details must not be accepted on credential commands.
This is a storage foundation; passing it does not prove live TLS switching,
bootstrap-expiry recovery or hub certificate rotation. See
[certificate storage acceptance](multi-region/M3_CERTIFICATE_STORAGE_ACCEPTANCE.md)
and [subsequent acceptance](multi-region/M3_HUB_CERTIFICATE_ACCEPTANCE.md).

## M3 hub credential rotation

Run `go test -race -count=2 ./internal/adapters/repository -run 'TestProbeCredentialRotation|TestProbeCommandStorage|TestProbeRegistryContract'`
with `TEST_MARIADB_DSN` naming a disposable database, and verify actual named
MariaDB passes with no engine skips. The repeated run checks that migration
rehearsals leave the shared schema intact. Rotation cases assert protected
issuance, candidate authentication without activation, rollback, fences,
capabilities, retained dependencies and lost activation receipt recovery after
the original deadline.

Run the real transport cases with
`go test -race -count=1 ./internal/adapters/probe ./internal/core/services -run 'TestHubCredentialRuntime|TestCredentialRuntime|TestProbeConnectorCredential|TestCommandRuntime'`.
They require local sockets and test both-store restart, lost receipts, unchanged
ACK behavior, source quiescence and bounded forced closure. A successful result
write is not evidence that a hub callback committed before cancellation.

For independent processes, use the existing harness with `--verify-replay
--verify-credential-rotation`, all three binary paths, a fresh output directory
and a new disposable localhost `_smoke` MariaDB schema. It tests operator-issued
rotation through two workers, offline restarts, source receipts, cold reauthentication
and unchanged telemetry identity. The complete M3 fifteen-minute partition is a
separate acceptance requirement. See
[hub rotation acceptance](multi-region/M3_HUB_CREDENTIAL_ACCEPTANCE.md).


## M3 certificate source TLS runtime

Run `go test -race -count=1 ./internal/adapters/probe ./internal/adapters/repository/edge -run 'TestCertificateRuntime|TestCertificateCommandCodec|TestCommandCodecs|TestEdgeCertificateAdmission|TestEdgeTLSRecovery|TestCredentialRuntime'`.
The fixture uses `http.Server.ServeTLS` with the production manager, rather than
an httptest server that may supply a static fallback certificate. Pinned clients
verify no candidate before activation, new selection after commit, lost-result
recovery after cold restart and overlap retirement, and rejection of a delayed
old handshake without advancing the durable generation. Tests cover admission
expiry, first-preparation and late-activation socket lifetimes, historical receipt
grace, concurrent cache recovery, failed reconciliation, TLS resumption disabled,
expired bootstrap recovery, and corrupt/wrong-key/expired active material.

Standalone codec tests retain optional top-level fields while rejecting duplicate
keys and invalid UTF-8, and bind the digest to original wire bytes. Full backend
race verification still requires the disposable MariaDB DSN to prove existing hub
behavior did not regress. The compiled replay/credential process harness exercises
the new TLS server. Hub certificate rotation has its separate acceptance below.
See [source TLS acceptance](multi-region/M3_CERTIFICATE_RUNTIME_ACCEPTANCE.md).


## M3 hub certificate rotation

Run `TestProbeCertificateRotation` with `TEST_MARIADB_DSN` pointing to a disposable
live MariaDB; a skipped engine is not evidence. The suite covers immutable issue/
receipt identity, atomic pin promotion and token resealing, late write rollback,
strict details, candidate selection/confirmation fencing, UTC+7 expiry round trips,
credential exclusion in both directions, retained dependencies, irreversible
retirement, pending capacity reservation, and guarded migration 063 up/down with
existing ACK/credential state preserved.

`TestProbeConnectorCertificateFallback` verifies typed pre-HTTP mismatch only,
fresh selection before fallback, unchanged credential encryption scope and fixed
deadline. `TestHubCertificateRuntimeLostResultAcrossBothStoresRestartAfterRetirement`
uses actual TLS, source and hub databases, loses the activation result, reopens
both stores and recovers after the original deadline. It initializes the immutable
command near the end of its allowed window; no persisted deadline is rewritten.

For compiled processes, run the existing smoke harness with `--verify-replay
--verify-certificate-rotation`, all three binary paths, a new private output path,
and a disposable MariaDB schema ending `_smoke`. Do not combine it with credential
rotation, which would violate the real overlap exclusion. It checks the actual CLI,
offline issuance/restart, activation receipts, promoted-pin restart and ordered
telemetry continuity. This is separate from the complete fifteen-minute M3 gate.
See [acceptance](multi-region/M3_HUB_CERTIFICATE_ACCEPTANCE.md).

## M4 Docker binding acceptance

Run `TestProbeResourceBindingContract` on SQLite and a disposable MariaDB schema
with `TEST_MARIADB_DSN` configured, and inspect the named MariaDB pass (a skip
is not acceptance). The contract covers revisioned atomic replacement, concurrent
publication, retained/tombstoned bindings and populated migration 065 down/up.
Probe tests `TestResourceBindingsRejectInvalidFiles`,
`TestDockerResourceBindingExecution`, `TestDockerRemoteEncodingStripsHubEndpoint`,
`TestHandshakeRequiresResourceBindings`, and the Docker subtest of
`TestEdgeConfigActivationRetainsExactBytesAndColdValidation` cover transport and
local resource boundaries.

For compiled verification, create an external Docker-binding and replay case
(§1.1) with fresh app/probe/admin binaries and a disposable MariaDB schema. The report must show
`docker_verified: true`, healthy bound Docker telemetry at the hub, successful
source restarts, and exact offline replay without hub provider sends. All targets
are local fixtures. See [operator details](multi-region/M4_DOCKER_BINDINGS.md).


## M4 remote TLS evidence acceptance

Run the focused source, protocol and storage tests with the documented disposable
`TEST_MARIADB_DSN` (including `parseTime=true&loc=UTC&multiStatements=true`):

```sh
rtk proxy go test -race -count=1 ./internal/core/services ./internal/adapters/probe ./internal/adapters/repository/edge ./internal/adapters/repository -run 'TestEdgeRecordingTLSMetadata|TestTLSObservationReplayAndSnapshotWire|TestEdgeTLSCheckSurvivesRestartAndPruning|TestProbeTLSEvidenceAcceptance'
```

Audit the exact `TestProbeTLSEvidenceAcceptance/mariadb` result and every child;
a skipped MariaDB parent is not acceptance. Cases cover expiry precision, source
HTTPS execution, source restart/pruning, duplicate replay, current snapshots ahead
of history, explicit null/omission, immutable same-sequence TLS, stale authority,
historical assignment isolation, concurrent snapshot/replay transactions, late
rollback and populated migration 066 down/up with evidence-preserving refusal.

For compiled-process acceptance, create an external TLS and replay case (§1.1)
with fresh app/probe/admin binaries, a private output directory and a disposable
MariaDB schema. This makes the main HTTP target a local HTTPS fixture and
compares source TLS bytes with the hub's history, current state and `tls_info`
projection across offline checks, process restarts and ACK pruning. It can be
combined with the Docker-binding scenario. The fixture's per-monitor `tls_ignore` setting
does not alter probe-management pin validation or production trust defaults.
See [the slice acceptance](multi-region/M4_TLS_EVIDENCE.md) for executed evidence
and the remaining certificate-alert/capacity work.

## M4 certificate paging acceptance

Run the focused source, protocol and storage tests with the documented disposable
`TEST_MARIADB_DSN` (including `parseTime=true&loc=UTC&multiStatements=true`):

```sh
rtk proxy go test -race -count=1 -timeout 2400s ./internal/core/services ./internal/adapters/probe ./internal/adapters/repository/edge ./internal/adapters/repository -run 'TestCertAlertPaging|TestEdgeCertificatePaging|TestCertificateIncident|TestProbeCertificatePagingAcceptance'
```

Audit the exact `TestProbeCertificatePagingAcceptance/mariadb` result and every
child; a skipped MariaDB parent is not acceptance. Coverage splits as follows.

Pure evaluator (`TestCertAlertPaging*`, `internal/core/services`): the 30/14/7
matrix, one alert per threshold per certificate, advance retiring then re-firing in
order, renewal opening a new identity, recovery retiring without provider work,
maintenance consuming neither a threshold nor an incident, a looser reading of the
same certificate leaving the tighter alert alone, active/inactive channel fan-out,
an accepted graph missing a named channel failing closed, and every invalid context
(missing clock/ID source, foreign cursor, non-certificate open incident, unbounded
issuer) rejected with `domain.ErrValidation` and no side effects. Assert the
suppressed paths allocate zero UUIDs — a silent identity is a silent duplicate.

Durable source lifecycle (`TestEdgeCertificatePaging*`, real recorder + encoder +
edge SQLite): incident row identity, cursor pointing at exactly that incident, the
observation-then-transition event order, the delivery row's immutable snapshot, raw
checker metadata never reaching storage, a same-threshold recheck paging nothing
before **and after a process close/reopen**, threshold advance emitting two ordered
transitions, one open incident per identity (the partial unique index), a stale
`ExpectedCertificateVersion` returning `ErrStaleLocalState`, a malformed subject
rolling back alerts, events, provider work and the stream sequence unchanged, and
the 011 rebuild preserving rows while a populated downgrade is refused by the guard.

End-to-end provider effect (`TestEdgeCertificatePagingSendsOnceAcrossRestart`): a
real self-signed HTTPS target with a five-day certificate, the production HTTP
checker, the real store and the real delivery worker. Assert exactly one provider
call carrying `certificate_expiry` with the right threshold/days/issuer/expiry and
regional scope; that a transient provider failure retries the **same** intent rather
than paging twice; that the outcome becomes `delivery.result` telemetry; and that
further checks across two more restarts never reopen a delivered threshold.

Wire contract (`TestCertificateIncident*`, `internal/adapters/probe`): encode →
persisted bytes → hub-side `decodeReplayBatch` mapping preserves the exact subject
(including a fractional expiry second); malformed subjects (unfixed threshold, null
expiry, threshold on availability/watchdog, capacity, escalation, aggregate scope)
are refused by the encoder and by the decoder.

Storage bounds (`TestProbeCertificatePagingAcceptance`, SQLite **and** MariaDB):
mirror lifecycle with zero `probe_delivery_intents`, immutable subject enforced on
restatement, acknowledgement refused, orphan delivery refused, duplicate receipt
adding no rows, and populated migration 067 down/up with the evidence guard.

The historical compiled-process TLS scenario did not test certificate paging:
its fixture certificate was outside the paging window. An external paging case
must explicitly exercise that window and assert real notification effects. Treat the
Go-level matrix above as the current evidence and read
[the acceptance record](multi-region/M4_CERT_PAGING.md) for what stays unverified.

## M4 escalation acceptance

Run the source, wire, and edge storage tests:

```sh
rtk proxy go test -count=1 -timeout 180s ./internal/core/domain ./internal/core/services ./internal/adapters/probe ./internal/adapters/repository/edge ./internal/adapters/repository -run 'TestAvailabilityEscalation|TestEdgeRecordingArmsAndCancelsEscalation|TestEdgeEscalationSurvivesRestart|TestAvailabilityEscalationRoundTrips|TestEdgeConfigDecoderAcceptsEnabledEscalation|TestRemoteConfigEncoderPublishesEnabledEscalation|TestAccessReplayAvailabilityEscalation|TestIncidentEscalationRoundTrip'
```

The edge case must reopen SQLite, advance one due step, and refuse migration
`014` down while that ladder exists. A skipped or missing case is not acceptance.
There is no `probe_runtime_smoke.py` flag for this slice. See
[the acceptance record](multi-region/M4_ESCALATION.md).

## M0–M4 review regressions

Use a disposable `TEST_MARIADB_DSN`; these repository tests delete fixture data.
Run one MariaDB suite at a time per database. The gate requires both engines and
fails if any expected case was skipped or did not execute:

```sh
: "${TEST_MARIADB_DSN:?Set a disposable MariaDB test DSN}"
export TEST_MARIADB_DSN
rtk proxy go test -race -count=1 -timeout 2400s -json ./internal/core/services ./internal/adapters/repository ./internal/adapters/repository/edge -run '^(TestBackupRestoreKeepsMonitorInactiveUntilAssignmentsCommit|TestBackupRestoreSchedulerAdmission|TestHistoryClearSurvivesStreamReset|TestRegionalRecoveryResolvesPublicIncident|TestRegionalRecoveryRequiresFreshOverallUp|TestEdgeEscalationPreservesEarlierDelivery)$' > /tmp/m04-review.jsonl
rtk proxy python3 - <<'PY'
import json
from pathlib import Path

events = [json.loads(line) for line in Path('/tmp/m04-review.jsonl').read_text().splitlines()]
passed = {event.get('Test') for event in events if event['Action'] == 'pass'}
required = {
    'TestBackupRestoreKeepsMonitorInactiveUntilAssignmentsCommit',
    'TestRegionalRecoveryRequiresFreshOverallUp',
    'TestEdgeEscalationPreservesEarlierDelivery',
}
for engine in ('sqlite', 'mariadb'):
    required.add(f'TestBackupRestoreSchedulerAdmission/{engine}')
    for variant in ('new_fence', 'upgraded_fence'):
        required.add(f'TestHistoryClearSurvivesStreamReset/{engine}/{variant}')
    for path in ('replay', 'snapshot'):
        required.add(f'TestRegionalRecoveryResolvesPublicIncident/{engine}/{path}')
bad = [event for event in events if event['Action'] in ('fail', 'skip')]
assert not bad, f'Failed or skipped results: {bad}'
assert required <= passed, f'Missing required results: {sorted(required - passed)}'
print('All M0–M4 review regressions passed, including SQLite and MariaDB.')
PY
```

See [the fix and evidence record](multi-region/M4_REVIEW_FIXES.md) for the exact
effects tested and migration 070's downgrade guard. The full backend race gate,
CGO-free build and linter remain required for changes to these paths.

## M5 read API foundation

M5 is complete; [completion evidence](multi-region/M5_COMPLETION.md) extends the
earlier scoped health and desired-assignment slices. See the
[contract and continuation guide](multi-region/M5_FOUNDATION.md) before extending
it; null runtime diagnostics are deliberate and do not imply application.
The [fleet diagnostics slice](multi-region/M5_FLEET_DIAGNOSTICS.md) adds the
admin `GET /api/probes` list/detail reads and the safe diagnostic read port
that now feeds the formerly-null connection/config fields. The
[assignment write slice](multi-region/M5_ASSIGNMENT_WRITES.md) adds the admin
`PUT /api/monitors/:id/probes` replacement, atomic create-with-assignments and
the clone rule.

Set `TEST_MARIADB_DSN` to a disposable MariaDB database with
`parseTime=true&loc=UTC&multiStatements=true`. Run one engine suite at a time per
database. The JSON audit below is mandatory: supplying a DSN alone does not prove
that MariaDB tests executed.

```sh
: "${TEST_MARIADB_DSN:?Set a disposable MariaDB test DSN}"
export TEST_MARIADB_DSN
rtk proxy go test -race -count=1 -timeout 2400s -json ./internal/core/services ./internal/adapters/http/handlers ./internal/adapters/repository ./internal/adapters/ws ./internal/adapters/notifier -run 'TestMonitorRegional|TestRegionalDisplayHealthBoundaries|TestM5|TestProbeFleet|TestProbeDiagnostics|TestProbeAdmin|TestValidateDesired|TestProbeAssignmentService|TestMonitorServiceClone|TestValidEnrollment|TestRuntimeEndpoint|TestPublicRegionalCoverage|TestRegionalNotificationAttribution|TestRegionalEventsRecheck|TestRegionalCommandEvent|TestAccessChangePurges' > /tmp/m5-read.jsonl
```

Inspect the Go JSON events for successful completion of the affected packages
and named SQLite/MariaDB cases; reject failures, required skips and missing passes.
For the full suite, §1.1 provides the strict runner and its coverage parser.
The suite now includes source revocation/deletion, ACK requester authority,
current browser audience, public overall coverage and notification attribution.
Full backend build, race tests, lint, vulnerability checks, frontend type/unit/
build/lint and browser gates remain applicable. Run frontend generation/check,
unit tests, build and E2E sequentially: the browser harness embeds `web/dist`,
and Paraglide generation replaces files under the unit-test search root.

### M5 real enrollment and partition acceptance

Create an external campaign (§1.1) using a real hub, autonomous edge, pinned-TLS
partition relay, local checker target and webhook sink on a fresh disposable
MariaDB database. Build app/probe binaries from the same commit. Exercise API
registration/enrollment, two regional streams, offline pending configuration and
ACK, stale UNKNOWN, reconnect/application receipts, and one original remote
outage incident/delivery. Retain private identities/logs externally and stop all
owned processes. This complements browser and scoped-authority tests; it does
not establish load, populated production migration or deployment acceptance.

## M6 fleet assignment-ownership gate (T34)

Guards the mixed-version rollout: a desired set containing any member other than
`local` is refused with `409 worker_fleet_unaware` while a live hub worker cannot
be shown to enforce assignment ownership. Design, detection boundary and
acceptance are in
[multi-region/M6_FLEET_ACTIVATION_GATE.md](multi-region/M6_FLEET_ACTIVATION_GATE.md).

```sh
# Service gate, scheduler attestation ordering, and the store on SQLite.
GOTOOLCHAIN=go1.27.5 go test -race -count=1 \
  -run 'TestFleetActivationGate|TestProbeAssignmentServiceReplaceFleetGate|TestMonitorServiceCreateWithAssignmentsFleetGate' \
  ./internal/core/services/
GOTOOLCHAIN=go1.27.5 go test -race -count=1 -run 'TestShardedScheduler' ./internal/adapters/scheduler/
GOTOOLCHAIN=go1.27.5 go test -count=1 -run 'TestHubWorkerReadiness' ./internal/adapters/repository/

# The same store cases against real MariaDB. REQUIRED: without the DSN every
# mariadb subtest silently SKIPS and the run still prints "ok".
TEST_MARIADB_DSN='phoenix:phoenix@tcp(127.0.0.1:43316)/phoenix_ci?parseTime=true&loc=UTC&multiStatements=true' \
  GOTOOLCHAIN=go1.27.5 go test -count=1 -run 'TestHubWorkerReadiness' ./internal/adapters/repository/
```

Confirm the MariaDB legs actually ran before trusting the result — count named
passes with `go test -json` and require `skips=0`:

```sh
TEST_MARIADB_DSN=... GOTOOLCHAIN=go1.27.5 go test -count=1 -json \
  -run 'TestHubWorkerReadiness' ./internal/adapters/repository/ \
  | python3 -c 'import sys,json;p=s=f=0
for l in sys.stdin:
    l=l.strip()
    if not l.startswith("{"): continue
    e=json.loads(l); a,t=e.get("Action"),e.get("Test")
    if not t: continue
    p,s,f = (p+1,s,f) if a=="pass" else (p,s+1,f) if a=="skip" else (p,s,f+1) if a=="fail" else (p,s,f)
print(f"passes={p} skips={s} fails={f}")'
```

This case is engine-sensitive, not just engine-parity: SQLite's driver normalizes
a local-zoned `time.Time` on write while MariaDB stores the local wall clock, so
`TestHubWorkerReadinessAttestationIsUtcBound` only discriminates a missing
`.UTC()` on the MariaDB leg. A SQLite-only run of that test proves nothing about
rule 6.

Regression areas if you touch this gate: `scheduler.ShardedScheduler` claim and
refresh ordering, `MonitorRepo.ClaimBatch`'s `LocalHubExecutionSQL` predicate,
both remote-write entry points (`ProbeAssignmentService.Replace`,
`MonitorService.CreateWithAssignments`, which `Clone` also uses), and the
`Restore` exemption — a backup import or config apply must still succeed on a
degraded or mid-rollout fleet.

## M6 operator requirements

Egress, durability, clock, disk, backup and provider bounds are recorded in
[multi-region/M6_OPERATOR_REQUIREMENTS.md](multi-region/M6_OPERATOR_REQUIREMENTS.md).
That record is not a load envelope, a populated migration rehearsal, or a canary.
The admission numbers it cites are frozen by
`TestOperatorStorageBudgetsMatchDocumentedContract`:

```sh
GOTOOLCHAIN=go1.27.5 go test -count=1 -run 'TestOperatorStorageBudgetsMatchDocumentedContract' \
  ./internal/adapters/repository/edge/
```

Changing `walCheckpointBytes`, the page-cap formula, the 64 MiB delivery or
metadata budgets, or the 1 GiB stream-reset archive cap requires updating the
requirements document in the same change. The chart NetworkPolicy still does
not open the default probe port; `helm template` with `networkPolicy.enabled=true`
must not grow an 8443 egress rule unless the requirements document changes too.

## M6 bounded partitioned MariaDB migration rehearsal

Use the upgrade scenario in §1.1 and an external fixture generator. Preserve
legacy IDs/counts and index definitions; exercise migration 037 with both no
reader lock and a held reader lock, then run the remaining migrations through
the production application. Require evidence of the actual metadata-lock wait,
no-op restart and downgrade refusal. Use only disposable databases and owned
containers. Sampled disk usage is not peak usage. The [historical run](multi-region/M6_PARTITIONED_MIGRATION_REHEARSAL.md)
and [runner evidence](multi-region/M6_MIGRATION_RUNNER_REHEARSAL.md) describe the
retired scripts and their limitations; they are not current runnable commands.

## M6 fresh dual-engine backend race gate

Run `python3 -B scripts/m6_dual_engine_gate.py` for MariaDB 11, or add
`--mariadb-image mariadb:12.3` for the operator's engine. It requires a local
Unix Docker socket, the selected cached image, Go 1.27.5 toolchain and modules. The gate
creates and deletes **its own** localhost-bound MariaDB test container, runs
`go test -race -count=1 -json -timeout 3600s -p 4 ./...`, and refuses missing
MariaDB passes or unrecognized skips. It never uses the caller's DB DSN or
provider credentials. See [executed evidence and limits](multi-region/M6_VALIDATION_REPORT_2026-10-04.md).
This broad regression gate is **not** a row-by-row section-13 matrix run,
production-sized upgrade rehearsal or canary.

### External UI and schema recheck notes (#193–#198, #223)

When validating #193–#198 in an external long-run stack:
- **#194 (proportional overall timeline strip & full-window API coalescing rule):**
  - **DOM attributes:** `RecentCheckBar.svelte` exposes `data-status`, `data-start`, `data-duration-ms` (overall mode), and `data-weight` on each segment `<button>` (and `data-duration-ms` / `data-weight` on `[data-testid="recent-check-not-monitored"]`), so browser assertions can compare DOM `data-start`, `data-duration-ms`, `data-weight`, and rendered bounding-box width ratios directly.
  - **API and projection coalescing contract (`ReconstructOverallHistory` / `CoalesceOverallHealthIntervals` in `internal/core/services/overall_history.go` and `OverallHistory` in `internal/core/services/monitor_regional_service.go`):**
    - The 24h reconstruction window `[from, to)` is clamped at monitor creation: `effective_from = GREATEST(from, monitor.created_at)` in UTC; time in `[from, effective_from)` renders as the not-monitored lead (`data-testid="recent-check-not-monitored"`, `leadDurationMs`).
    - Because `monitor_health_history` is written per 1-minute dirty bucket (`probe_history.go`), raw rows are split on minute boundaries. Do **not** compare raw `LIMIT 60` rows directly, and do **not** merge by `status` alone (which discards genuine minute-boundary transitions or merges same-status intervals where regional probe counts changed, as on `m14`).
    - Two adjacent intervals coalesce **if and only if** they are contiguous (`prev.ended_at = curr.started_at`) and share the full projection tuple: `(status, reason, health_policy, policy_revision, assigned_count, up_count, down_count, pending_count, unknown_count, maintenance_count, paused_count)`.
    - After coalescing over `[effective_from, to)`, the API retains the newest 60 segments (`ORDER BY started_at DESC LIMIT 60`, then ascending `started_at ASC`).
  - **MariaDB 11 verification query:** Use `LAG(...) OVER (PARTITION BY monitor_id ORDER BY started_at, id)` to identify new coalesced segments across `[effective_from, to)` by comparing contiguous endpoints and the full projection tuple, compute `duration_ms` via `TIMESTAMPDIFF(MICROSECOND, segment_start, segment_end) / 1000.0`, and select the newest 60 segments for exact comparison against DOM attributes:
    ```sql
    WITH flagged AS (
      SELECT
        id,
        monitor_id,
        started_at,
        ended_at,
        status,
        reason,
        health_policy,
        policy_revision,
        assigned_count,
        up_count,
        down_count,
        pending_count,
        unknown_count,
        maintenance_count,
        paused_count,
        CASE
          WHEN LAG(ended_at) OVER w = started_at
           AND LAG(status) OVER w = status
           AND LAG(reason) OVER w = reason
           AND LAG(health_policy) OVER w = health_policy
           AND LAG(policy_revision) OVER w = policy_revision
           AND LAG(assigned_count) OVER w = assigned_count
           AND LAG(up_count) OVER w = up_count
           AND LAG(down_count) OVER w = down_count
           AND LAG(pending_count) OVER w = pending_count
           AND LAG(unknown_count) OVER w = unknown_count
           AND LAG(maintenance_count) OVER w = maintenance_count
           AND LAG(paused_count) OVER w = paused_count
          THEN 0
          ELSE 1
        END AS is_new_segment
      FROM monitor_health_history
      WHERE monitor_id = :monitor_id
        AND started_at >= :effective_from
        AND started_at < :to
      WINDOW w AS (PARTITION BY monitor_id ORDER BY started_at, id)
    ),
    grouped AS (
      SELECT
        *,
        SUM(is_new_segment) OVER (PARTITION BY monitor_id ORDER BY started_at, id) AS segment_group
      FROM flagged
    ),
    coalesced AS (
      SELECT
        monitor_id,
        segment_group,
        status,
        reason,
        health_policy,
        policy_revision,
        assigned_count,
        up_count,
        down_count,
        pending_count,
        unknown_count,
        maintenance_count,
        paused_count,
        MIN(started_at) AS segment_start,
        MAX(ended_at) AS segment_end,
        TIMESTAMPDIFF(MICROSECOND, MIN(started_at), MAX(ended_at)) / 1000.0 AS duration_ms
      FROM grouped
      GROUP BY
        monitor_id,
        segment_group,
        status,
        reason,
        health_policy,
        policy_revision,
        assigned_count,
        up_count,
        down_count,
        pending_count,
        unknown_count,
        maintenance_count,
        paused_count
    ),
    newest60 AS (
      SELECT *
      FROM coalesced
      ORDER BY segment_start DESC
      LIMIT 60
    )
    SELECT *
    FROM newest60
    ORDER BY segment_start ASC;
    ```
- **#195 (full 24h status-page and monitor-detail charts & valid push fixture):**
  - Configure a public status page (or seed 24 hours of heartbeats) when verifying the 24h public status-page chart in a shorter soak run; the SQL bucket aggregation is covered across 24h windows on both SQLite and MariaDB by `TestHeartbeatChartWindowMatrix` and `TestMonitorPublicChart_CoversFull24hWindow`.
  - When testing a paused `push` monitor on a public status page (`/status/<slug>`, `/status/<slug>/history`) and monitor detail page (`/monitors/<id>`), heartbeats **must** be ingested through the product API (`POST /api/monitors`, `GET /api/push/:token?status=up|down&ping=...&msg=...`, `POST /api/status-pages`, `PUT /api/monitors/:id {"active":false}`), never seeded via raw SQL inserts into `heartbeats` that bypass ingestion and rollups.
  - Browser verification must record HTTP status codes, all network responses `>= 400` (or HAR), browser console errors, and the full hub log alongside screenshots.
- **#196 (overall projection lag & dirty buckets across the planned observation window):**
  - `monitor_health_history` uses `started_at` and `ended_at` (`DATETIME(6)`), and `probe_dirty_buckets` uses `bucket` (`DATETIME(6)`), **not** `bucket_start`.
  - Verification must sample these queries at multiple points across the planned active load observation window (rather than a single post-run point) to prove queue drain trend and bounded projection lag, and check the full hub log for `"probe history recomputation failed"` / `"context deadline exceeded"`:
  ```sql
  SELECT resolution, COUNT(*) AS pending_buckets, MIN(bucket) AS oldest_dirty_bucket
  FROM probe_dirty_buckets GROUP BY resolution;
  SELECT monitor_id, MAX(started_at) AS latest_interval_start, MAX(ended_at) AS latest_interval_end
  FROM monitor_health_history GROUP BY monitor_id;
  ```
- **#198 (Insights outage count baseline over the exact `[from, to)` observation window):**
  - Remote-only monitors (`m13`, `m14`) have zero rows in the local `heartbeats` table; `InsightsService` (`overallRow` in `internal/core/services/insights_projection.go`) computes their `outage_count` from `monitor_health_history` by grouping contiguous `status IN (0, 2)` (`DOWN`/`PENDING`) intervals and counting each contiguous run once when it reaches `status = 0` (`DOWN`) with run start in `[from, to)`. Query `monitor_health_history` (`started_at`, `ended_at`, `status`) rather than `heartbeats` to establish the expected baseline for remote-only monitors.
  - The SQL baseline query must use the exact UTC `[from, to)` window requested from `GET /api/insights?range=24h` (or `7d`): contiguous `status IN (0, 2)` (`DOWN`/`PENDING`) intervals (`curr.started_at <= prev_max_ended_at`) form a single failure run, and a run counts toward `outage_count` once when it reaches `status = 0` (`DOWN`) **and** its `run_start` falls inside `[from, to)` (`run_start >= from AND run_start < to`; an outage already open before `from` is not counted as a new outage). Concrete MariaDB 11 SQL query:
  ```sql
  WITH step1 AS (
    SELECT
      monitor_id,
      started_at,
      ended_at,
      status,
      CASE WHEN status IN (0, 2) THEN 1 ELSE 0 END AS is_failure,
      LAG(status) OVER (PARTITION BY monitor_id ORDER BY started_at, id) AS prev_status,
      LAG(ended_at) OVER (PARTITION BY monitor_id ORDER BY started_at, id) AS prev_ended_at
    FROM monitor_health_history
    WHERE monitor_id = :monitor_id
      AND ended_at >= :from_with_lookback
      AND started_at < :to
  ),
  step2 AS (
    SELECT
      *,
      CASE
        WHEN is_failure = 0 THEN 0
        WHEN prev_status IS NULL OR prev_status NOT IN (0, 2) OR started_at > prev_ended_at THEN 1
        ELSE 0
      END AS is_new_run
    FROM step1
  ),
  step3 AS (
    SELECT
      *,
      SUM(CASE WHEN is_failure = 0 THEN 0 ELSE is_new_run END) OVER (
        PARTITION BY monitor_id ORDER BY started_at, id
      ) AS failure_run_id
    FROM step2
  ),
  runs AS (
    SELECT
      monitor_id,
      failure_run_id,
      MIN(started_at) AS run_start,
      MAX(ended_at) AS run_end,
      MAX(CASE WHEN status = 0 THEN 1 ELSE 0 END) AS reached_down
    FROM step3
    WHERE is_failure = 1
    GROUP BY monitor_id, failure_run_id
  )
  SELECT
    monitor_id,
    COUNT(*) AS outage_count
  FROM runs
  WHERE reached_down = 1
    AND run_start >= :from
    AND run_start < :to
  GROUP BY monitor_id;
  ```
- **Campaign rig and snapshot rules (#223):**
  - **Compiled repository test binary migrations:** `internal/adapters/repository` embeds `mariadb/migrations/*.sql` and `sqlite/migrations/*.sql` (both `.up.sql` and `.down.sql`) via `ReadMigrationFile` / `ReadMigrationDir`; if an external runner stages raw files alongside a precompiled `go test -c` binary, stage `internal/adapters/repository/{mariadb,sqlite}/migrations`.
  - **Migrations ledger query:** Phoenix records applied migrations in `_migrations` (`SELECT id, filename, applied_at FROM _migrations ORDER BY id` or `SELECT filename FROM _migrations ORDER BY filename`), **not** `migrations`, `bun_migrations`, or `schema_migrations`.
  - **Snapshot completeness:** At every campaign snapshot, export the **full** hub log (not a truncated tail), the operative cutover and probe command tables (`operative_cutover_state`, `operative_cutover_barriers`, `operative_cutover_members`, `operative_cutover_commands`, `operative_source_gates`, `operative_local_applications`, `operative_source_capabilities`, `operative_provider_attempts`, `operative_aggregate_incidents`, `operative_aggregate_intents`, `operative_aggregate_deliveries`, `probe_commands`), and the edge SQLite database (`edge.db` + WAL).
  - **Stream-reset baseline ordering:** During stopped-source stream reset rehearsals (`#192` / `#218` / `#228`), capture pre-reset baseline counts **after** stopping the probe service (before `prepare-reset` / `probe reset-stream` / `activate-reset`) so in-flight checks from a running probe do not skew the baseline.

## M6 published-release to working-tree migration rehearsal

Use the upgrade case in [the external campaign recipe](#11-reproduce-validation-and-create-external-uatload-tests).
Keep its fixture generator and orchestration outside this repository. The
[validation summary](multi-region/M6_VALIDATION_REPORT_2026-10-04.md) records the
executed synthetic results and their limits; these do not establish production
peak disk, physical engine upgrade or a verified rollback procedure.

## M6 edge disk-full and process-kill acceptance (T20 + T06 slices)

Run the existing Go tests directly in a disposable Linux container. From the
repository root, use the Bash shell and external `VALIDATION_DIR` prepared in §1.1.
Select a local Docker daemon, cache `mariadb:11`, and compile for its architecture:

```bash
case "$(docker info --format '{{.Architecture}}')" in
  x86_64|amd64) EDGE_GOARCH=amd64 ;;
  aarch64|arm64) EDGE_GOARCH=arm64 ;;
  *) echo 'Unsupported Docker architecture' >&2; exit 1 ;;
esac
CGO_ENABLED=0 GOOS=linux GOARCH="$EDGE_GOARCH" go test -c \
  -o "$VALIDATION_DIR/edge-test" ./internal/adapters/repository/edge
EDGE_TEST_CONTAINER="phoenix-edge-test-$(date +%s)-$$"
# Use a subshell so cleanup does not replace the caller's traps.
(
  trap 'docker rm -f "$EDGE_TEST_CONTAINER" >/dev/null 2>&1 || true' EXIT
  docker create --name "$EDGE_TEST_CONTAINER" --network none --cpus 2 --memory 512m \
    --tmpfs /data:rw,size=32m,mode=1777 \
    -e TMPDIR=/data -e PHOENIX_EDGE_DISK_FULL_TEST=1 \
    --entrypoint /tmp/edge-test mariadb:11 \
    -test.v -test.timeout=180s \
    '-test.run=^(TestEdgeDiskFullCriticalCommit|TestEdgeCheckCrashAroundCommit)$'
  docker cp "$VALIDATION_DIR/edge-test" "$EDGE_TEST_CONTAINER:/tmp/edge-test"
  docker start -a "$EDGE_TEST_CONTAINER" 2>&1 | tee "$VALIDATION_DIR/edge-storage.log"
  test "$(docker inspect --format '{{.State.ExitCode}}' "$EDGE_TEST_CONTAINER")" = 0
)
```

Require `TestEdgeDiskFullCriticalCommit` and both
`TestEdgeCheckCrashAroundCommit` subtests (`inside-transaction` and `after-commit`)
to pass with zero skips; inspect the saved output, not just the command exit code.
The disk-full test verifies the isolated mount before filling it, checks actual
kernel ENOSPC, rollback and exact-once retry. The crash test checks all-or-nothing
state on reopen. The image supplies Linux userspace only; no database server runs.

Also run `GOTOOLCHAIN=go1.27.5 go test -count=1 -run '^TestEdgeHealthStorageUnavailable$' ./cmd/probe`
for the production health mapping (`ready=false`, `db_writable=false`,
`storage_unavailable`). See [the evidence and limits](multi-region/M6_VALIDATION_REPORT_2026-10-04.md).
Also run `GOTOOLCHAIN=go1.27.5 go test -race -count=1 -run '^TestEdgeCheckCrashAroundCommit$' ./internal/adapters/repository/edge`
for a race-instrumented local-host T06 run. See the [crash evidence and limits](multi-region/M6_VALIDATION_REPORT_2026-10-04.md).
A normal `go test ./...` SKIPS the disk-full test outside its guarded container;
a package PASS therefore does not establish T20. Neither slice exercises the
compiled probe runtime through its health frames or the full M6 matrix.
