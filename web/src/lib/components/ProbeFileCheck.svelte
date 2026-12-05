<script lang="ts">
  import { onDestroy } from "svelte";
  import {
    probesApi,
    errorCode,
    type ProbeFileReport,
  } from "#lib/api/probes.js";
  import * as m from "#lib/paraglide/messages.js";

  let { kind, id }: { kind: "probe" | "install"; id: string } = $props();
  let open = $state(false),
    key = $state(""),
    busy = $state(false),
    error = $state("");
  let result = $state<ProbeFileReport | null>(null);
  let controller: AbortController | undefined;
  function reset() {
    controller?.abort();
    controller = undefined;
    key = "";
    busy = false;
    error = "";
    result = null;
  }
  onDestroy(reset);
  async function check(e: SubmitEvent) {
    e.preventDefault();
    if (busy || !key) return;
    const request = new AbortController();
    controller = request;
    busy = true;
    result = null;
    error = "";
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
    {/if}
  {/if}
</section>
