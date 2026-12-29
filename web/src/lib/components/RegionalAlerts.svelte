<script lang="ts">
  import { onMount, untrack } from "svelte";
  import { realtime } from "#lib/stores/ws.svelte.js";
  import {
    regionalApi,
    type RegionalIncident,
    type RegionalAckReceipt,
  } from "#lib/api/regional.js";
  import { errorCode, errorMessage } from "#lib/api/probes.js";
  import { failureText } from "#lib/regional-history.js";
  import { confirmAction } from "#lib/stores/confirm.svelte.js";
  import { formatDuration } from "#lib/utils/duration.js";
  import { ChevronRight, RefreshCw, Trash2 } from "@lucide/svelte";
  import { toast } from "svelte-sonner";
  import ProbeStatus from "./ProbeStatus.svelte";
  import * as m from "#lib/paraglide/messages.js";
  let { monitorId, canDelete = false }: { monitorId: number; canDelete?: boolean } =
    $props();

  const FIRST_PAGE = 5;
  const NEXT_PAGE = 20;
  /** The most resolved incidents the hub returns. */
  const MAX_SHOWN = 200;
  const OPEN_KEY = "phoenix_regional_incidents_open";

  let incidents = $state<RegionalIncident[]>([]);
  let resolvedTotal = $state(0);
  let limit = FIRST_PAGE;
  let expanded = $state(
    typeof localStorage === "undefined" ||
      localStorage.getItem(OPEN_KEY) !== "false",
  );
  let deleting = $state(false);
  let now = $state(Date.now());
  const open = $derived(incidents.filter((row) => !row.resolved_at));
  const resolved = $derived(incidents.filter((row) => row.resolved_at));

  const startTime = (value: string) =>
    new Date(value).toLocaleString(undefined, {
      dateStyle: "medium",
      timeStyle: "short",
    });
  const lasted = (incident: RegionalIncident) =>
    formatDuration(
      ((incident.resolved_at ? Date.parse(incident.resolved_at) : now) -
        Date.parse(incident.started_at)) /
        1000,
    );
  const cause = (incident: RegionalIncident) =>
    failureText(
      incident.cause || (incident.resolved_at ? "" : incident.reason),
    ) || m.probes_incident_no_cause();
  let receipts = $state<Record<string, RegionalAckReceipt>>({});
  const commandIds = new Map<string, string>();
  let busy = $state<Record<string, boolean>>({});
  let error = $state("");
  let unavailable = $state(false);
  let active = true;
  let polling = false;
  let polls = 0;
  async function load() {
    try {
      const next = await regionalApi.incidents(monitorId, limit);
      if (active) {
        incidents = next.incidents;
        resolvedTotal = next.resolved_total;
        now = Date.now();
        error = "";
      }
    } catch (e) {
      if (active) {
        unavailable = errorCode(e) === "probes_disabled";
        if (!unavailable) error = errorMessage(e, m.probes_load_failed());
      }
    }
  }
  async function showMore() {
    limit = Math.min(limit + NEXT_PAGE, MAX_SHOWN);
    await load();
  }
  // The element knows first: this runs before bind:open updates `expanded`.
  function remember(event: Event & { currentTarget: HTMLDetailsElement }) {
    localStorage.setItem(OPEN_KEY, String(event.currentTarget.open));
  }
  async function remove(incident: RegionalIncident) {
    const ok = await confirmAction({
      title: m.probes_incident_delete_title(),
      message: m.probes_incident_delete_message(),
      confirmLabel: m.probes_incident_delete(),
      destructive: true,
    });
    if (!ok) return;
    await tidy(async () => {
      await regionalApi.deleteIncident(monitorId, incident.source_alert_id);
      toast.success(m.probes_incident_deleted());
    });
  }
  async function removeResolved() {
    const ok = await confirmAction({
      title: m.probes_incidents_delete_all_title({ count: resolvedTotal }),
      message: m.probes_incidents_delete_all_message(),
      confirmLabel: m.probes_incidents_delete_all(),
      destructive: true,
    });
    if (!ok) return;
    await tidy(async () => {
      const { deleted } = await regionalApi.deleteResolvedIncidents(monitorId);
      limit = FIRST_PAGE;
      toast.success(m.probes_incidents_deleted({ count: deleted }));
    });
  }
  async function tidy(work: () => Promise<void>) {
    deleting = true;
    try {
      await work();
    } catch (e) {
      toast.error(errorMessage(e, m.probes_incident_delete_failed()));
    } finally {
      deleting = false;
    }
    await load();
  }
  async function ack(incident: RegionalIncident) {
    const id = incident.source_alert_id;
    if (busy[id]) return;
    busy[id] = true;
    error = "";
    if (receipts[id] && ["failed", "expired"].includes(receipts[id].status))
      commandIds.delete(id);
    const commandId = commandIds.get(id) ?? crypto.randomUUID();
    commandIds.set(id, commandId);
    try {
      receipts[id] = await regionalApi.acknowledge(monitorId, id, commandId);
      polls = 0;
      if (receipts[id].remote_confirmed && receipts[id].status === "applied")
        await load();
    } catch (e) {
      error = errorMessage(e, m.probes_ack_failed());
    } finally {
      busy[id] = false;
    }
  }
  async function refreshReceipts() {
    if (polling) return;
    polling = true;
    try {
      for (const [id, receipt] of Object.entries(receipts)) {
        if (receipt.status !== "pending") continue;
        const next = await regionalApi.acknowledgement(
          monitorId,
          id,
          receipt.command_id,
        );
        if (!active) return;
        receipts[id] = next;
        if (next.remote_confirmed && next.status === "applied") await load();
      }
    } catch (e) {
      if (active) error = errorMessage(e, m.probes_ack_failed());
    } finally {
      polling = false;
    }
  }
  async function refresh() {
    polls = 0;
    await refreshReceipts();
    await load();
  }
  let eventTimer: ReturnType<typeof setTimeout> | undefined;
  let seenEpoch = 0;
  $effect(() => {
    const epoch = realtime.connectionEpoch;
    untrack(() => {
      if (seenEpoch && epoch !== seenEpoch) void refresh();
      seenEpoch = epoch;
    });
  });
  function schedule() {
    if (eventTimer) return;
    eventTimer = setTimeout(() => {
      eventTimer = undefined;
      void refresh();
    }, 500);
  }
  onMount(() => {
    active = true;
    void load();
    const offStatus = realtime.on("monitor.probe.status", (payload) => {
      if (
        typeof payload === "object" &&
        payload !== null &&
        "monitor_id" in payload &&
        payload.monitor_id === monitorId
      )
        schedule();
    });
    const offCommand = realtime.on("probe.command.status", (payload) => {
      if (
        typeof payload === "object" &&
        payload !== null &&
        "command_id" in payload &&
        Object.values(receipts).some((r) => r.command_id === payload.command_id)
      )
        schedule();
    });
    const interval = setInterval(() => {
      now = Date.now();
      if (polls++ < 60 && !document.hidden) void refreshReceipts();
    }, 5000);
    return () => {
      active = false;
      clearInterval(interval);
      clearTimeout(eventTimer);
      offStatus();
      offCommand();
    };
  });
</script>

{#if !unavailable && (incidents.length || error)}
  <section
    class="overflow-hidden rounded-xl border border-border bg-card"
    aria-label={m.probes_regional_incidents()}
  >
    <div class="flex flex-wrap items-center justify-between gap-3 px-5 py-4">
      <div class="flex flex-wrap items-baseline gap-x-3 gap-y-1">
        <h2 class="text-sm font-semibold">{m.probes_regional_incidents()}</h2>
        <span
          class="text-xs {open.length ? 'text-danger' : 'text-muted-foreground'}"
          >{open.length
            ? m.probes_incidents_open({ count: open.length })
            : m.probes_incidents_none_open()}</span
        >
      </div>
      <button
        type="button"
        onclick={refresh}
        aria-label={m.probes_refresh()}
        title={m.probes_refresh()}
        class="-my-1 rounded-lg p-2 text-muted-foreground hover:bg-accent hover:text-foreground"
        ><RefreshCw class="h-4 w-4" /></button
      >
    </div>
    {#if error}<p role="alert" class="px-5 pb-4 text-sm text-danger">
        {error}
      </p>{/if}

    {#each open as incident (incident.source_alert_id)}
      {@const receipt = receipts[incident.source_alert_id]}
      <article
        class="space-y-2 border-t border-border bg-danger/5 px-5 py-4"
        data-testid="regional-incident"
      >
        <div class="flex flex-wrap items-center justify-between gap-3">
          <div class="flex flex-wrap items-center gap-x-3 gap-y-1">
            <ProbeStatus status={incident.status} />
            <h3 class="text-sm font-medium">
              {m.probes_region_label({
                name: incident.probe_name || incident.probe_id,
              })}
            </h3>
            <span class="text-xs tabular-nums text-muted-foreground">
              {startTime(incident.started_at)}
              {#if incident.subject_kind === "availability"}
                <span aria-hidden="true">·</span>
                {m.probes_incident_ongoing({ duration: lasted(incident) })}
              {/if}
            </span>
          </div>
          {#if incident.subject_kind === "availability" && incident.probe_id !== "local" && !incident.acked_at && (!receipt || ["failed", "expired"].includes(receipt.status))}
            <button
              type="button"
              disabled={busy[incident.source_alert_id]}
              onclick={() => ack(incident)}
              class="rounded-lg border border-border px-3 py-1.5 text-xs font-medium hover:bg-accent disabled:opacity-60"
              >{m.alerts_ack()}</button
            >
          {/if}
        </div>
        <p class="break-words text-sm">{cause(incident)}</p>
        {#if receipt}<div
            aria-live="polite"
            class="space-y-1 text-sm {receipt.status === 'applied' &&
            receipt.remote_confirmed
              ? 'text-success'
              : 'text-warning'}"
          >
            <p>
              {receipt.status === "applied" && receipt.remote_confirmed
                ? m.alerts_page_acked_toast()
                : receipt.status === "pending"
                  ? m.probes_ack_pending()
                  : m.probes_ack_failed()}
            </p>
            <p class="break-all font-mono text-xs text-muted-foreground">
              {m.probes_ack_receipt()}: {receipt.command_id}
            </p>
          </div>{/if}
      </article>
    {/each}

    {#if resolvedTotal > 0}
      <details
        class="group border-t border-border"
        bind:open={expanded}
        ontoggle={remember}
        data-testid="resolved-incidents"
      >
        <summary
          class="flex cursor-pointer list-none items-center gap-2 px-5 py-3 text-sm hover:bg-accent/50 [&::-webkit-details-marker]:hidden"
        >
          <ChevronRight
            class="h-4 w-4 text-muted-foreground transition-transform group-open:rotate-90"
          />
          {m.probes_incidents_resolved({ count: resolvedTotal })}
        </summary>
        <ul class="divide-y divide-border border-t border-border">
          {#each resolved as incident (incident.source_alert_id)}
            <li
              class="grid grid-cols-[1fr_auto] items-center gap-x-4 gap-y-0.5 px-5 py-2.5 text-sm md:grid-cols-[11rem_minmax(7rem,12rem)_1fr_4.5rem_auto]"
              data-testid="resolved-incident"
            >
              <time
                class="tabular-nums text-muted-foreground"
                datetime={incident.started_at}
                >{startTime(incident.started_at)}</time
              >
              <span
                class="text-right tabular-nums md:order-4"
                title={m.probes_status_resolved()}>{lasted(incident)}</span
              >
              <span class="col-span-2 truncate md:order-2 md:col-span-1"
                >{incident.probe_name || incident.probe_id}</span
              >
              <span
                class="min-w-0 break-words text-muted-foreground md:order-3 md:truncate"
                title={cause(incident)}>{cause(incident)}</span
              >
              {#if canDelete}
                <button
                  type="button"
                  disabled={deleting}
                  onclick={() => remove(incident)}
                  aria-label={`${m.probes_incident_delete()}: ${startTime(incident.started_at)}`}
                  title={m.probes_incident_delete()}
                  class="-my-1 rounded-md p-2 text-muted-foreground hover:bg-accent hover:text-danger disabled:opacity-60 md:order-5"
                  ><Trash2 class="h-4 w-4" /></button
                >
              {/if}
            </li>
          {/each}
        </ul>
        <div
          class="flex flex-wrap items-center gap-x-4 gap-y-2 border-t border-border px-5 py-3 text-xs"
        >
          <span class="text-muted-foreground"
            >{m.probes_incidents_shown({
              shown: resolved.length,
              total: resolvedTotal,
            })}</span
          >
          {#if resolved.length < Math.min(resolvedTotal, MAX_SHOWN)}
            <button
              type="button"
              onclick={showMore}
              class="rounded-lg border border-border px-3 py-1.5 hover:bg-accent"
              >{m.probes_incidents_more()}</button
            >
          {/if}
          {#if canDelete}
            <button
              type="button"
              disabled={deleting}
              onclick={removeResolved}
              class="ml-auto rounded-lg px-3 py-1.5 text-danger hover:bg-danger/10 disabled:opacity-60"
              >{m.probes_incidents_delete_all()}</button
            >
          {/if}
        </div>
      </details>
    {/if}
  </section>
{/if}
