# M6 §13 matrix: T row to test traceability

The [required verification matrix](IMPLEMENTATION_PLAN.md#13-required-verification-matrix)
covers T01–T40. The TSV selects the current tests. The tables below record the
9 November run, followed by later changes to the selection and their dated
execution evidence. PLAN §9 item 1 also requires the live and operational
checks identified for each row.

- **Map:** [`M6_MATRIX_MAP.tsv`](M6_MATRIX_MAP.tsv), one line per (T row, package).
- **Runner:** `scripts/m6_matrix_run.py <outdir>` runs each package once with `go test -race -count=1 -json` and an exact `-run` list, then tallies by T row. Set `TEST_MARIADB_DSN` to an owned disposable database to include the MariaDB leaves. It exits 1 if a mapped test fails or does not run, or if `go test` exits non-zero or reports a package failure.
- **Basis:** tests were matched by name, doc comment and package, then confirmed to run. Assertions were not re-reviewed line by line against each "required assertion". A reviewer should check the PARTIAL rows first.

## Historical verdicts (9 November run)

| Verdict | Meaning | Rows |
|---|---|---|
| COVERED | named tests assert the row on the engine it needs | 29 |
| PARTIAL | some of the assertion is tested; the note says what is missing | 9 |
| GAP | no test asserts the row yet | 1 |
| FIXTURE | the test exists but skips without an external fixture | 1 |

`+LIVE` marks rows whose full assertion also needs a real network boundary (the canary/partition/takeover runs in PLAN §9): T07, T08, T12, T26, T28, T37.

## Local run at `8e14335`

Run on 9 Nov 2026 on a Linux box with a user-space MariaDB 11.8.3 on loopback, plus SQLite:

- 117 unique top-level tests across 40 T rows: **116 pass, 0 fail, 1 skip**.
- 519 passing leaves (tests plus subtests), 0 failing.
- Added after review (T18): `TestSession_IncomingFrameRejections`, `TestUnsupportedPayloadsFailExplicitly` and `TestMalformedSuffixRejectsWholeMixedBatch`, run the same way: 3/3 pass, 8 leaves. That makes 120 tests, 119 pass, 527 leaves. **71 MariaDB leaves passed with 0 MariaDB skips.**
- The one skip is T20 `TestEdgeDiskFullCriticalCommit`, which needs a private tmpfs. Run separately on a 48 MiB tmpfs in a private mount namespace (the command is in TESTING.md §2.7, added by #236), it passed 3/3.

## Historical rows (9 November run)

| T | Scenario | Verdict | Tests (package; engine; result) | Missing / notes |
|---|---|---|---|---|
| T01 | Two probes disagree repeatedly | COVERED | `TestRegionalIncidentsAreIndependentPerProbe` (adapters/repository; hub SQLite + MariaDB; pass, MariaDB leaves 1)<br>`TestRegionalCommitKeepsIndependentRetryCounters` (adapters/repository; hub SQLite + MariaDB; pass, MariaDB leaves 1)<br>`TestRegionalRecoveryRequiresFreshOverallUp` (core/services; unit/fake; pass)<br>`TestProbeHistoryOverallKeepsIndependentRegions` (core/services; unit/fake; pass) | separate counters and incident identity per probe one UP cannot recover another region |
| T02 | Same-second MariaDB heartbeats | COVERED | `TestRepositoryContract_SQLite` (adapters/repository; hub SQLite + MariaDB; pass, MariaDB leaves 7)<br>`TestRepositoryContract_MariaDB` (adapters/repository; hub SQLite + MariaDB; pass, MariaDB leaves 12)<br>`TestHeartbeatGetLatest_BreaksTimestampTieByID` (adapters/repository/sqlite; SQLite; pass)<br>`TestHeartbeatListByMonitor_BreaksTimestampTieByID` (adapters/repository/sqlite; SQLite; pass)<br>`TestStatePreservesSequencePrecisionAndSameSecondEvidence` (adapters/probe; unit/fake; pass)<br>`TestMonitorRegionalHistoryTimestampTies` (adapters/http/handlers; unit/fake; pass)<br>`TestMonitorRegionalHistoryChartTimestampTieAtCap` (adapters/http/handlers; unit/fake; pass) | includes TestMariaDBRegression_HeartbeatLatestTimestampTie (constructed same-second tie) |
| T03 | SQLite and MariaDB rollup migration | PARTIAL | `TestHeartbeatProbeIDAndRollupUniqueKey` (adapters/repository; hub SQLite + MariaDB; pass, MariaDB leaves 1)<br>`TestProbeHistoryLegacyRollupsPreserveManagedCoverage` (adapters/repository; hub SQLite + MariaDB; pass, MariaDB leaves 1)<br>`TestRollup1m_KeepsProbesSeparate` (core/services; unit/fake; pass) | unique key accepts both probe rows; populated-row preservation through the real chain is the M6-B local rehearsal (#240, open) |
| T04 | ACK lost after hub commit | COVERED | `TestProbeIngestIsIdempotentAndRejectsGaps` (adapters/repository; hub SQLite + MariaDB; pass, MariaDB leaves 1)<br>`TestProbeReplayAcceptance` (adapters/repository; hub SQLite + MariaDB; pass, MariaDB leaves 9)<br>`TestReplayACK_FencingAndIdempotence` (adapters/repository/edge; edge SQLite; pass)<br>`TestReplayACK_LateWriteRollbackCases` (adapters/repository/edge; edge SQLite; pass)<br>`TestReplayAcceptanceDuplicateACKDoesNotResendCurrent` (adapters/probe; unit/fake; pass)<br>`TestEdgeReplayPump_DuplicateACK_Handling` (adapters/probe; unit/fake; pass) | repeated batch persists once |
| T05 | Hub commit fails before ACK | PARTIAL | `TestLocalHeartbeatCommitFailurePublishesNothing` (core/services; unit/fake; pass)<br>`TestEdgeReplayExplicitRetryWhileHubDegraded` (adapters/probe; unit/fake; pass) | hub commit failure before ACK on a real engine: `TestKillHubIngest` (#241, open) SIGKILLs inside the ingest transaction on SQLite and MariaDB |
| T06 | Probe killed around local commit | COVERED | `TestEdgeCheckCrashAroundCommit` (adapters/repository/edge; edge SQLite; pass)<br>`TestEdgeCheckAtomicRecordingAndRestart` (adapters/repository/edge; edge SQLite; pass) | real SIGKILL child around the edge commit |
| T07 | Hub link lost for 15 minutes | PARTIAL+LIVE | `TestRegionalFreshnessWindow` (core/services; unit/fake; pass)<br>`TestEvaluateMonitorHealthFreshnessAndPause` (core/services; unit/fake; pass) | ageing to UNKNOWN is unit-tested; a ~50 min loopback partition of 10 compiled probes showed every probe disconnected, stale_evidence, monitor UNKNOWN (M6-E local pre-measure, #250); 15 min real link loss is Run F F1 |
| T08 | Target fails and recovers entirely offline | GAP+LIVE | `TestDeliveryConsumer_Reconcile_OldDownAfterRecovery_DelayedSummary` (core/services; unit/fake; pass) | offline outage + recovery replay with real times and zero hub pages: `TestProbeReplayOfflineOutageAndRecovery` (#244, open); live in Run F F1 |
| T09 | Current snapshot ahead of backlog | COVERED | `TestEdgeRuntimeCurrentStatePrecedesAndRefreshesDuringBacklog` (adapters/probe; unit/fake; pass)<br>`TestProbeHistoryConcurrentRemarkDoesNotPublishStaleSnapshot` (adapters/repository; hub SQLite + MariaDB; pass) |  |
| T10 | Probe restarts disconnected | COVERED | `TestEdgeEscalationSurvivesRestartAndRefusesDowngrade` (adapters/repository/edge; edge SQLite; pass)<br>`TestReplay_ReopenPersistence` (adapters/repository/edge; edge SQLite; pass)<br>`TestEdgeConfigAtomicityRestartAndGeneration` (adapters/repository/edge; edge SQLite; pass)<br>`TestEdgeCertificatePagingSendsOnceAcrossRestart` (adapters/repository/edge; edge SQLite; pass)<br>`TestEdgeStreamResetArchivesWALAndReopensCurrentEpoch` (adapters/repository/edge; edge SQLite; pass) | throttle survival not named separately |
| T11 | Socket alive, hub DB unavailable | PARTIAL | `TestSessionHealthProgressesDuringBlockedWork` (adapters/probe; unit/fake; pass)<br>`TestSessionHealthRetainsUnhealthySamplesAndReceiptTime` (adapters/probe; unit/fake; pass)<br>`TestSessionHealthInternalCloseIsFailure` (adapters/probe; unit/fake; pass) | no false ACK when the hub transaction dies on a real engine: `TestKillHubIngest` (#241, open) |
| T12 | Rapid disconnect/reconnect | PARTIAL+LIVE | `TestProbeConnectorRuntimeSurvivesReconnectBackoff` (core/services; unit/fake; pass)<br>`TestProbeConnectorConfigRolloverReconnectsWithoutBackoff` (core/services; unit/fake; pass)<br>`TestSessionHealthDuplicateRunDoesNotCloseOwner` (adapters/probe; unit/fake; pass)<br>`TestReconnectDelay` (adapters/probe; unit/fake; pass)<br>`TestEdgeAcknowledgementReceiptRestartAndReconnect` (adapters/repository/edge; edge SQLite; pass) |  |
| T13 | Config interrupted or hash wrong | COVERED | `TestConfigTransferCommitFailuresNeverReturnSnapshot` (adapters/probe; unit/fake; pass)<br>`TestConfigTransferChunkFailuresDiscardStaging` (adapters/probe; unit/fake; pass)<br>`TestConfigTransferRejectsInvalidReconstructedSchema` (adapters/probe; unit/fake; pass)<br>`TestConfigTransferOriginalBytesOutOfOrderAndRetries` (adapters/probe; unit/fake; pass)<br>`TestShardedScheduler_CapturesAppliedRevisionAndGeneration` (adapters/scheduler; unit/fake; pass)<br>`TestLocalScheduler_CapturesAppliedRevisionAndGeneration` (adapters/scheduler; unit/fake; pass) |  |
| T14 | Assignment removed with in-flight work | COVERED | `TestRecordRejectsInFlightCheckOnGenerationMismatch` (core/services; unit/fake; pass)<br>`TestRecordRejectsInFlightCheckOnAssignmentRemoval` (core/services; unit/fake; pass)<br>`TestRecordRejectsInFlightCheckOnActiveRevisionMismatch` (core/services; unit/fake; pass)<br>`TestProbeHistoryAssignmentRemovalClosesRegionalDenominator` (adapters/repository; hub SQLite + MariaDB; pass, MariaDB leaves 1) |  |
| T15 | Monitor/probe deleted or revoked | PARTIAL | `TestMonitorDeleteReplayDiagnostic` (adapters/repository; hub SQLite + MariaDB; pass)<br>`TestHistoryClear_WatermarkFencesReplay` (adapters/repository; hub SQLite + MariaDB; pass, MariaDB leaves 1) | revoked-probe reconnect refusal: `TestProbeRevokedReconnectIsRefused` (#246, open) |
| T16 | Token/pin missing, wrong, expired, or replayed | COVERED | `TestEnrollRequestRejectsLocalAndEnrollmentTokens` (adapters/probe; unit/fake; pass)<br>`TestEdgeEnrollmentAtomicRestartAndReplay` (adapters/repository/edge; edge SQLite; pass)<br>`TestValidEnrollmentToken` (core/services; unit/fake; pass) |  |
| T17 | Credential/certificate rotation loses final response | COVERED | `TestEdgeCredentialRotationRestartAndLostActivationReceipt` (adapters/repository/edge; edge SQLite; pass)<br>`TestEdgeCredentialRotationAtomicFailures` (adapters/repository/edge; edge SQLite; pass)<br>`TestEdgeCertificateRotationAtomicFailures` (adapters/repository/edge; edge SQLite; pass) |  |
| T18 | Large/malformed/unsupported messages | COVERED | `TestEndpointReadinessRefusesForbiddenAndMalformedEndpoints` (adapters/probe; unit/fake; pass)<br>`TestSessionHealthOverflowClosesAndJoinsWorker` (adapters/probe; unit/fake; pass)<br>`TestSession_IncomingFrameRejections` (adapters/probe; unit/fake; pass)<br>`TestUnsupportedPayloadsFailExplicitly` (adapters/probe; unit/fake; pass)<br>`TestMalformedSuffixRejectsWholeMixedBatch` (adapters/probe; unit/fake; pass) | an oversized inbound frame ends the reader at `MaxFrameBytes`; unsupported payloads fail with `ErrUnsupportedPayload`; a malformed suffix rejects the whole batch; overflow closes and joins the worker |
| T19 | Queue byte/age retention exceeded | COVERED | `TestRetentionAgeGapAndACKSurviveRestart` (adapters/repository/edge; edge SQLite; pass)<br>`TestRetentionBytePressurePrefersOrdinaryEvidence` (adapters/repository/edge; edge SQLite; pass)<br>`TestRetentionBoundsFragmentedLossMetadata` (adapters/repository/edge; edge SQLite; pass)<br>`TestProbeReplayGapAcceptance` (adapters/repository; hub SQLite + MariaDB; pass, MariaDB leaves 3)<br>`TestProbeHistoryDeclaredGapReducesCoverageWithoutSamples` (core/services; unit/fake; pass) |  |
| T20 | Disk full during critical commit | FIXTURE | `TestEdgeDiskFullCriticalCommit` (adapters/repository/edge; edge SQLite; skip) | skipped unless PHOENIX_EDGE_DISK_FULL_TEST=1 on an isolated tmpfs (Q-4); compiled-probe health frame: TestProbeHealthFrameReportsDiskFull in #249 (open) |
| T21 | Clock skew and backward wall clock | COVERED | `TestProbeHistoryBackwardClockDoesNotResurrectEarlierSequence` (core/services; unit/fake; pass)<br>`TestMaxFutureClockSkewIsOperatorBound` (core/services; unit/fake; pass)<br>`TestProbeHistorySkewedSampleCannotRestoreDeclaredLoss` (core/services; unit/fake; pass)<br>`TestProbeHistoryLateClockRegressionRepairsBeyondFreshness` (adapters/repository; hub SQLite + MariaDB; pass, MariaDB leaves 1) |  |
| T22 | Historical events arrive outside normal rollup lookback | COVERED | `TestRegionalCommitMarksDirtyBucketsAndProjectsOverallHistory` (adapters/repository; hub SQLite + MariaDB; pass, MariaDB leaves 1)<br>`TestLocalHeartbeatDirtyBucketConflictIsRetryable` (adapters/repository; hub SQLite + MariaDB; pass)<br>`TestDirtyBucketsForObservation` (core/services; unit/fake; pass) |  |
| T23 | Maintenance crosses DST/offline restart | COVERED | `TestMaintenanceCreate_ValidatesTimezone` (core/services; unit/fake; pass)<br>`TestIsActive_LegacyEmptyTimezoneUsesUTC` (core/services; unit/fake; pass)<br>`TestEdgeRecordingMaintenanceAndAuthority` (core/services; unit/fake; pass)<br>`TestEdgeMaintenanceRecordingAfterColdConfigLoad` (adapters/probe; unit/fake; pass) | `TestEdgeMaintenanceRecordingAfterColdConfigLoad` checks America/New_York spring-forward and both fall-back hours after a cold store reopen and config `Load`, with no incident or delivery inside the window |
| T24 | Capacity or certificate differs by region | COVERED | `TestProbeCapacityStateAcceptance` (adapters/repository; hub SQLite + MariaDB; pass, MariaDB leaves 7)<br>`TestProbeCapacityPagingAcceptance` (adapters/repository; hub SQLite + MariaDB; pass, MariaDB leaves 3)<br>`TestProbeCertificatePagingAcceptance` (adapters/repository; hub SQLite + MariaDB; pass, MariaDB leaves 6) |  |
| T25 | Offline acknowledgement then a new outage | COVERED | `TestAccessReplayAcknowledgementRequiresIssuedOriginalIncident` (core/services; unit/fake; pass)<br>`TestEdgeAcknowledgementAtomicRollback` (adapters/repository/edge; edge SQLite; pass) | UI pending-until-applied is the Playwright test "regional acknowledgement stays pending until its durable receipt confirms application" (`web/tests/e2e/10-probe-fleet.spec.ts`, CI e2e job) |
| T26 | Provider accepts then probe crashes | COVERED+LIVE | `TestDeliveryConsumer_T26_ProviderAcceptsThenProbeCrashes` (core/services; unit/fake; pass)<br>`TestEdgeProviderAttemptGrantLifecycle` (adapters/repository/edge; edge SQLite; pass) | live provider-attempt kill is Run F F6 |
| T27 | Queued old DOWN after recovery | COVERED | `TestDeliveryConsumer_Reconcile_OldDownAfterRecovery_DelayedSummary` (core/services; unit/fake; pass)<br>`TestDeliveryConsumer_Reconcile_AssignmentSuperseded` (core/services; unit/fake; pass) |  |
| T28 | Two hub connector owners / lease expiry | COVERED+LIVE | `TestProbeRuntimeTakeoverFencesReplay` (adapters/repository; hub SQLite + MariaDB; pass, MariaDB leaves 1)<br>`TestProbeRuntimeOwnership` (adapters/repository; hub SQLite + MariaDB; pass, MariaDB leaves 1)<br>`TestClaimBatchReacquiresLeaseExpiringDuringLockWait` (adapters/repository; hub SQLite + MariaDB; pass, MariaDB leaves 1) | two-worker takeover live in Run F F6 |
| T29 | Two probe processes share/copy identity | COVERED | `TestRuntimeIdentity_SubprocessLockContentionAndRelease` (adapters/probe; unit/fake; pass) |  |
| T30 | Partial monitor grants and revoked permissions | COVERED | `TestRBAC_MonitorGet_HiddenMonitorIs404` (adapters/http/handlers; unit/fake; pass)<br>`TestMonitorRegionalServiceScopeAndFreshness` (core/services; unit/fake; pass)<br>`TestRegionalCommandEventRequesterScope` (adapters/ws; unit/fake; pass) |  |
| T31 | ANY/ALL with UNKNOWN/PENDING/maintenance | COVERED | `TestAggregatePagingTruthTable` (core/services; unit/fake; pass) |  |
| T32 | Different probe intervals/counts | PARTIAL | `TestMonitorRegionalOverallHistory` (core/services; unit/fake; pass)<br>`TestProbeHistoryParentWeightsLatencyAndPreservesMissingCoverage` (core/services; unit/fake; pass)<br>`TestProbeHistoryMultiProbeProjection` (adapters/repository; hub SQLite + MariaDB; pass, MariaDB leaves 1) | two probes at different sample rates, duration-based overall uptime: `TestProbeHistoryUnevenProbeSamplesAreDurationWeighted` (#245, open) |
| T33 | Feature disabled and legacy local-only install | PARTIAL | `TestMonitorRegionalOverallHistoryLocalOnlySkipsReconstruction` (core/services; unit/fake; pass)<br>`TestClaimBatchSkipsRemoteOnlyAndKeepsLegacy` (adapters/repository; hub SQLite + MariaDB; pass, MariaDB leaves 1) | full legacy journey is the Playwright E2E (CI) |
| T34 | Mixed-version workers during upgrade | COVERED | `TestFleetActivationGate` (core/services; unit/fake; pass)<br>`TestHubWorkerReadinessUnattestedLeaseHolderBlocks` (adapters/repository; hub SQLite + MariaDB; pass, MariaDB leaves 1)<br>`TestHubWorkerReadinessExpiredAttestationBlocksAgain` (adapters/repository; hub SQLite + MariaDB; pass, MariaDB leaves 1)<br>`TestShardedSchedulerAttestsBeforeClaiming` (adapters/scheduler; unit/fake; pass) |  |
| T35 | Backup restore and edge data rollback | COVERED | `TestDeclarativeRestoreFleetAdmission` (adapters/repository; hub SQLite + MariaDB; pass, MariaDB leaves 1)<br>`TestOperativeStreamResetResume` (adapters/repository; hub SQLite + MariaDB; pass, MariaDB leaves 3)<br>`TestHubTransport_RestoredProbeBehindCursorLogsLoudly` (adapters/probe; unit/fake; pass) |  |
| T36 | Clear history then replay old queue | COVERED | `TestHistoryClear_WatermarkFencesReplay` (adapters/repository; hub SQLite + MariaDB; pass, MariaDB leaves 1) |  |
| T37 | High-volume replay plus new checks/config | PARTIAL+LIVE | `TestSession_FairnessAndPriority` (adapters/probe; unit/fake; pass)<br>`TestProbeHistoryQueuePriorityAndOpenWindows` (adapters/repository; hub SQLite + MariaDB; pass, MariaDB leaves 1) | high-volume drain: M6-E local pre-measure (#250) committed a 53,794-event backlog from 10 probes/1,000 assignments in ~76 s with no loss or duplicates while new checks kept arriving; supported-baseline drain is Run F/G |
| T38 | Group incident recovery with one region still down | COVERED | `TestGroupAlert_OverallPolicyGovernsRecovery` (core/services; unit/fake; pass)<br>`TestRegionalRecoveryResolvesPublicIncident` (adapters/repository; hub SQLite + MariaDB; pass, MariaDB leaves 3) |  |
| T39 | Disabled inherited escalation policy | COVERED | `TestEscalationResolve_DisabledPolicyDoesNotFallThrough` (core/services; unit/fake; pass)<br>`TestEscalationStart_DoesNotTouchStepZero` (core/services; unit/fake; pass) |  |
| T40 | Scope/template redaction | COVERED | `TestRenderNotificationTemplate_MonitorAndGroupScopes` (core/domain; unit/fake; pass)<br>`TestRedactSecretConfig_MasksCredentialsAtAnyDepth` (core/domain; unit/fake; pass)<br>`TestRedactNotificationConfig_MasksDeliveryURL` (core/domain; unit/fake; pass)<br>`TestRegionalTransportRepositoryRefusalClosesWithRedactedError` (adapters/probe; unit/fake; pass) |  |

## Historical follow-up list (9 November)

The following list records the original gaps, not current PR state. The named tests are now present and mapped as described below; the live and deployment-shaped gates remain separate.

- **T08:** `TestProbeReplayOfflineOutageAndRecovery` (#244). An outage and recovery recorded entirely offline are replayed once, then again after a lost ACK. History keeps the real check times, and there are zero hub-side pages or intents. The live part is Run F F1.
- **T05 and T11:** `TestKillHubIngest` (#241) SIGKILLs a real process inside the hub ingest transaction on SQLite and MariaDB. Each batch is all present or all absent, and no ACK precedes its commit.
- **T15:** `TestProbeRevokedReconnectIsRefused` (#246). A revoked probe cannot renew, reconnect, take a runtime owner, activate a credential, be re-enabled or write history.
- **T32:** `TestProbeHistoryUnevenProbeSamplesAreDurationWeighted` (#245). Two probes at 15 s and 60 s give duration-based overall uptime that is independent of sample counts.
- **T03:** populated-row preservation is the M6-B rehearsal (#240).
- **T33 and T37:** T33's full legacy journey is the Playwright E2E. T37's high-volume drain has a local pre-measure in #250; the supported-baseline drain is Run F/G.

T18, T23 and T25 were PARTIAL in the first version of this map. Reading their tests showed that they already cover the row, so they are COVERED now (see the notes).

## Mapping reconciliation, 15 November 2026

The TSV now includes landed tests omitted by the original map:

- T04/T13/T17: `TestEdgeKillReplayACK`, `TestEdgeKillConfigActivation`, and `TestEdgeKillCredentialActivation`.
- T05/T11: `TestKillHubIngest`. This proves a transaction/process-death boundary, not sustained database failure while a transport remains viable. Global DB write stalls can correctly revoke connector authority and close the socket.
- T08: `TestProbeReplayOfflineOutageAndRecovery`; its code gap is now PARTIAL+LIVE, not GAP+LIVE. Actual offline target outage/recovery has separate bounded live evidence in [the 15 November follow-up](M6_FOLLOWUP_2026-11-15.md); it is not inferred from this repository test.
- T15: `TestProbeRevokedReconnectIsRefused`.
- T20: `TestProbeHealthFrameReportsDiskFull` in `cmd/probe`, requiring the same isolated Linux `/data` tmpfs discipline as the critical-commit fixture.
- T26/T28: `TestKillProviderAttempt` and `TestKillOwnershipTakeover`; retain the additional live-provider/two-worker acceptance boundary.
- T32: `TestProbeHistoryUnevenProbeSamplesAreDurationWeighted`.

The later 15 November run at `d9cd2d8` passed all 130 tests then mapped on
SQLite and MariaDB, including the Linux ENOSPC fixtures. The same report
records separate live campaigns for offline DOWN/UP notification, repeated
short reconnects, worker takeover and sustained selective ingest failure.
Each result identifies its tested revision, workload and limits.
[15 November follow-up](M6_FOLLOWUP_2026-11-15.md)

The current TSV selects **132 distinct top-level tests in 10 packages** across
T01–T40. T28 adds `TestEdgeRuntimeFencingConfigReceiptAndShutdown`, which uses
real TLS/WebSocket sessions and an edge SQLite database to check config
commits and acknowledgement commands across connection generations.
`TestProbeTakeoverRunsInFlightCheckOnce` counts actual HTTP checks during a
hub owner change and verifies one observation for the held request. T02 uses
the raw-history timestamp-tie test and `TestM5HistoryAPI` for full-window chart
ties on each database. Verify the current selection with the database and
disk-full fixtures and inspect skips in the runner output. The 9 and
15 November results apply to their respective selections. The probes-disabled
Playwright journey and representative operational rehearsals have separate
acceptance criteria.

## T26 standalone probe crash after webhook acceptance, 6 December 2026

Two runs used a disposable SQLite hub, a TLS-enrolled standalone probe with
its own SQLite store, and a recording HTTP receiver on the same Linux host.
Each run used a fresh store and unmodified binaries built from the revision
shown. The monitor ran every five seconds with no retries or reminder pages.

| Revision | Time between the two DOWN requests | Retry grant after the original lease expired | Receiver sequence |
|---|---:|---:|---|
| `af01c8e` | 60.71 s | 710 ms | DOWN, DOWN, UP |
| `ee009e3` | 60.32 s | 327 ms | DOWN, DOWN, UP |

The receiver wrote the first DOWN to disk, called `fsync`, and held its HTTP
response. A read-only query showed one leased `edge_delivery_outbox` row and
one `edge_provider_attempts` grant. The probe then received `SIGKILL` and
restarted on the same data directory. Through the original 60-second lease,
the receiver count stayed at one. The retry kept the same delivery ID, source
incident ID and transition version. Its new grant succeeded. The first grant
still read `in_flight` with `finished_at` null, preserving the unknown outcome.
After the target recovered, a separate UP delivery succeeded on its first
attempt for the same incident. On `ee009e3` the hub mirrored exactly two
terminal delivery results, DOWN at attempt 2 and UP at attempt 1. All fixture
listeners and temporary identity stores were removed after each run.

This exercises the standalone probe and HTTP provider crash boundary on
loopback. The documented external duplicate window applies to regional
at-least-once delivery. [Operator requirements](M6_OPERATOR_REQUIREMENTS.md)

## T14 result after a settings change, 26 December 2026

A hub used to throw away a result if settings were saved during its check, even
if they were about another monitor.
`TestRecordRejectsInFlightCheckOnActiveRevisionMismatch` required that, so T14
now selects `TestRecordRefusesAResultOfOtherSettings` instead: a result is only
refused if the monitor itself is checked in another way since then. The two
other T14 tests still require that a result is refused after a changed
generation or a removed assignment; for the generation, the error is now
`ErrSettingsChanged`. `TestResultAfterASettingsChange` checks the rule in the
storing transaction on SQLite and MariaDB. It isn't part of this map, but the
MariaDB gate requires it.
