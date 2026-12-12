<script lang="ts">
  import { onMount } from "svelte";
  import * as m from "#lib/paraglide/messages.js";
  import { auth } from "#lib/stores/auth.svelte.js";
  import { fetchInvestigation } from "#lib/api/automation.js";
  import { eligibleContext, registerInvestigationTool, type ModelContextLike } from "#lib/webmcp/registration.js";

  let { monitorId }: {monitorId: number} = $props();
  let context = $state.raw<ModelContextLike | null>(null);
  let registrationState = $state<"off" | "pending" | "active" | "failed">("off");
  let registration: AbortController | undefined;

  function withdraw() {
    registration?.abort();
    registration = undefined;
    registrationState = "off";
  }

  onMount(() => {
    const enabled = import.meta.env.VITE_WEBMCP_ENABLED === "true";
    if (!enabled || new URL(import.meta.env.VITE_API_BASE || "/api", window.location.href).origin !== window.location.origin) return;
    context = eligibleContext(window, enabled, monitorId);
    function onStorage(event: StorageEvent) {
      if (event.key === null || event.key === "phoenix_jwt") withdraw();
    }
    window.addEventListener("storage", onStorage);
    window.addEventListener("pagehide", withdraw);
    return () => {
      window.removeEventListener("storage", onStorage);
      window.removeEventListener("pagehide", withdraw);
      withdraw();
    };
  });

  $effect(() => {
    if (auth.user && auth.jwt) return withdraw;
  });

  async function toggle(event: Event) {
    withdraw();
    if (!(event.currentTarget as HTMLInputElement).checked || !context || !auth.user || !auth.jwt) return;
    const controller = new AbortController();
    registration = controller;
    registrationState = "pending";
    const userId = auth.user.id;
    const session = auth.jwt;
    const current = () => auth.user?.id === userId && auth.jwt === session &&
      localStorage.getItem("phoenix_jwt") === session && eligibleContext(window, true, monitorId) === context;
    const registered = await registerInvestigationTool({
      modelContext: context,
      monitorId,
      description: m.webmcp_tool_description(),
      signal: controller.signal,
      isCurrent: current,
      fetchInvestigation,
    });
    if (controller.signal.aborted) return;
    if (!registered) controller.abort();
    registrationState = registered ? "active" : "failed";
  }
</script>

{#if context && auth.isAuthenticated}
  <section class="rounded-xl border border-border bg-card/60 px-4 py-3 text-sm" aria-labelledby="webmcp-title" data-testid="webmcp-consent">
    <h2 id="webmcp-title" class="text-xs font-semibold uppercase tracking-wide text-muted-foreground">
      {m.webmcp_pilot_title()}
    </h2>
    <label class="mt-2 flex items-start gap-2 font-medium text-foreground">
      <input
        type="checkbox"
        class="mt-0.5 h-4 w-4 rounded border-border accent-primary focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring"
        checked={registrationState === "pending" || registrationState === "active"}
        onchange={toggle}
        aria-describedby="webmcp-summary"
      />
      {m.webmcp_pilot_opt_in_label()}
    </label>
    <p id="webmcp-summary" class="mt-1 max-w-2xl text-xs leading-relaxed text-muted-foreground">
      {m.webmcp_pilot_summary()}
    </p>
    <p class="mt-2 text-xs text-muted-foreground" role="status">
      {#if registrationState === "active"}
        {m.webmcp_pilot_status_active()}
      {:else if registrationState === "failed"}
        {m.webmcp_pilot_status_failed()}
      {:else if registrationState === "pending"}
        {m.webmcp_pilot_status_pending()}
      {:else}
        {m.webmcp_pilot_status_idle()}
      {/if}
    </p>
  </section>
{/if}
