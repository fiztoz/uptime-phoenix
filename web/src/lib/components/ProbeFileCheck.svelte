<script lang="ts">
  import { onDestroy } from "svelte";
  import {
    probesApi,
    compareProbeVersions,
    errorCode,
    probeUpgradeIsInFlight,
    probeUpgradeIsSettled,
    type ProbeFileReport,
    type ProbeUpgradeReceipt,
  } from "#lib/api/probes.js";
  import * as m from "#lib/paraglide/messages.js";

  let {
    kind,
    id,
    enrolled = true,
    onupgraded,
  }: {
    kind: "probe" | "install";
    id: string;
    /** Only an actively enrolled probe may be restarted into a staged runtime. */
    enrolled?: boolean;
    onupgraded?: () => void;
  } = $props();
  let open = $state(false),
    key = $state(""),
    busy = $state(false),
    error = $state("");
  let result = $state<ProbeFileReport | null>(null);
  let controller: AbortController | undefined;

  // Manual upgrade state. `upgradeId` is generated once per attempt and kept
  // across a network failure so a retry observes the committed operation
  // instead of restarting the probe twice. Nothing here re-submits on its own:
  // polling only calls the read-only observe route.
  const upgradePollIntervalMs = 3_000;
  const upgradePollMaxAttempts = 20;
  let upgradeKey = $state("");
  let upgradeConfirmed = $state(false);
  let upgradeBusy = $state(false);
  let upgradeError = $state("");
  let upgradeId = $state("");
  let resumeId = $state("");
  let upgrade = $state<ProbeUpgradeReceipt | null>(null);
  let upgradePollAttempts = 0;
  let upgradePollStalled = $state(false);
  let upgradeTimer: ReturnType<typeof setTimeout> | undefined;
  let upgradeController: AbortController | undefined;

  const filesVerified = $derived(
    result !== null &&
      result.helper === "verified" &&
      result.runtime === "verified" &&
      result.marker === "verified" &&
      result.unit === "verified",
  );
  const archMatch = $derived(
    result !== null && result.staged_architecture === result.architecture,
  );
  const versionNewer = $derived(
    result !== null &&
      compareProbeVersions(result.staged_version, result.install_version) > 0,
  );
  const eligible = $derived(filesVerified && archMatch && versionNewer);
  const upgradeSettled = $derived(
    upgrade !== null && probeUpgradeIsSettled(upgrade.status),
  );
  // A verified, in-flight or unobservable operation stays exclusive: the host
  // may already have changed, so re-check the files before another restart.
  const upgradeLocked = $derived(
    upgrade !== null &&
      (probeUpgradeIsInFlight(upgrade.status) ||
        upgrade.status === "verified" ||
        upgrade.status === "unknown"),
  );
  const upgradeReady = $derived(
    eligible && !upgradeLocked && upgradeConfirmed && upgradeKey.length > 0,
  );

  function stopUpgradePolling() {
    if (upgradeTimer) clearTimeout(upgradeTimer);
    upgradeTimer = undefined;
  }
  function resetUpgrade() {
    stopUpgradePolling();
    upgradeController?.abort();
    upgradeController = undefined;
    upgradeKey = "";
    upgradeConfirmed = false;
    upgradeBusy = false;
    upgradeError = "";
    upgradeId = "";
    upgrade = null;
    upgradePollAttempts = 0;
    upgradePollStalled = false;
  }
  function reset() {
    controller?.abort();
    controller = undefined;
    key = "";
    busy = false;
    error = "";
    result = null;
    resumeId = "";
    resetUpgrade();
  }
  onDestroy(reset);

  async function check(e: SubmitEvent) {
    e.preventDefault();
    if (busy || upgradeBusy || !key) return;
    const request = new AbortController();
    controller = request;
    busy = true;
    result = null;
    error = "";
    resetUpgrade();
    try {
      const pending = probesApi.checkFiles(kind, id, key, request.signal);
      key = "";
      const report = await pending;
      if (!request.signal.aborted) result = report;
    } catch (e) {
      if (!request.signal.aborted)
        error = ["not_managed", "unsupported_install"].includes(
          errorCode(e) ?? "",
        )
          ? m.probes_files_unsupported()
          : m.probes_files_failed();
    } finally {
      if (!request.signal.aborted) busy = false;
    }
  }

  function upgradeErrorMessage(e: unknown): string {
    switch (errorCode(e) ?? "") {
      case "invalid_upgrade":
        return m.probes_upgrade_invalid();
      case "upgrade_not_found":
        return m.probes_upgrade_not_found();
      case "upgrade_conflict":
        return m.probes_upgrade_conflict();
      case "upgrades_busy":
        return m.probes_upgrade_busy_hub();
      case "upgrades_closed":
      case "upgrade_unavailable":
        return m.probes_upgrade_unavailable();
      default:
        // No typed code: the request never produced a receipt. The upgrade id
        // is preserved, so refreshing shows what really happened.
        return m.probes_upgrade_network();
    }
  }

  function applyReceipt(receipt: ProbeUpgradeReceipt) {
    upgrade = receipt;
    if (probeUpgradeIsSettled(receipt.status)) {
      stopUpgradePolling();
      upgradeBusy = false;
      upgradePollStalled = false;
      upgradeKey = "";
      upgradeConfirmed = false;
      if (receipt.status === "verified") onupgraded?.();
      return;
    }
    if (probeUpgradeIsInFlight(receipt.status)) scheduleUpgradePoll();
  }

  function scheduleUpgradePoll() {
    if (upgradeTimer || !upgradeId) return;
    if (upgradePollAttempts >= upgradePollMaxAttempts) {
      upgradePollStalled = true;
      return;
    }
    upgradeTimer = setTimeout(() => {
      upgradeTimer = undefined;
      void observeUpgrade();
    }, upgradePollIntervalMs);
  }

  async function observeUpgrade() {
    if (!upgradeId) return;
    stopUpgradePolling();
    upgradeController?.abort();
    const request = new AbortController();
    upgradeController = request;
    upgradePollAttempts += 1;
    upgradePollStalled = false;
    try {
      const receipt = await probesApi.upgradeStatus(
        id,
        upgradeId,
        request.signal,
      );
      if (!request.signal.aborted) {
        upgradeError = "";
        applyReceipt(receipt);
      }
    } catch (e) {
      if (request.signal.aborted) return;
      upgradeError = upgradeErrorMessage(e);
      // A failed read is not a failed upgrade: keep observing while the stored
      // state may still be in flight.
      if (upgrade === null || probeUpgradeIsInFlight(upgrade.status))
        scheduleUpgradePoll();
    }
  }

  function refreshUpgrade() {
    upgradePollAttempts = 0;
    upgradePollStalled = false;
    upgradeError = "";
    void observeUpgrade();
  }

  async function startUpgrade(e: SubmitEvent) {
    e.preventDefault();
    if (upgradeBusy || !upgradeReady || !result) return;
    if (!upgradeId) upgradeId = crypto.randomUUID();
    const request = new AbortController();
    upgradeController?.abort();
    upgradeController = request;
    const target = result.staged_version;
    upgradeBusy = true;
    upgradeError = "";
    upgradePollAttempts = 0;
    upgradePollStalled = false;
    try {
      const pending = probesApi.upgrade(
        id,
        {
          upgrade_id: upgradeId,
          private_key: upgradeKey,
          target_version: target,
        },
        request.signal,
      );
      upgradeKey = "";
      const receipt = await pending;
      if (!request.signal.aborted) applyReceipt(receipt);
    } catch (e) {
      // Never redispatch automatically: the same upgrade id stays on screen so
      // the operator can observe it, or re-submit it deliberately.
      if (!request.signal.aborted) upgradeError = upgradeErrorMessage(e);
    } finally {
      if (!request.signal.aborted) upgradeBusy = false;
    }
  }

  function upgradeErrorText(receipt: ProbeUpgradeReceipt): string {
    return receipt.error?.message ?? receipt.error?.code ?? "";
  }
  function upgradeStatusText(receipt: ProbeUpgradeReceipt): string {
    switch (receipt.status) {
      case "verified":
        return m.probes_upgrade_verified({ target: receipt.target_version });
      case "rolled_back":
        return m.probes_upgrade_rolled_back({
          previous: receipt.previous_version,
          target: receipt.target_version,
        });
      case "unknown":
        return m.probes_upgrade_unknown();
      case "not_started":
        return m.probes_upgrade_not_started();
      default:
        if (probeUpgradeIsInFlight(receipt.status))
          return m.probes_upgrade_in_flight();
        return m.probes_upgrade_other({ status: receipt.status });
    }
  }
  function upgradeTone(status: string): string {
    if (status === "verified")
      return "border-success/25 bg-success/10 text-success";
    if (status === "rolled_back" || status === "unknown")
      return "border-warning/25 bg-warning/10";
    if (status === "not_started") return "border-border bg-muted";
    if (probeUpgradeIsInFlight(status)) return "border-border bg-muted";
    return "border-danger/25 bg-danger/10";
  }
</script>

<section class="space-y-3 rounded-lg border border-border p-4 text-sm">
  <button
    type="button"
    class="rounded-lg border border-border px-3 py-2 hover:bg-accent"
    aria-expanded={open}
    onclick={() => {
      reset();
      open = !open;
    }}
  >
    {m.probes_files_title()}
  </button>
  {#if open}
    <p class="text-muted-foreground">{m.probes_files_help()}</p>
    <form class="space-y-2" onsubmit={check}>
      <label class="block space-y-1">
        {m.probes_bootstrap_private_key()}
        <textarea
          class="block w-full rounded-lg border border-border bg-surface p-2 font-mono"
          rows="3"
          bind:value={key}
          spellcheck="false"
          autocomplete="off"
          required
          disabled={busy}></textarea>
      </label>
      <button
        class="rounded-lg border border-border px-3 py-2 hover:bg-accent disabled:opacity-60"
        type="submit"
        disabled={busy || !key}
      >
        {m.probes_files_run()}
      </button>
    </form>
    {#if busy}<p role="status">{m.probes_files_busy()}</p>{/if}
    {#if error}<p role="alert">{error}</p>{/if}
    {#if kind === "probe" && enrolled && !result}
      <form
        class="flex flex-wrap items-end gap-2"
        onsubmit={(e) => {
          e.preventDefault();
          resetUpgrade();
          upgradeId = resumeId.trim();
          refreshUpgrade();
        }}
      >
        <label class="grid gap-1">
          {m.probes_upgrade_resume_id()}
          <input
            required
            bind:value={resumeId}
            pattern="[a-f0-9-]{36}"
            class="rounded-lg border border-border bg-surface px-3 py-2 font-mono"
          />
        </label>
        <button type="submit" class="rounded-lg border border-border px-3 py-2">
          {m.probes_upgrade_refresh()}
        </button>
      </form>
      {#if upgradeError}<p role="alert">{upgradeError}</p>{/if}
      {#if upgrade}<p role="status">
          {upgradeStatusText(upgrade)} · {upgrade.status}
        </p>{/if}
    {/if}
    {#if result}
      <p>
        {m.probes_files_versions({
          install: result.install_version,
          arch: result.architecture,
          target: result.staged_version,
          stagedArch: result.staged_architecture,
        })}
      </p>
      <dl class="grid grid-cols-[auto_1fr] gap-x-4 gap-y-1">
        {#each [[m.probes_files_helper(), result.helper], [m.probes_files_runtime(), result.runtime], [m.probes_files_marker(), result.marker], [m.probes_files_unit(), result.unit]] as [label, state] (label)}
          <dt>{label}</dt>
          <dd>
            {state === "verified"
              ? m.probes_files_verified()
              : state === "missing"
                ? m.probes_files_missing()
                : m.probes_files_mismatch()}
          </dd>
        {/each}
      </dl>
      {#if kind === "probe" && enrolled}
        <div class="space-y-3 border-t border-border pt-3">
          <h3 class="font-semibold">{m.probes_upgrade_title()}</h3>
          <p class="text-muted-foreground">{m.probes_upgrade_help()}</p>
          {#if !eligible}
            <p
              role="status"
              class="rounded-lg border border-warning/25 bg-warning/10 p-3"
            >
              {#if !filesVerified}
                {m.probes_upgrade_blocked_files()}
              {:else if !archMatch}
                {m.probes_upgrade_blocked_arch({
                  stagedArch: result.staged_architecture,
                  arch: result.architecture,
                })}
              {:else}
                {m.probes_upgrade_blocked_version({
                  target: result.staged_version,
                  install: result.install_version,
                })}
              {/if}
            </p>
          {/if}
          {#if eligible}
            <p>
              {m.probes_upgrade_ready({
                target: result.staged_version,
                arch: result.architecture,
                install: result.install_version,
              })}
            </p>
            {#if upgradeLocked}
              <p
                role="status"
                class="rounded-lg border border-border bg-muted p-3"
              >
                {m.probes_upgrade_locked({ status: upgrade?.status ?? "" })}
              </p>
            {:else}
              <form class="space-y-2" onsubmit={startUpgrade}>
                <label class="flex items-start gap-2">
                  <input
                    type="checkbox"
                    bind:checked={upgradeConfirmed}
                    disabled={upgradeBusy}
                  />
                  <span>
                    {m.probes_upgrade_confirm({
                      target: result.staged_version,
                    })}
                  </span>
                </label>
                <label class="block space-y-1">
                  {m.probes_upgrade_key()}
                  <textarea
                    class="block w-full rounded-lg border border-border bg-surface p-2 font-mono"
                    rows="3"
                    bind:value={upgradeKey}
                    spellcheck="false"
                    autocomplete="off"
                    required
                    disabled={upgradeBusy}></textarea>
                </label>
                <button
                  class="rounded-lg border border-border px-3 py-2 hover:bg-accent disabled:opacity-60"
                  type="submit"
                  disabled={upgradeBusy || !upgradeReady}
                >
                  {m.probes_upgrade_submit({ target: result.staged_version })}
                </button>
              </form>
            {/if}
          {/if}
          {#if upgradeBusy}<p role="status">{m.probes_upgrade_busy()}</p>{/if}
          {#if upgradeId}
            <p class="break-all font-mono text-xs text-muted-foreground">
              {m.probes_upgrade_id({ id: upgradeId })}
            </p>
          {/if}
          {#if upgradeError}<p role="alert">{upgradeError}</p>{/if}
          {#if upgrade}
            <div
              role="status"
              class="space-y-2 rounded-lg border p-3 {upgradeTone(
                upgrade.status,
              )}"
            >
              <p>
                {m.probes_upgrade_receipt({
                  previous: upgrade.previous_version,
                  target: upgrade.target_version,
                })}
              </p>
              <p>{upgradeStatusText(upgrade)}</p>
              <p class="font-mono text-xs">
                {m.probes_upgrade_status({ status: upgrade.status })}
              </p>
              {#if upgradeErrorText(upgrade)}
                <p class="text-xs">
                  {m.probes_upgrade_error({
                    message: upgradeErrorText(upgrade),
                  })}
                </p>
              {/if}
            </div>
          {/if}
          {#if upgradeId && !upgradeSettled}
            <div class="flex flex-wrap items-center gap-3">
              <button
                class="rounded-lg border border-border px-3 py-2 hover:bg-accent disabled:opacity-60"
                type="button"
                onclick={refreshUpgrade}
                disabled={upgradeBusy}
              >
                {m.probes_upgrade_refresh()}
              </button>
              {#if upgradePollStalled}
                <p class="text-xs text-muted-foreground">
                  {m.probes_upgrade_poll_stalled()}
                </p>
              {/if}
            </div>
          {/if}
        </div>
      {/if}
    {/if}
  {/if}
</section>
