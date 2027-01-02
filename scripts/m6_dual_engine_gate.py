#!/usr/bin/env python3
"""Backend race gate on a newly created, disposable MariaDB test DB.

Default scope is the full backend; --scope m8-install-journal selects the
journal's hermetic domain/use-case and exact SQLite/MariaDB acceptance leaves.
--scope m8-install-runner also requires the one-shot coordinator's real-store leaves.
--scope m8-stage-authorization adds irreversible admission/signing acceptance and
validates ordered package/test lifecycles, including its 18 SQLite leaves.
The image and Go modules/toolchain must already be cached. This gate is a
backend regression run, NOT proof that the full section-13 matrix or a canary
was executed. Never accepts an externally supplied test DSN.
"""

import argparse
import collections
import json
import os
import secrets
from pathlib import Path
import subprocess
import time
import uuid

ROOT = Path(__file__).resolve().parents[1]
DEFAULT_IMAGE = "mariadb:11"
SKIPS_ALLOWED = {
    "TestDatabaseChecker_Check_MongoDB_RealServer",  # optional external target
    "TestTelegramSender_Send_DownSeverity",          # optional provider
    "TestEdgeCheckCrashChild",                        # killed only by its parent test
    "TestConfigGroupCycleHelperProcess",               # invoked by required parent cases below
    "TestEdgeDiskFullCriticalCommit",                 # dedicated Linux tmpfs gate
}
REQUIRED = {
    "TestConfigGroupCycle_DoesNotKillProcess/self",
    "TestConfigGroupCycle_DoesNotKillProcess/two",
    "TestConfigGroupCycle_DoesNotKillProcess/three",
    "TestEdgeCheckCrashAroundCommit/inside-transaction",
    "TestEdgeCheckCrashAroundCommit/after-commit",
    "TestHubWorkerReadinessAttestationIsUtcBound/mariadb",
    "TestSession_IncomingFrameRejections/oversized_inbound_frame_terminates_the_reader",
    "TestMariaDB037ResumesEveryCommittedStatementPrefix",
    "TestMariaDB037RejectsMalformedExistingIndex",
    "TestMariaDBMigrationOwnershipBlocksUntilOwnerReleases",
    "TestMariaDBMigrationDiscardsConnectionWhenLockReleaseFails",
    "TestDeclarativeRestoreFleetAdmission/mariadb",
    "TestMonitorUpdatePreservesConcurrentWorkerLease/sqlite",
    "TestMonitorUpdatePreservesConcurrentWorkerLease/mariadb",
    # These exact unsuffixed leaves use MariaDB-only fixtures. They must run;
    # aggregate engine counts or a parent PASS cannot establish their coverage.
    "TestMonitorMutationsWaitBeforeAppliedSourceGraph/update",
    "TestMonitorMutationsWaitBeforeAppliedSourceGraph/delete",
    "TestMonitorMutationsRejectMissingLocalRegistration/update",
    "TestMonitorMutationsRejectMissingLocalRegistration/delete",
    "TestMonitorDeleteConcurrencyDiagnostic/AppliedSourceReaderVersusDelete",
    "TestMonitorDeleteConcurrencyDiagnostic/DeleteVersusWorkerLeaseLifecycle",
    "TestMonitorDeleteReplayDiagnostic/ReplayCommitVersusDelete",
    "TestMonitorDeleteReplayDiagnostic/CurrentSnapshotCommitVersusDelete",
    # M7 receipt-backed reads must execute on InnoDB, not only SQLite.
    "TestRemoteAppliedConfigContract/mariadb/ImmutableReceiptSelection",
    "TestRemoteAppliedConfigContract/mariadb/ConcurrentReceiptRead",
    "TestRemoteAppliedConfigContract/mariadb/MissingReceipt",
    "TestRemoteAppliedConfigContract/mariadb/ReceiptHash",
    "TestRemoteAppliedConfigContract/mariadb/ReceiptHub",
    "TestRemoteAppliedConfigContract/mariadb/ReceiptCount",
    "TestRemoteAppliedConfigContract/mariadb/ReceiptTime",
    "TestRemoteAppliedConfigContract/mariadb/SnapshotHash",
    "TestRemoteAppliedConfigContract/mariadb/SnapshotHub",
    "TestRemoteAppliedConfigContract/mariadb/ActiveCount",
    "TestRemoteAppliedConfigContract/mariadb/ForeignActiveTarget",
    "TestRemoteAppliedConfigContract/mariadb/AuthenticationAndValidation",
    "TestDeliveryConfigEvidenceAPI/mariadb",
    "TestLocalDeliveryConfigContract/mariadb/ImmutableReceiptSelection",
    "TestLocalDeliveryConfigContract/mariadb/ConcurrentReceiptRead",
    "TestLocalDeliveryConfigContract/mariadb/MissingReceipt",
    "TestLocalDeliveryConfigContract/mariadb/ReceiptHash",
    "TestLocalDeliveryConfigContract/mariadb/ReceiptCount",
    "TestLocalDeliveryConfigContract/mariadb/ReceiptTime",
    "TestLocalDeliveryConfigContract/mariadb/SnapshotHash",
    "TestLocalDeliveryConfigContract/mariadb/ForeignActiveTarget",
    "TestLocalDeliveryConfigContract/mariadb/AuthenticationAndValidation",
    "TestLocalDeliveryConfigEvidenceAPI/mariadb",
    "TestAssignmentRevisionBindingContract/mariadb/LocalBoundABA",
    "TestAssignmentRevisionBindingContract/mariadb/StalePreparedNoLegacyFallback",
    "TestAssignmentRevisionBindingContract/mariadb/LegacyLocalExecutionAndRefresh",
    "TestAssignmentRevisionBindingContract/mariadb/RemoteReceiptBinding",
    "TestAssignmentRevisionBindingContract/mariadb/InvalidSourceRevision",
    "TestAssignmentRevisionSessionContract/mariadb/regional",
    "TestAssignmentRevisionSessionContract/mariadb/aggregate",
    "TestAssignmentRevisionSessionContract/mariadb/both",
    # Local regional application facts must exercise real hub transactions.
    "TestLocalRegionalApplicationContract/mariadb/regional",
    "TestLocalRegionalApplicationContract/mariadb/aggregate",
    "TestLocalRegionalApplicationContract/mariadb/both",
    "TestLocalRegionalApplicationContract/mariadb/ActivationRollback",
    "TestLocalRegionalApplicationContract/mariadb/RetryAndUpgrade",
    "TestLocalRegionalApplicationContract/mariadb/PartialUpgrade",
    "TestLocalRegionalApplicationContract/mariadb/RecordingFence",
    "TestLocalRegionalApplicationContract/mariadb/Migration",
    "TestLocalRegionalApplicationContract/mariadb/PresentMismatch/assignment_revision",
    "TestLocalRegionalApplicationContract/mariadb/PresentMismatch/generation",
    "TestLocalRegionalApplicationContract/mariadb/PresentMismatch/hub_id",
    "TestLocalRegionalApplicationContract/mariadb/PresentMismatch/sha256",
    "TestLocalRegionalApplicationContract/mariadb/PresentMismatch/monitor_id",
    "TestLocalRegionalApplicationContract/mariadb/PresentMismatch/stream_id",
    "TestLocalRegionalApplicationContract/mariadb/PresentMismatch/alert_delivery",
    "TestLocalRegionalApplicationContract/mariadb/OutboxBeforeSend",
    "TestLocalRegionalApplicationContract/mariadb/EscalationEnqueue",
    # Authenticated reports need real receipt/session/expiry/atomicity coverage.
    *{
        f"TestRemoteRegionalApplicationContract/mariadb/{case}"
        for case in (
            "ReceiptPrerequisite", "ImmutableReconnectAndABA", "TupleAndBatchRollback",
            "CorruptRetainedAndDuplicate", "ConcurrentDuplicate", "LeaseExpiresDuringDecode",
            "CancellationAndRedaction", "Migration", "ResetPending",
            "SessionFence/owner", "SessionFence/generation", "SessionFence/expiry",
            "SessionFence/disabled", "SessionFence/revoked", "SessionFence/stream",
            "SessionFence/retired", "SessionFence/key", "SessionFence/hub",
            "TupleAndBatchRollback/monitor", "TupleAndBatchRollback/binding",
            "TupleAndBatchRollback/generation", "TupleAndBatchRollback/revision",
            "TupleAndBatchRollback/hash", "TupleAndBatchRollback/stream",
            "TupleAndBatchRollback/target", "TupleAndBatchRollback/aggregate",
            "TupleAndBatchRollback/both", "TupleAndBatchRollback/unbound",
        )
    },
    *{
        f"TestDeliveryPreparationContract/mariadb/{case}"
        for case in (
            "Positive", "Prerequisites", "CurrentABA", "ImmutableDuplicates",
            "CapabilityStarvation", "StaleSessionExpiryRollback", "ServiceDispatch",
            "StaleSessionExpiryRollback/owner", "StaleSessionExpiryRollback/generation",
            "StaleSessionExpiryRollback/hub",
        )
    },
    *{f"TestDeliveryPreparationSessionContract/mariadb/{mode}"
      for mode in ("regional", "aggregate", "both")},
    *{f"TestOperativeCutoverContract/mariadb/{case}" for case in ("ColdMembership", "DrainAmbiguousResumes", "DrainExpiredInFlightResumes", "DrainPendingAndStarted", "FencesAndStageOrder", "GateSuppression", "LocalProviderJournal", "MigrationConstraints", "MissingPreparation", "RemoteMembership", "aggregate", "both",)},
    *{f"TestOperativeRefinementContract/mariadb/{case}" for case in ("AdoptionFutureReceipt", "AdoptionObservationBoundary", "AdoptionReceiptBoundary", "BusyCodeAlignsAndRearms", "CorruptionBlocks", "DigestMismatchRefused", "DigestOnlyPlans", "DisableDrainsApplying", "DisableDrainsQuiesced", "DisableDrainsQuiescing", "RemoteBusyRearmsFromReceipt", "RepeatThrottle", "ResumeWithdrawsQueuedPhase", "StandbyNeverPreventsOperativeOpen",)},
    *{f"TestOperativeProviderLifecycle/mariadb/{case}" for case in ("AmbiguousSendDoesNotRefuseQuiesce", "ProviderErrorDoesNotBlockDrain", "aggregate", "both",)},
    *{f"TestOperativeProviderLifecycle/mariadb/WebhookScopes/{mode}"
      for mode in ("regional", "aggregate", "both")},
    *{f"TestOperativeCutoverSessionContract/mariadb/{case}" for case in ("aggregate", "both",)},
    *{f"TestOperativeUpgradeContract/mariadb/{case}" for case in ("LegacyAmbiguity", "HeldRuntime",)},
    *{f"TestOperativeProviderFences/mariadb/{case}" for case in ("MissingRegionalFact", "MissingPreparation", "AvailableAt", "FinishClockRollback")},
    *{f"TestOperativeActivationCycle/mariadb/{case}" for case in ("aggregate", "both",)},
    *{f"TestAggregateStandbyContract/mariadb/{case}"
      for case in (
          "regional", "aggregate", "both", "ColdPlanningDeadline", "EvidenceFilters",
          "AdministrativeABA", "ChannelIdentity", "AtomicRollback", "LeaseFences",
          "ExpiryDuringEvaluation", "LockWaitExpiry", "ConcurrentWorkers", "Migration",
          "WorkerBeforeAssignment", "CurrentAfterReplay", "UnknownHolds",
          "CorruptStandbyRegional", "ConcurrentStateWriter", "ClockDomains",
          "RepeatSettings", "IndependentBatch",
      )},
    *{f"TestDeliveryPreparationRoundContract/mariadb/{case}"
      for case in (
          "RemoteReuseCold", "TerminalCooldownRearm", "ExpiryRearm", "MixedAllSources",
          "HistoricalFailure", "ABA", "AtomicRollback", "CorruptMembership",
          "ConcurrentCreators", "CanceledStaleAuthority", "Migration",
      )},
    *{f"TestLocalDeliveryPreparationRoundRefresh/mariadb/{mode}" for mode in ("aggregate", "both")},
    *{f"TestDeliveryPreparationRoundSessionContract/mariadb/{mode}" for mode in ("aggregate", "both")},
    *{f"TestLocalDeliveryPreparationContract/mariadb/{case}"
      for case in (
          "regional", "aggregate", "both", "AtomicRollback", "RetryAndColdUpgrade",
          "PartialUpgrade", "ModeAndPolicyABA", "PrerequisitesAndCancellation",
          "ConcurrentSelection", "Migration", "WorkerBeforeAssignment",
          "PresentMismatch/assignment_revision", "PresentMismatch/generation",
          "PresentMismatch/hub_id", "PresentMismatch/sha256", "PresentMismatch/monitor_id",
          "PresentMismatch/stream_id", "PresentMismatch/alert_delivery",
      )},
}

# M8 discovery must exercise real database authority, not merely compile or
# pass a SQLite-only/parent test. Keep each operation leaf mandatory.
REQUIRED |= {
    f"TestM8PreflightOperationContract/mariadb/{case}"
    for case in (
        "CreateCommitAndExactRetryIdentity", "BeginOwnerExpiryFences",
        "FinishStateExpiryAndIdempotentRetry", "CancellationIntentVersusJoinedOutcome",
        "ExpiredCancellationCannotFinishLate", "ObserveColdReadNeverCreates",
        "SeparateConnectionConcurrentCreates", "CancelFinishRaceStaysConsistent",
        "RawCorruptionAndSchemaRefusal", "ConflictPathsRollbackWithoutPartialWrite",
        "ClockRollbackNeverRewindsUpdatedAt", "DowngradeRefusesNonterminalKeepsTerminalHistory",
    )
} | {"TestM8PreflightAPI/mariadb", "TestM8PreflightClockAfterAuthorityLock/mariadb"}


# #133: remote last seen is persisted, fenced, hub-observed contact.
REQUIRED |= {"TestProbeLastContactContract/mariadb"}

# #157: the probe-reported queue shares the contact fence and survives restart.
REQUIRED |= {"TestProbeReportedQueueContract/mariadb"}

# #195: the charts aggregate their whole window in SQL; the bucket arithmetic
# and status runs must match the Go aggregation on InnoDB, including through a
# non-UTC session time_zone, and both production chart entry points must span
# the labelled window.
REQUIRED |= {
    "TestChartAggregateEquivalence/mariadb", "TestChartAggregateEquivalence/mariadb-session-plus7",
    "TestPublicChartCoversFullWindow/mariadb", "TestAuthenticatedChartCoversFullWindow/mariadb",
}


# A decision must be consumed exactly once even across different active owners.
REQUIRED |= {
    f"TestMCPOAuthDecisionContract/mariadb/{case}"
    for case in (
        "ApproveAndExchange", "DenyAndReplay", "ConcurrentDecisions",
        "FailedInsert", "DeadlineAndOwner", "PruneDecisions", "BrowserChoice", "TokenTransport",
        "DecisionMigration",
    )
}

# Activity must follow the owner-first lock order that only InnoDB can show.
REQUIRED |= {
    f"TestMCPOAuthActivityContract/mariadb/{case}"
    for case in (
        "NoInferredUse", "RecordedUse", "OwnerLockOrder",
        "ConcurrentRefresh", "ActivityMigration",
    )
}

# P02 enrollment and plan storage must hold under InnoDB locks and clocks.
REQUIRED |= {
    f"TestAutomationJournalContract/mariadb/{case}"
    for case in (
        "EnrollmentInvariants", "PrepareAndReplay", "PrepareNeedsLiveEnrollment",
        "PrivilegeChangeEndsAutomation", "CancelExpireAndPrune", "ConcurrentPrepare",
        "RevokeEnrollment", "ChallengeLifecycle", "ChallengeBindings",
        "ConcurrentConsume", "ApplyCreate", "ApplyRefusals",
        "ApplyRollsBackWithoutAudit", "ApplyAfterDeadlock", "ConcurrentApply", "ConcurrentCancelAndApply",
        "EnrolledKeyLifecycle",
        "EnrolledKeyRefusals", "PlanLimits", "JournalMigration",
    )
}

# L01 exit: enrollment, MCP and REST plans, passkey review and the switch,
# end to end through the real router and MCP SDK on InnoDB.
REQUIRED |= {
    f"TestAutomationEndToEnd/mariadb/{case}"
    for case in (
        "Enroll", "PrepareOverMCP", "ReviewAndApprove", "LostResponse",
        "PrepareOverRESTAndAuditFailure", "Cancel", "SwitchedOff",
    )
}

# Grant-level throttling and expiry require real database clocks and cascades.
REQUIRED |= {
    f"TestMCPOAuthRetentionContract/mariadb/{case}"
    for case in ("RotationBudget", "BudgetRollback", "PruneLifecycle", "PruneBounds")
}

# A passing parent alone does not prove cross-pool code redemption on InnoDB.
REQUIRED |= {
    f"TestMCPOAuthCodeGrantContract/mariadb/{case}"
    for case in (
        "BindingAndReplay", "ConcurrentRedemption", "FailedActivation",
        "ExpiryAndOwner", "MigrationDownUp", "RefreshReplay", "ConcurrentRefresh",
        "RefreshRollback", "RefreshDeadlines", "RefreshMigration",
        "LiveAccess", "AccessDeadlines", "LiveOwner", "OwnerRevocation", "RevokeVersusRefresh",
    )
}

# The browser's grant manager must enforce owner isolation on real InnoDB.
REQUIRED |= {
    f"TestMCPOAuthApplicationsContract/mariadb/{case}"
    for case in ("OwnedPage", "RevokeSession", "StaleRegistration")
}

# OAuth access tokens at /api/mcp: a distinct read-only principal whose grant,
# owner and visibility are re-read from InnoDB on every call and replica.
REQUIRED |= {
    f"TestMCPOAuthBearerContract/mariadb/{case}"
    for case in (
        "ReadOnlyTools", "LiveVisibility", "FailedRefreshKeepsToken", "RefreshSupersedes",
        "ReplayRevokesEverywhere", "OwnerRevocation", "SessionAndKeyUnchanged", "InactiveOwner",
    )
}

# OAuth for external MCP clients as MCP_OAUTH_ENABLED mounts it: the whole
# flow through the production router, alternating replicas on InnoDB.
REQUIRED |= {
    f"TestMCPOAuthEnablement/mariadb/{case}"
    for case in (
        "Discovery", "ConsentAndExchange", "BearerAcrossReplicas",
        "ConnectedApplications", "RevocationEverywhere", "Admission",
    )
}

# TOTP replay protection (#123) is enforced by the database: each scenario
# must pass on real MariaDB, not only on SQLite or a skipped parent.
REQUIRED |= {
    f"TestTOTPReplayContract/mariadb/{case}"
    for case in (
        "ConcurrentHubsSameStepExactlyOneWins", "ConcurrentConsumeSameStepExactlyOneWins",
        "ReuseAfterRestartRefusedNewStepWorks", "SkewWindowIsDeterministic",
        "RotationFencesStaleGeneration", "ProfileUpdateCannotRewriteTOTPState",
        "DeactivatedUserCannotConsume", "StorageFailureFailsClosed", "Migration090DownUp",
    )
}


# API key last use must hold on InnoDB TIMESTAMP columns: UTC seconds, the
# interval re-checked in the UPDATE, and never moved backward.
REQUIRED |= {
    f"TestAPIKeyLastUsedContract/mariadb/{case}"
    for case in (
        "NeverUsedIsNull", "FirstUse", "WithinInterval", "NeverBackward",
        "AfterInterval", "MissingKey", "ProductionMiddleware",
    )
}

# Delivery claims must survive MariaDB 11.6.2+ snapshot isolation: concurrent
# commits to rows the locking scan passes raise Error 1020 unless retried.
REQUIRED |= {"TestDeliveryClaimSnapshotConflict/mariadb"}

# A hub alert about a probe's connection must follow the newest settings on InnoDB,
# also while the lost probe cannot confirm them. It must outlive unrelated changes, and
# must not outlive a change to its own channel.
REQUIRED |= {
    f"TestHubWatchdogUsesNewSettingsOfALostProbe/mariadb/{case}"
    for case in (
        "channel_turned_on", "channel_turned_off", "other_settings_saved",
        "channel_edited_while_the_alert_waits", "channel_edited_and_changed_back",
        "channel_edited_but_not_prepared", "channel_edited_during_the_evaluation",
        "channel_replaced_while_the_alert_waits", "alert_switched_off",
    )
}

# Saving settings must not lose the result of a running check on InnoDB, and must not
# fail because of a deadlock or a newer change. The names without an engine use
# MariaDB-only fixtures, because SQLite has one writer at a time.
REQUIRED |= {
    f"TestResultAfterASettingsChange/mariadb/{case}"
    for case in (
        "address_changed", "address_changed_and_changed_back", "address_changed_but_not_applied",
        "channel_turned_off", "escalation_policy_assigned", "more_retries", "nothing_changed",
        "other_monitor_saved", "other_monitor_saved_but_not_applied", "remote_probe_added",
    )
} | {
    f"TestSettingsAreSavedAfterADeadlock/{case}"
    for case in (
        "monitor_added", "channel_deleted", "folder_deleted", "policy_deleted", "tag_deleted",
        "policy_saved", "channel_linked", "maintenance_linked",
    )
} | {
    "TestResultWaitsForSavedSettings/mariadb/another_probe_added",
    "TestResultReadsItsSettingsAgain/mariadb",
    "TestSlowChecksAreStoredWhileSettingsChange/mariadb/leases",
    "TestMonitorIsSavedWhileItsLeaseIsRenewed",
    "TestFolderIsDeletedWhileSomebodySaves/the_folder",
    "TestFolderIsDeletedWhileSomebodySaves/its_monitor",
    "TestResultsAndSettingsLockInTheSameOrder/monitor_saved",
    "TestResultsAndSettingsLockInTheSameOrder/settings_applied",
    "TestMonitorIsAddedWhileAResultIsStored",
}

# The hub must find due alerts without a walk through all finished ones, and the
# cleanup must keep what tells whether somebody knows about an open outage.
REQUIRED |= {
    "TestDeliveriesAreFoundWithTheirIndex/mariadb",
    "TestFinishedDeliveriesAreDeleted/mariadb",
    "TestCleanupAfterADeadlock",
    "TestCleanupDuringALongOutage/mariadb/told=true",
    "TestCleanupDuringALongOutage/mariadb/told=false",
}

# Steps are claimed one by one, and the last confirmed result tells whether an outage goes
# on. Unused settings copies must go, but none that an alert or a probe still needs.
REQUIRED |= {
    "TestEscalationContract_MariaDB/ClaimStepTakesOneListedStepOnce",
    "TestLastConfirmedHeartbeat/mariadb",
    "TestHubOldRecoveryIsNotSentDuringTheNextOutage/down_again/mariadb",
    "TestUnusedConfigurationsAreDeleted/mariadb/replaced_long_ago",
    "TestUnusedConfigurationsAreDeleted/mariadb/an_alert_waits_since_revision_2",
    "TestUnusedConfigurationsAreDeleted/mariadb/an_outage_began_under_revision_2",
    "TestUnusedConfigurationsAreDeleted/mariadb/with_prepared_alerts",
    "TestWaitingAlertAfterTheConfigCleanup/mariadb",
    "TestConfigurationsOfARemoteProbe/mariadb/reports",
    "TestConfigurationsOfARemoteProbe/mariadb/lost_for_30_days",
    "TestConfigCleanupAfterADeadlock",
}

# The probe watchdog settings API (#120) must hold its auth, validation,
# revision and no-receipt contract on real MariaDB through the production router.
REQUIRED |= {"TestProbeWatchdogSettingsAPIContract/mariadb"}

# A probe's own alert channel list must route, fall back and keep its revision
# fence on real MariaDB, through the store and the production router.
REQUIRED |= {
    f"TestProbeAlertChannelsContract/mariadb/{case}"
    for case in (
        "ProbeAlertsOwnListWithoutHub", "WaitingAlertAfterListChange",
        "SnapshotScope", "NoListKeepsDocument",
        "DeletedChannelFallsBack", "ConcurrentCASAndRestart",
        "LateRollbackAndBounds", "MigrationRoundTrip",
    )
} | {"TestProbeAlertChannelsAPIContract/mariadb", "TestConfigProbeAlertChannelsContract/mariadb"}


# The aggregate paging gate (#119) must refuse, with no partial writes, on
# real MariaDB through the production router and stores.
REQUIRED |= {"TestAlertDeliveryGateContract/mariadb"}

# #192: a probe restored behind the hub cursor resumes storing history through
# the production replay service, and an unreconcilable gap is refused and logged,
# on real MariaDB.
REQUIRED |= {"TestProbeReplayRestoredCursor/mariadb", "TestProbeReplayUnreconcilableStreamLogged/mariadb"}

# The idle aggregate delivery claim must report no work, not panic, on real
# MariaDB at both the store and the production worker entry point.
REQUIRED |= {"TestClaimAggregateDeliveryEmptyQueue/mariadb", "TestOperativeDeliveryProcessNextIdle/mariadb"}

# #191: a busy-refused cutover quiesce keeps the regional page path, and an
# unresolvable hub attempt never opens a barrier, on real MariaDB.
REQUIRED |= {"TestOperativeProviderLifecycle/mariadb/BusyQuiesceKeepsRegionalPaging", "TestOperativeHubUnsettledAttemptDefersBarrier/mariadb/in_flight", "TestOperativeHubUnsettledAttemptDefersBarrier/mariadb/ambiguous"}


# #209: a cutover barrier that cannot activate drains after its deadline and
# backs off before re-entry, on real MariaDB.
REQUIRED |= {
    f"TestOperativeCutoverDeadline/mariadb/{case}"
    for case in ("StalledQuiesceDrains", "StalledApplyReleasesQuiescedMember", "StalledPreparingDrains", "DisabledPreparingArmsOnEnable", "DisabledPreparingCompletesOnEnable", "ReentryBacksOff", "RefusalBlockDrains")
}

# #213: restart must not replay admitted aggregate I/O or strand obsolete work.
REQUIRED |= {
    f"TestOperativeAggregateRestart/mariadb/{case}"
    for case in ("crashed", "succeeded", "ambiguous", "not_started", "ungranted", "retry_drained", "retry_active", "retry_ungranted", "crashed_recovered", "live_budget")
} | {
    f"TestOperativeAggregateReceiptLoss/mariadb/{case}"
    for case in ("before_journal_commit", "after_journal_commit")
}

REQUIRED |= {"TestOperativeAggregateBoundedRetry/mariadb"}

# The hub's clock may differ from that of the database, which judges the lease of an alert.
REQUIRED |= {
    f"TestOperativeAggregateHubClock/mariadb/{case}"
    for case in ("behind", "far_behind", "ahead", "lease_expired")
}

# An outage nobody was told about is still due after a hub got its first remote probes.
REQUIRED |= {
    f"TestHubOutageBeforeProbesWereSetUp/{case}/mariadb"
    for case in ("no_active_channel_yet", "no_linked_channel_yet", "already_alerted", "provider_failed")
}

# Aggregate claims must survive MariaDB 11.6.2+ snapshot isolation and
# concurrent hub workers: churn on deliveries a claim never takes must not
# abort it, a stale choice carries no authority, and replicas claim distinct rows.
REQUIRED |= {
    f"TestAggregateClaim{case}/mariadb"
    for case in ("SnapshotConflict", "SkipsInFlight", "RechecksUnderLock", "ConcurrentWorkers")
}

# #219: migration 094 settles grants an rc.4 hub left in_flight under a
# terminal delivery, on real MariaDB.
REQUIRED |= {"TestOperativeAttemptBackfill/mariadb"}

# #213: a session lapse on an ACTIVE barrier holds within a bounded grace.
REQUIRED |= {
    f"TestOperativeSessionLapse/mariadb/{case}"
    for case in ("ExpiredLeaseHoldsActive", "ReconnectBeforeAttestHoldsActive", "ConnectedUnattestedBeyondGraceDrains", "ReconnectReleasesBackedOffDrain", "ReleasedSessionHoldsActive", "ReleasedBeyondGraceDrains", "ReleasedWithoutContactDrains", "LapseBeyondGraceDrains", "FailedReconnectAttemptsHoldActive", "RepeatedReconnectsBeyondGraceDrain", "WithdrawnCapabilityDrains")
}

# #228: a member stream reset during a barrier still resumes that member on its
# new stream, in both orderings, on real MariaDB.
REQUIRED |= {
    f"TestOperativeStreamResetResume/mariadb/{case}"
    for case in ("ResumeQueuedBeforeActivation", "ResumeIssuedAfterActivation")
}

INSTALL_JOURNAL_REQUIRED = {
    f"TestM8InstallJournalStore/mariadb/{case}"
    for case in (
        "AtomicCreateAndImmutableRetry", "OwnerStateExpiryFences",
        "CommittedPrerequisiteAndOneAttempt", "ResourceOutcomeIdempotency",
        "UnknownOutcomeStopsDependents", "CancellationIntentVersusJoinedFinish",
        "ColdExpiryMakesInFlightUnknown", "CorruptGraphRefusalBeforeReconcile",
        "ConflictRollsBack", "GlobalAttemptIdentity", "DowngradeGuard",
        "UTCAndClockRollback", "SeparateConnectionConcurrentAdmission",
    )
} | {
    f"TestM8InstallJournalSchema/mariadb/{case}"
    for case in (
        "OperationNullCode_failed", "OperationNullCode_canceled",
        "OperationNullCode_interrupted", "ResourceNullCode_not_started",
        "ResourceNullCode_unknown", "SubmicrosecondCorruptionRefused",
        "SubmicrosecondResourceCorruptionRefused",
    )
} | {
    f"TestM8InstallJournalLifecycle/mariadb/{case}"
    for case in (
        "ResourcesReadyIsNotInstallation/systemd", "ResourcesReadyIsNotInstallation/docker",
        "CancellationRequiresIntent", "LostAcknowledgementNeverReplays",
        "ColdReplicaAndLateReport", "LastResourceCancelRace",
        "ConcurrentReadersAndReservations", "CorruptionBeforeExpiry",
    )
} | {
    f"TestM8InstallJournalClockAfterAuthorityLock/mariadb/{action}"
    for action in ("Begin", "Reserve", "Record", "Finish", "Observe", "Cancel")
}
INSTALL_RUNNER_REQUIRED = {
    f"TestM8InstallRunner/mariadb/{case}"
    for case in (
        "ResourcesReady/systemd", "ResourcesReady/docker", "ConcurrentRunSingleBegin",
        "LostReservationAckNoInvocation", "RemoteCancelJoinsBeforeTerminal",
        "OwnerLossUnknownStopsDependents", "FinalAppliedOwnerLoss", "ColdExpiryRejectsLateApplied",
        "MalformedOutcomeCannotAdvance", "IdentityOwnerNoDispatch",
        "ObservationLossStopsDispatch",
    )
}
STAGE_AUTHORIZATION_REQUIRED = {
    f"TestM8BinaryStageAuthorization/mariadb/{case}"
    for case in (
        "GrantBindsCommittedReservation", "RejectPlannedResource",
        "RejectUncommittedPredecessor", "IdentityOwnerAttemptMismatch",
        "CancelBeforeAdmission", "AdmissionBeforeCancel", "ExpiryAfterLock",
        "CorruptGraphNoGrant", "ConcurrentAdmissionSingleGrant", "ExactReplayNoGrant",
        "DifferentChallengeNoRearm", "LostAdmissionAckNoSign", "SignFailureConsumesAdmission",
        "CallerCanceledAfterCommitNoGrant", "IndependentReaderSeesAdmissionBeforeSign",
        "ColdReopenNoGrant", "ClockRollbackStamp", "DowngradeRetainsAdmission",
    )
}
HOST_ACTION_LEAVES = (
        "AdmitsAndGrantsVerifiedSignature", "CallerCanceledAfterCommitNoGrant",
        "CancelRequestedRefused", "CanceledContextRefused", "ClockRollbackStamp",
        "ConcurrentAdmissionSingleGrant", "CorruptGraphNoGrant", "DifferentChallengeNoRearm",
        "ExactReplayConflict", "ExpiredDeadlineDBClock", "ExpiryAfterAuthorityLock",
        "IdentityMismatch", "IndependentReaderSeesAdmissionBeforeSign",
        "LostAdmissionAckNoSign", "NonceReuseAcrossAttempts", "ResourceAlreadyApplied",
        "ResourceNotInFlight", "SignFailureConsumesAdmission", "StoreRecordsExactRow",
        "UncommittedPredecessorNotVisible", "WrongAttempt", "WrongOwner",
)
# A kind with predecessors also proves an unapplied predecessor is refused.
HOST_ACTION_PREDECESSOR_LEAVES = (
        "PredecessorNotApplied",
)
HOST_ACTION_REQUIRED = {
    f"TestM8HostActionAuthorization/mariadb/{kind}/{case}"
    for kind in ("data_directory", "unit_file", "service")
    for case in HOST_ACTION_LEAVES + (HOST_ACTION_PREDECESSOR_LEAVES if kind != "data_directory" else ())
} | {
    f"TestM8HostActionAdmissionSchema/mariadb/{case}"
    for case in (
        "ArtifactDirectoryRefused", "DowngradeGuard", "SchemaConstraints",
        "UnknownOperationNotFound",
    )
}
# Probe activation (migration 087), exact leaf names from a full SQLite run.
ACTIVATION_REQUIRED = {
    "TestM8InstallActivationAdmission/mariadb/probe_init/AdmitsAndGrantsVerifiedSignature",
    "TestM8InstallActivationAdmission/mariadb/probe_init/CallerCanceledAfterCommitNoGrant",
    "TestM8InstallActivationAdmission/mariadb/probe_init/CancelRequestedRefused",
    "TestM8InstallActivationAdmission/mariadb/probe_init/CanceledContextRefused",
    "TestM8InstallActivationAdmission/mariadb/probe_init/ClockRollbackStamp",
    "TestM8InstallActivationAdmission/mariadb/probe_init/ConcurrentAdmissionSingleGrant",
    "TestM8InstallActivationAdmission/mariadb/probe_init/CorruptGraphNoGrant",
    "TestM8InstallActivationAdmission/mariadb/probe_init/DifferentChallengeNoRearm",
    "TestM8InstallActivationAdmission/mariadb/probe_init/ExactReplayConflict",
    "TestM8InstallActivationAdmission/mariadb/probe_init/ExpiredDeadlineDBClock",
    "TestM8InstallActivationAdmission/mariadb/probe_init/IdentityMismatch",
    "TestM8InstallActivationAdmission/mariadb/probe_init/IndependentReaderSeesAdmissionBeforeSign",
    "TestM8InstallActivationAdmission/mariadb/probe_init/LostAdmissionAckNoSign",
    "TestM8InstallActivationAdmission/mariadb/probe_init/NonceReuseAcrossAttempts",
    "TestM8InstallActivationAdmission/mariadb/probe_init/SignFailureConsumesAdmission",
    "TestM8InstallActivationAdmission/mariadb/probe_init/StepAlreadyApplied",
    "TestM8InstallActivationAdmission/mariadb/probe_init/StepNotYetReserved",
    "TestM8InstallActivationAdmission/mariadb/probe_init/StoreRecordsExactRow",
    "TestM8InstallActivationAdmission/mariadb/probe_init/TerminalActivationRefused",
    "TestM8InstallActivationAdmission/mariadb/probe_init/UncommittedPredecessorNotVisible",
    "TestM8InstallActivationAdmission/mariadb/probe_init/WrongAttempt",
    "TestM8InstallActivationAdmission/mariadb/probe_init/WrongKind",
    "TestM8InstallActivationAdmission/mariadb/probe_init/WrongOwner",
    "TestM8InstallActivationAdmission/mariadb/service_start/AdmitsAndGrantsVerifiedSignature",
    "TestM8InstallActivationAdmission/mariadb/service_start/CallerCanceledAfterCommitNoGrant",
    "TestM8InstallActivationAdmission/mariadb/service_start/CancelRequestedRefused",
    "TestM8InstallActivationAdmission/mariadb/service_start/CanceledContextRefused",
    "TestM8InstallActivationAdmission/mariadb/service_start/ClockRollbackStamp",
    "TestM8InstallActivationAdmission/mariadb/service_start/ConcurrentAdmissionSingleGrant",
    "TestM8InstallActivationAdmission/mariadb/service_start/CorruptGraphNoGrant",
    "TestM8InstallActivationAdmission/mariadb/service_start/DifferentChallengeNoRearm",
    "TestM8InstallActivationAdmission/mariadb/service_start/ExactReplayConflict",
    "TestM8InstallActivationAdmission/mariadb/service_start/ExpiredDeadlineDBClock",
    "TestM8InstallActivationAdmission/mariadb/service_start/IdentityMismatch",
    "TestM8InstallActivationAdmission/mariadb/service_start/IndependentReaderSeesAdmissionBeforeSign",
    "TestM8InstallActivationAdmission/mariadb/service_start/LostAdmissionAckNoSign",
    "TestM8InstallActivationAdmission/mariadb/service_start/NonceReuseAcrossAttempts",
    "TestM8InstallActivationAdmission/mariadb/service_start/PredecessorNotApplied",
    "TestM8InstallActivationAdmission/mariadb/service_start/SignFailureConsumesAdmission",
    "TestM8InstallActivationAdmission/mariadb/service_start/StepAlreadyApplied",
    "TestM8InstallActivationAdmission/mariadb/service_start/StepNotYetReserved",
    "TestM8InstallActivationAdmission/mariadb/service_start/StoreRecordsExactRow",
    "TestM8InstallActivationAdmission/mariadb/service_start/TerminalActivationRefused",
    "TestM8InstallActivationAdmission/mariadb/service_start/UncommittedPredecessorNotVisible",
    "TestM8InstallActivationAdmission/mariadb/service_start/WrongAttempt",
    "TestM8InstallActivationAdmission/mariadb/service_start/WrongKind",
    "TestM8InstallActivationAdmission/mariadb/service_start/WrongOwner",
    "TestM8InstallActivationAdmissionSeparation/mariadb/ActivationStoreRefusesNonActivationIntents",
    "TestM8InstallActivationAdmissionSeparation/mariadb/InstallStoreRefusesActivationIntents",
    "TestM8InstallActivationAuthorizationLifecycle/mariadb",
    "TestM8InstallActivationClockAfterAuthorityLock/mariadb/Admit",
    "TestM8InstallActivationClockAfterAuthorityLock/mariadb/Begin",
    "TestM8InstallActivationClockAfterAuthorityLock/mariadb/Cancel",
    "TestM8InstallActivationClockAfterAuthorityLock/mariadb/Finish",
    "TestM8InstallActivationClockAfterAuthorityLock/mariadb/Observe",
    "TestM8InstallActivationClockAfterAuthorityLock/mariadb/Record",
    "TestM8InstallActivationClockAfterAuthorityLock/mariadb/Reserve",
    "TestM8InstallActivationSchema/mariadb/DowngradeGuard",
    "TestM8InstallActivationSchema/mariadb/SchemaConstraints",
    "TestM8InstallActivationStore/mariadb/AtomicCreateAndImmutableRetry",
    "TestM8InstallActivationStore/mariadb/CancelDuringLastStepEndsActive",
    "TestM8InstallActivationStore/mariadb/CancelQueuedCanceled",
    "TestM8InstallActivationStore/mariadb/CanceledContextRefused",
    "TestM8InstallActivationStore/mariadb/CancellationIntentVersusJoinedFinish",
    "TestM8InstallActivationStore/mariadb/ColdExpiryMakesInFlightUnknown",
    "TestM8InstallActivationStore/mariadb/CommittedPrerequisiteAndOneAttempt",
    "TestM8InstallActivationStore/mariadb/ConcurrentCreateBeginReserveSingleWinner",
    "TestM8InstallActivationStore/mariadb/ConflictRollsBack",
    "TestM8InstallActivationStore/mariadb/CorruptGraphRefusalBeforeReconcile",
    "TestM8InstallActivationStore/mariadb/CreateRequiresResourcesReadyInstall",
    "TestM8InstallActivationStore/mariadb/ExpiryReconciliationCommitsThroughRefusal",
    "TestM8InstallActivationStore/mariadb/FullLifecycleActive",
    "TestM8InstallActivationStore/mariadb/GlobalAttemptIdentity",
    "TestM8InstallActivationStore/mariadb/InstallExpiryRefusesCreateAndReconciles",
    "TestM8InstallActivationStore/mariadb/InstallLifecycleDoesNotBreakActivation",
    "TestM8InstallActivationStore/mariadb/OwnerInterruptionAndFailure",
    "TestM8InstallActivationStore/mariadb/OwnerStateExpiryFences",
    "TestM8InstallActivationStore/mariadb/ProbeInitFactsRequiredAndStored",
    "TestM8InstallActivationStore/mariadb/UTCAndClockRollback",
    "TestM8InstallActivationStore/mariadb/UnknownOutcomeInterrupts",
}
# Probe install cleanup (migration 088), exact leaf names from a full SQLite run.
CLEANUP_REQUIRED = {
    "TestM8InstallCleanup/mariadb/AbandonExpiredQueuedReturnsExpired",
    "TestM8InstallCleanup/mariadb/AbandonQueuedInterrupts",
    "TestM8InstallCleanup/mariadb/AbandonRefusesRunningWrongOwnerAndSettled",
    "TestM8InstallCleanup/mariadb/AdmitAttemptOfAnotherOperation",
    "TestM8InstallCleanup/mariadb/AdmitAuthorizationLifecycle",
    "TestM8InstallCleanup/mariadb/AdmitCallerCanceledAfterCommitNoGrant",
    "TestM8InstallCleanup/mariadb/AdmitCanceledContextRefused",
    "TestM8InstallCleanup/mariadb/AdmitClockRollbackStamp",
    "TestM8InstallCleanup/mariadb/AdmitConcurrentSingleGrant",
    "TestM8InstallCleanup/mariadb/AdmitDifferentChallengeNoRearm",
    "TestM8InstallCleanup/mariadb/AdmitExactReplayConflict",
    "TestM8InstallCleanup/mariadb/AdmitExpiredDeadlineDBClock",
    "TestM8InstallCleanup/mariadb/AdmitGrantsVerifiedSignature",
    "TestM8InstallCleanup/mariadb/AdmitIdentityMismatch",
    "TestM8InstallCleanup/mariadb/AdmitIndependentReaderSeesAdmissionBeforeSign",
    "TestM8InstallCleanup/mariadb/AdmitInvalidRequestRefused",
    "TestM8InstallCleanup/mariadb/AdmitLostAckNoSign",
    "TestM8InstallCleanup/mariadb/AdmitNonceReuseAcrossCleanups",
    "TestM8InstallCleanup/mariadb/AdmitOnlyRunningCleanup",
    "TestM8InstallCleanup/mariadb/AdmitSeparationFromOtherStores",
    "TestM8InstallCleanup/mariadb/AdmitSignFailureConsumesAdmission",
    "TestM8InstallCleanup/mariadb/AdmitStoreRecordsExactRow",
    "TestM8InstallCleanup/mariadb/AdmitUnknownOperationNotFound",
    "TestM8InstallCleanup/mariadb/AdmitWrongAttempt",
    "TestM8InstallCleanup/mariadb/AdmitWrongKind",
    "TestM8InstallCleanup/mariadb/AdmitWrongOwner",
    "TestM8InstallCleanup/mariadb/BeginAfterDeadlineReconciles",
    "TestM8InstallCleanup/mariadb/BeginRefusesWrongStateAndOwner",
    "TestM8InstallCleanup/mariadb/BeginReservesAttempt",
    "TestM8InstallCleanup/mariadb/ClockAfterAuthorityLock/Abandon",
    "TestM8InstallCleanup/mariadb/ClockAfterAuthorityLock/Admit",
    "TestM8InstallCleanup/mariadb/ClockAfterAuthorityLock/Begin",
    "TestM8InstallCleanup/mariadb/ClockAfterAuthorityLock/Create",
    "TestM8InstallCleanup/mariadb/ClockAfterAuthorityLock/Latest",
    "TestM8InstallCleanup/mariadb/ClockAfterAuthorityLock/Observe",
    "TestM8InstallCleanup/mariadb/ClockAfterAuthorityLock/Record",
    "TestM8InstallCleanup/mariadb/CorruptRowRefusedBeforeReconcile/Abandon",
    "TestM8InstallCleanup/mariadb/CorruptRowRefusedBeforeReconcile/Admit",
    "TestM8InstallCleanup/mariadb/CorruptRowRefusedBeforeReconcile/Begin",
    "TestM8InstallCleanup/mariadb/CorruptRowRefusedBeforeReconcile/Create",
    "TestM8InstallCleanup/mariadb/CorruptRowRefusedBeforeReconcile/Latest",
    "TestM8InstallCleanup/mariadb/CorruptRowRefusedBeforeReconcile/Observe",
    "TestM8InstallCleanup/mariadb/CorruptRowRefusedBeforeReconcile/Record",
    "TestM8InstallCleanup/mariadb/CreateActivationRefusedAfterCleanup",
    "TestM8InstallCleanup/mariadb/CreateActivationVersusCleanupSingleWinner",
    "TestM8InstallCleanup/mariadb/CreateAfterTerminalActivation",
    "TestM8InstallCleanup/mariadb/CreateAllowsNewCleanupAfterFailureOrInterruption",
    "TestM8InstallCleanup/mariadb/CreateChangedIdentityConflicts",
    "TestM8InstallCleanup/mariadb/CreateCommitsAtMostOneWinner",
    "TestM8InstallCleanup/mariadb/CreateExactRetryReturnsStored",
    "TestM8InstallCleanup/mariadb/CreateInstallIdentityMismatchConflicts",
    "TestM8InstallCleanup/mariadb/CreateMissingInstallNotFound",
    "TestM8InstallCleanup/mariadb/CreateQueuedOverEachEligibleInstall",
    "TestM8InstallCleanup/mariadb/CreateReconcilesExpiredActivation",
    "TestM8InstallCleanup/mariadb/CreateReconcilesExpiredCleanup",
    "TestM8InstallCleanup/mariadb/CreateReconcilesExpiredInstall",
    "TestM8InstallCleanup/mariadb/CreateRefusesAfterCleaned",
    "TestM8InstallCleanup/mariadb/CreateRefusesIneligibleInstallStates",
    "TestM8InstallCleanup/mariadb/CreateRefusesNonterminalActivation",
    "TestM8InstallCleanup/mariadb/CreateRefusesNonterminalCleanup",
    "TestM8InstallCleanup/mariadb/CreateRejectsInvalidRequest",
    "TestM8InstallCleanup/mariadb/DowngradeGuard",
    "TestM8InstallCleanup/mariadb/LatestNotFoundWithoutCleanup",
    "TestM8InstallCleanup/mariadb/LatestOrderingSurvivesClockRollback",
    "TestM8InstallCleanup/mariadb/LatestReturnsNewestAndReconciles",
    "TestM8InstallCleanup/mariadb/LatestTieBreaksByCleanupID",
    "TestM8InstallCleanup/mariadb/NoSecretColumns",
    "TestM8InstallCleanup/mariadb/ObserveReconcilesExpiryAndKeepsTerminal",
    "TestM8InstallCleanup/mariadb/ObserveUnknownAndInvalidIDs",
    "TestM8InstallCleanup/mariadb/RecordAppliedCleans",
    "TestM8InstallCleanup/mariadb/RecordNotStartedFails",
    "TestM8InstallCleanup/mariadb/RecordPastDeadlineReconcilesToExpired",
    "TestM8InstallCleanup/mariadb/RecordUnknownInterrupts",
    "TestM8InstallCleanup/mariadb/RecordWrongOwnerAttemptStateConflicts",
    "TestM8InstallCleanup/mariadb/RefusedCreateKeepsInstallExpiryReconciliation",
    "TestM8InstallCleanup/mariadb/SchemaConstraints",
    "TestM8InstallCleanup/mariadb/UTCAndClockRollback",
}
# Docker install host actions (migration 089), exact leaf names from a full SQLite run.
DOCKER_KIND_LEAVES = (
    "AdmitsAndGrantsVerifiedSignature", "DifferentChallengeNoRearm", "ExactReplayConflict",
    "ResourceNotInFlight", "StoreRecordsExactRow", "WrongAttempt",
)
# A Docker kind with predecessors also proves an unapplied predecessor is refused.
DOCKER_PREDECESSOR_LEAVES = (
    "PredecessorNotApplied",
)
DOCKER_REQUIRED = {
    f"TestM8DockerHostActions/mariadb/{kind}/{case}"
    for kind in ("image_cache", "data_directory", "container")
    for case in DOCKER_KIND_LEAVES + (DOCKER_PREDECESSOR_LEAVES if kind != "image_cache" else ())
} | {
    f"TestM8DockerHostActions/mariadb/{case}"
    for case in (
        "ActivationCreateAndSteps", "ActivationStepAdmissions", "CleanupCreateAndAdmit",
        "CleanupOverPartialInstall", "DockerKindsRefusedForSystemdInstall", "DowngradeGuard",
        "ImageCachePayloadBindsMarker", "ModeBoundMarkersStoredSeparately", "SchemaAcceptsDockerKinds",
        "SchemaKeepsConstraints", "SystemdKindsRefusedForDockerInstall", "UpgradePreservesAdmissions",
    )
}
STAGE_AUTHORIZATION_SQLITE_REQUIRED = {
    name.replace("/mariadb", "/sqlite", 1)
    for name in (STAGE_AUTHORIZATION_REQUIRED | HOST_ACTION_REQUIRED | ACTIVATION_REQUIRED |
                 CLEANUP_REQUIRED | DOCKER_REQUIRED)
}
STAGE_AUTHORIZATION_RUN = (
    "^TestProbeInstall(Journal|Identity|Graph|States)|^TestInstallRunner|"
    "^TestM8Install(Journal|Runner)|^TestM8BinaryStageAuthorization$|"
    "^TestProbeBinaryStage(Admission|Grant|Authorization)|^TestEd25519ProbeStageGrantSigner|"
    "^TestM8HostAction(Authorization|AdmissionSchema)$|^TestProbeHostAction|^TestM8InstallActivation|"
    "^TestM8InstallCleanup|^TestM8DockerHostActions$"
)
REQUIRED |= (INSTALL_JOURNAL_REQUIRED | INSTALL_RUNNER_REQUIRED | STAGE_AUTHORIZATION_REQUIRED |
             HOST_ACTION_REQUIRED | ACTIVATION_REQUIRED | CLEANUP_REQUIRED | DOCKER_REQUIRED)
STAGE_OWNER_LABEL = "io.uptime-phoenix.stage-authorization-run"


class StageAuthorizationEvents:
    """Validate complete ordered lifecycles in the new bounded scope."""

    repository = "github.com/fiztoz/uptime-phoenix/internal/adapters/repository"
    packages = {
        repository,
        "github.com/fiztoz/uptime-phoenix/internal/core/domain",
        "github.com/fiztoz/uptime-phoenix/internal/core/services",
        "github.com/fiztoz/uptime-phoenix/internal/adapters/provisioning",
    }

    def __init__(self, required, *, packages=None, include_sqlite=True):
        # Main always supplies the fixed scope. Narrow internal use is solely
        # for the separately reported, fixed-name semantic mutation controls.
        self.required = required | (STAGE_AUTHORIZATION_SQLITE_REQUIRED if include_sqlite else set())
        self.packages = self.packages if packages is None else packages
        # Frozen repository cases use real root and engine t.Run calls. Keep
        # those mandatory even though deeper name segments may be literals.
        self.required_parents = {"/".join(name.split("/")[:depth])
                                 for name in self.required for depth in (1, 2)}
        self.started = set()
        self.completed = set()
        self.states = {}
        self.errors = []

    def refuse(self, reason):
        if len(self.errors) < 20:
            self.errors.append(reason)

    def observe(self, event):
        package, action, name = event["Package"], event["Action"], event.get("Test", "")
        if package not in self.packages:
            self.refuse("unexpected package")
            return
        if action == "start" and not name:
            if package in self.started:
                self.refuse("duplicate package start")
            self.started.add(package)
            return
        if package not in self.started or package in self.completed:
            self.refuse("event outside live package")
            return
        if action == "output":
            output = event.get("Output")
            if not isinstance(output, str) or any(marker in output for marker in (
                    "panic:", "fatal error:", "WARNING: DATA RACE", "test timed out")):
                self.refuse("abnormal output")
            return
        if not name:
            if action != "pass" or any(p == package and state != "pass" for (p, _), state in self.states.items()):
                self.refuse("abnormal or incomplete package completion")
            if not any(p == package for p, _ in self.states):
                self.refuse("package selected zero named tests")
            self.completed.add(package)
            return
        item = (package, name)
        if action == "run":
            if item in self.states:
                self.refuse("duplicate test run")
            if "/" in name:
                # A slash can occur inside a single t.Run argument (e.g. I/O).
                # Only emitted ancestors have lifecycles; textual prefixes do
                # not invent parent run/pass events. Never bypass the nearest
                # emitted ancestor when it has already completed or paused.
                parts = name.split("/")
                ancestors = ("/".join(parts[:depth]) for depth in range(len(parts)-1, 0, -1))
                parent = next((candidate for candidate in ancestors
                               if (package, candidate) in self.states), None)
                if parent is None or self.states[(package, parent)] != "run":
                    self.refuse("test without live parent")
            self.states[item] = "run"
        elif action == "pause":
            if self.states.get(item) != "run":
                self.refuse("pause without run")
            self.states[item] = "pause"
        elif action == "cont":
            if self.states.get(item) != "pause":
                self.refuse("continue without pause")
            self.states[item] = "run"
        elif action in ("pass", "fail", "skip"):
            if self.states.get(item) != "run":
                self.refuse("terminal test without live run")
            if any(p == package and child.startswith(name + "/") and state in ("run", "pause")
                   for (p, child), state in self.states.items()):
                self.refuse("parent completed before children")
            if action != "pass":
                self.refuse("failed or skipped named test")
            self.states[item] = action
        else:
            self.refuse("unknown event action")

    def finish(self):
        if self.started != self.packages or self.completed != self.packages:
            self.refuse("missing package lifecycle")
        if any(state != "pass" for state in self.states.values()):
            self.refuse("incomplete or unsuccessful named lifecycle")
        if any(self.states.get((self.repository, name)) != "pass" for name in self.required_parents):
            self.refuse("missing required engine parent lifecycle")
        missing = sorted(name for name in self.required
                         if self.states.get((self.repository, name)) != "pass")
        if missing:
            self.refuse("required leaf lacks repository run and pass")
        return self.errors, missing


def unique_event_object(pairs):
    """Reject duplicate JSON event fields."""
    result = {}
    for name, value in pairs:
        if name in result:
            raise ValueError("duplicate event field")
        result[name] = value
    return result


def docker(*args, env=None):
    result = subprocess.run(["docker", *args], env=env, text=True, capture_output=True, timeout=90, check=False)
    if result.returncode:
        raise RuntimeError(f"docker {args[0]} failed (exit {result.returncode})")
    return result.stdout.strip()


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--scope", choices=("full", "m8-install-journal", "m8-install-runner", "m8-stage-authorization"), default="full",
                        help="full backend or bounded M8 journal/coordinator acceptance (not installation)")
    parser.add_argument("--mariadb-image", choices=(DEFAULT_IMAGE, "mariadb:12.3", "mariadb@sha256:6422478cb8e159f080fb1d8ccf65101e26fe51385787fde7d16c3b165a331f15"),
                        default=DEFAULT_IMAGE, help="cached disposable DB image, never a live instance")
    parser.add_argument("--go-json", type=Path,
                        help="save complete Go JSON events to a NEW private file for scenario evaluation")
    args = parser.parse_args()
    required = {
        "full": REQUIRED,
        "m8-install-journal": INSTALL_JOURNAL_REQUIRED,
        "m8-install-runner": INSTALL_JOURNAL_REQUIRED | INSTALL_RUNNER_REQUIRED,
        "m8-stage-authorization": (INSTALL_JOURNAL_REQUIRED | INSTALL_RUNNER_REQUIRED |
                                   STAGE_AUTHORIZATION_REQUIRED | HOST_ACTION_REQUIRED | ACTIVATION_REQUIRED |
                                   CLEANUP_REQUIRED | DOCKER_REQUIRED),
    }[args.scope]
    strict_events = StageAuthorizationEvents(required) if args.scope == "m8-stage-authorization" else None
    minimum_engine_passes = 300 if args.scope == "full" else len(required)
    allowed_skips = SKIPS_ALLOWED if args.scope == "full" else set()
    event_log = None
    if args.go_json:
        # Exclusive creation preserves earlier evidence; raw migration logs may
        # contain connection details and must never be world-readable.
        descriptor = os.open(args.go_json, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
        event_log = os.fdopen(descriptor, "w")
    host = os.environ.get("DOCKER_HOST") or docker(
        "context", "inspect", "--format", "{{.Endpoints.docker.Host}}"
    )
    if not host.startswith("unix://"):
        raise RuntimeError("requires a local Unix Docker socket; refuses remote Docker")
    docker("image", "inspect", args.mariadb_image)  # Do not pull an image on demand.
    run_id = uuid.uuid4().hex
    name = "phoenix-m6-matrix-" + run_id[:10]
    summary = None
    container_id = ""
    root_password = secrets.token_urlsafe(32)
    db_password = secrets.token_urlsafe(32)
    try:
        container_id = docker("run", "-d", "--pull=never", "--name", name,
               "--label", f"{STAGE_OWNER_LABEL}={run_id}", "--memory", "1g", "--cpus", "2",
               "-p", "127.0.0.1::3306", "-e", "MARIADB_ROOT_PASSWORD",
               "-e", "MARIADB_DATABASE=phoenix_ci", "-e", "MARIADB_USER=phoenix",
               "-e", "MARIADB_PASSWORD", args.mariadb_image,
               env={**os.environ, "MARIADB_ROOT_PASSWORD": root_password,
                    "MARIADB_PASSWORD": db_password})
        port = int(docker("port", name, "3306/tcp").split(":")[-1])
        if not 1024 < port <= 65535:
            raise RuntimeError("Docker did not bind a random localhost test port")
        for _ in range(90):
            ready = subprocess.run(
                ["docker", "exec", "-e", "MYSQL_PWD", name, "mariadb", "-uphoenix",
                 "-N", "-e", "SELECT 1", "phoenix_ci"],
                env={**os.environ, "MYSQL_PWD": db_password},
                stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, check=False
            )
            if ready.returncode == 0:
                break
            time.sleep(1)
        else:
            raise RuntimeError("disposable database did not become ready")
        # Migration failure/restart tests need their own schemas on this owned
        # disposable server. Schema access for the ordinary test principal remains
        # scoped to phoenix_ci plus this test-only schema-name prefix.
        # Exact Delete diagnostics observe the held InnoDB transaction/lock
        # dependency. PROCESS permits this metadata read only on the freshly
        # created disposable server; it is not an application deployment grant.
        if args.scope == "full":
            docker("exec", "-e", "MYSQL_PWD", name, "mariadb", "-uroot", "-e",
               "GRANT PROCESS ON *.* TO 'phoenix'@'%'",
               env={**os.environ, "MYSQL_PWD": root_password})
        if args.scope == "full":
            docker("exec", "-e", "MYSQL_PWD", name, "mariadb", "-uroot", "-e",
               "GRANT ALL PRIVILEGES ON `phoenix_migration_%`.* TO 'phoenix'@'%'",
               env={**os.environ, "MYSQL_PWD": root_password})
        # Do not pass caller DB/provider credentials or integration-test toggles
        # into a disposable acceptance run. Only toolchain/cache paths survive.
        safe = {"PATH", "HOME", "TMPDIR", "GOPATH", "GOCACHE", "GOMODCACHE",
                "GOROOT", "LANG", "LC_ALL", "TZ", "XDG_CACHE_HOME"}
        env = {key: value for key, value in os.environ.items() if key in safe}
        # Execute the already installed exact toolchain, without the Go shim's
        # checksum-db bootstrap (which would fail with GOSUMDB=off).
        gopath = Path(env.get("GOPATH", str(Path.home() / "go")).split(os.pathsep)[0])
        toolchains = list((gopath / "pkg" / "mod" / "golang.org").glob(
            "toolchain@v0.0.1-go1.27.5.*/bin/go"
        ))
        if len(toolchains) != 1:
            raise RuntimeError("cached Go 1.27.5 toolchain required; refusing download")
        env.pop("GOROOT", None)
        env["PATH"] = str(toolchains[0].parent) + os.pathsep + env.get("PATH", "")
        env.update(GOENV="off", GOTOOLCHAIN="local", GOPROXY="off", GOSUMDB="off", GOWORK="off",
                   TEST_MARIADB_DSN=f"phoenix:{db_password}@tcp(127.0.0.1:{port})/phoenix_ci?parseTime=true&loc=UTC&multiStatements=true")
        started = time.monotonic()
        cmd = [str(toolchains[0]), "test", "-race", "-count=1", "-json", "-timeout", "3600s",
               "-p", "4", "./..."]
        if args.scope == "m8-install-journal":
            cmd = [str(toolchains[0]), "test", "-race", "-count=1", "-json", "-timeout", "300s",
                   "-p", "4", "./internal/core/domain", "./internal/core/services",
                   "./internal/adapters/repository", "-run",
                   "^TestProbeInstall(Journal|Identity|Graph|States)|^TestM8InstallJournal"]
        if args.scope == "m8-install-runner":
            cmd = [str(toolchains[0]), "test", "-race", "-count=1", "-json", "-timeout", "300s",
                   "-p", "4", "./internal/core/domain", "./internal/core/services",
                   "./internal/adapters/repository", "-run",
                   "^TestProbeInstall(Journal|Identity|Graph|States)|^TestInstallRunner|^TestM8Install(Journal|Runner)"]
        if args.scope == "m8-stage-authorization":
            # The repository package runs every SQLite and MariaDB lifecycle leaf of the
            # journal, host-action, activation and cleanup stores under -race; each
            # SQLite fixture applies every migration, so it needs far more than the
            # 300s the smaller scopes use.
            cmd = [str(toolchains[0]), "test", "-race", "-count=1", "-json", "-timeout", "1800s",
                   "-p", "4", "./internal/core/domain", "./internal/core/services",
                   "./internal/adapters/repository", "./internal/adapters/provisioning", "-run",
                   STAGE_AUTHORIZATION_RUN]
        results = collections.Counter()
        mariadb = collections.Counter()
        packages = set()
        passed = set()
        failed = []
        skipped = []
        malformed = 0
        with subprocess.Popen(cmd, cwd=ROOT, env=env, text=True, stdout=subprocess.PIPE,
                              stderr=subprocess.DEVNULL) as proc:
            for line in proc.stdout:
                if event_log:
                    event_log.write(line)
                try:
                    event = json.loads(line, object_pairs_hook=unique_event_object)
                except ValueError:
                    malformed += 1
                    continue
                if (not isinstance(event, dict) or not isinstance(event.get("Action"), str)
                        or not isinstance(event.get("Package"), str)
                        or not isinstance(event.get("Test", ""), str)):
                    malformed += 1
                    continue
                if strict_events:
                    if not line.endswith("\n"):
                        strict_events.refuse("unterminated event line")
                    strict_events.observe(event)
                action = event.get("Action")
                test = event.get("Test", "")
                if test and action in ("pass", "fail", "skip"):
                    results[action] += 1
                    if "/mariadb" in test:
                        mariadb[action] += 1
                    if action == "pass":
                        passed.add(test)
                    if action == "fail":
                        failed.append(test)
                    if action == "skip":
                        skipped.append(test)
                if not test and action == "pass":
                    packages.add(event.get("Package", ""))
            code = proc.wait()
        lifecycle_errors, missing_lifecycles = strict_events.finish() if strict_events else ([], [])
        summary = {
            "scope": args.scope,
            "result": "passed" if code == 0 else "failed", "go_exit": code,
            "elapsed_seconds": round(time.monotonic() - started, 1),
            "passed_packages": len(packages), "named_passes": results["pass"],
            "named_failures": results["fail"], "named_skips": results["skip"],
            "mariadb_named_passes": mariadb["pass"],
            "mariadb_named_skips": mariadb["skip"],
            "skipped_tests": sorted(skipped), "failed_tests": sorted(failed)[:12],
            "missing_required": sorted(required - passed),
            "unrecognized_skips": sorted(set(skipped) - allowed_skips),
            "malformed_json_lines": malformed,
            "lifecycle_errors": lifecycle_errors,
            "missing_required_lifecycles": missing_lifecycles,
            "database": f"fresh disposable {args.mariadb_image} on random localhost port",
            "full_section_13_matrix": False,
        }
        if (code or failed or malformed or lifecycle_errors or missing_lifecycles
                or mariadb["pass"] < minimum_engine_passes or mariadb["skip"]
                or required - passed or set(skipped) - allowed_skips):
            summary["result"] = "failed"
    finally:
        if event_log:
            event_log.close()
        if args.scope == "m8-stage-authorization":
            # Inspect only public identity fields, never the generated credentials.
            identity = subprocess.run(
                ["docker", "container", "inspect", "--format",
                 '{{.Id}} {{index .Config.Labels "' + STAGE_OWNER_LABEL + '"}}', name],
                text=True, capture_output=True, check=False)
            if identity.returncode == 0:
                fields = identity.stdout.strip().split()
                if (len(fields) != 2 or len(fields[0]) != 64
                        or any(c not in "0123456789abcdef" for c in fields[0])
                        or fields[1] != run_id or (container_id and fields[0] != container_id)):
                    raise RuntimeError("disposable identity mismatch; refusing removal")
                docker("rm", "-f", "-v", fields[0])
            elif container_id:
                raise RuntimeError("owned disposable cleanup could not verify identity")
        else:
            exists = subprocess.run(["docker", "container", "inspect", name],
                                    stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
                                    check=False)
            if exists.returncode == 0:
                docker("rm", "-f", "-v", name)
    if summary is not None:
        print(json.dumps(summary, indent=2))
        if summary["result"] != "passed":
            raise SystemExit(1)


if __name__ == "__main__":
    main()

