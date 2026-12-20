<script lang="ts">
  import { onMount } from "svelte";
  import * as m from "#lib/paraglide/messages.js";
  import { auth } from "#lib/stores/auth.svelte.js";
  import { confirmAction } from "#lib/stores/confirm.svelte.js";
  import { webMcpConsent } from "#lib/stores/webmcpConsent.svelte.js";
  import { fetchInvestigation } from "#lib/api/automation.js";
  import { eligibleContext, registerInvestigationTool, type ModelContextLike } from "#lib/webmcp/registration.js";

  let { monitorId }: { monitorId: number } = $props();
  // Set on mount when the build, page and browser all allow WebMCP.
  let context = $state.raw<ModelContextLike | null>(null);
  // The session token in storage. Another tab can sign in or out underneath this one.
  let storedSession = $state<string | null>(null);
  let pageShown = $state(true);

  const granted = $derived(!!auth.user && !!auth.jwt && webMcpConsent.grantedFor(auth.jwt));
  // What one registration is for. A new value means a new registration.
  const registrationInputs = $derived.by(() => {
    const userId = auth.user?.id;
    const session = auth.jwt;
    if (!context || userId === undefined || !session || !granted || storedSession !== session || !pageShown) return null;
    return { modelContext: context, userId, session };
  });
  // The browser's answer for a registration; stale answers never match.
  let outcome = $state.raw<{ inputs: object; registered: boolean } | null>(null);
  const registrationState = $derived(
    outcome && outcome.inputs === registrationInputs ? (outcome.registered ? "active" : "failed") : "pending",
  );

  onMount(() => {
    const enabled = import.meta.env.VITE_WEBMCP_ENABLED === "true";
    if (!enabled || new URL(import.meta.env.VITE_API_BASE || "/api", window.location.href).origin !== window.location.origin) return;
    context = eligibleContext(window, enabled, monitorId);
    storedSession = localStorage.getItem("phoenix_jwt");
    function onStorage(event: StorageEvent) {
      if (event.key === null || event.key === "phoenix_jwt") storedSession = localStorage.getItem("phoenix_jwt");
    }
    const onPageHide = () => (pageShown = false);
    const onPageShow = () => (pageShown = true);
    window.addEventListener("storage", onStorage);
    window.addEventListener("pagehide", onPageHide);
    window.addEventListener("pageshow", onPageShow);
    return () => {
      window.removeEventListener("storage", onStorage);
      window.removeEventListener("pagehide", onPageHide);
      window.removeEventListener("pageshow", onPageShow);
    };
  });

  // One registration per page, monitor, account and sign-in while consent
  // holds. Any change to those runs the cleanup, which aborts the
  // registration: the tool is withdrawn and its outstanding reads cancelled.
  $effect(() => {
    const inputs = registrationInputs;
    if (!inputs) return;
    const { modelContext, userId, session } = inputs;
    const controller = new AbortController();
    const isCurrent = () =>
      auth.user?.id === userId &&
      auth.jwt === session &&
      localStorage.getItem("phoenix_jwt") === session &&
      webMcpConsent.grantedFor(session) &&
      eligibleContext(window, true, monitorId) === modelContext;
    void registerInvestigationTool({
      modelContext,
      monitorId,
      description: m.webmcp_tool_description(),
      signal: controller.signal,
      isCurrent,
      fetchInvestigation,
    }).then((registered) => {
      if (controller.signal.aborted) return;
      if (!registered) controller.abort();
      outcome = { inputs, registered };
    });
    return () => controller.abort();
  });

  async function turnOn() {
    const session = auth.jwt;
    if (!session) return;
    const allowed = await confirmAction({
      title: m.webmcp_confirm_title(),
      message: m.webmcp_confirm_message(),
      confirmLabel: m.webmcp_confirm_allow(),
    });
    // The answer only counts for the sign-in it was given in.
    if (allowed && auth.jwt === session) webMcpConsent.grant(session);
  }
</script>

{#if context && auth.isAuthenticated}
  <section class="rounded-xl border border-border bg-card/60 px-4 py-3 text-sm" aria-labelledby="webmcp-title" data-testid="webmcp-consent">
    <div class="flex flex-wrap items-center justify-between gap-3">
      <div class="min-w-0 max-w-2xl">
        <h2 id="webmcp-title" class="text-xs font-semibold uppercase tracking-wide text-muted-foreground">
          {m.webmcp_pilot_title()}
        </h2>
        <p class="mt-1 text-xs leading-relaxed text-muted-foreground" role="status" data-testid="webmcp-status">
          {#if !granted}
            {m.webmcp_status_off()}
          {:else if registrationState === "active"}
            {m.webmcp_status_on()}
          {:else if registrationState === "failed"}
            {m.webmcp_status_failed()}
          {:else}
            {m.webmcp_status_pending()}
          {/if}
        </p>
      </div>
      {#if granted}
        <button
          type="button"
          data-testid="webmcp-turn-off"
          onclick={() => webMcpConsent.revoke()}
          class="inline-flex shrink-0 items-center gap-1.5 rounded-lg border border-border px-3 py-1.5 text-sm transition-colors hover:bg-accent focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring"
        >
          {m.webmcp_turn_off()}
        </button>
      {:else}
        <button
          type="button"
          data-testid="webmcp-turn-on"
          onclick={turnOn}
          class="inline-flex shrink-0 items-center gap-1.5 rounded-lg border border-border px-3 py-1.5 text-sm transition-colors hover:bg-accent focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring"
        >
          {m.webmcp_turn_on()}
        </button>
      {/if}
    </div>
  </section>
{/if}
