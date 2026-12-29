<script lang="ts">
  import { onMount, untrack } from "svelte";
  import { realtime } from "#lib/stores/ws.svelte.js";
  import {
    regionalApi,
    type MonitorHealthView,
    type RegionalHeartbeat,
  } from "#lib/api/regional.js";
  import { errorCode, errorMessage } from "#lib/api/probes.js";
  import ProbeStatus from "./ProbeStatus.svelte";
  import { ChevronRight, RefreshCw } from "@lucide/svelte";
  import {
    failureText,
    regionalFailureMessage,
    regionalHistoryStale,
  } from "#lib/regional-history.js";
  import * as m from "#lib/paraglide/messages.js";
  let {
    monitorId,
    colors = {},
    health = $bindable(null),
    onSelect,
  }: {
    monitorId: number;
    /** Chart colour of each region, in the order the regions are shown. */
    colors?: Record<string, string>;
    health?: MonitorHealthView | null;
    onSelect?: (probeId: string) => void;
  } = $props();
  let histories = $state<Record<string, RegionalHeartbeat[]>>({});
  let error = $state("");
  let unavailable = $state(false);
  let loading = $state(true);
  let active = true;
  let inFlight = false;
  let heartbeatVersion = 0;
  const time = (value: string | null) =>
    value ? new Date(value).toLocaleString() : m.probes_unreported();
  const regions = $derived.by(() => {
    const order = Object.keys(colors);
    const place = (id: string) =>
      order.includes(id) ? order.indexOf(id) : order.length;
    return [...(health?.regions ?? [])].sort(
      (a, b) => place(a.probe_id) - place(b.probe_id),
    );
  });
  // Only a problem is worth a line of its own; the rest is under Check details.
  const connectionProblem = (status: string | null) =>
    status !== null && !["online", "ready"].includes(status);
  const configProblem = (status: string | null) =>
    status !== null && status !== "applied";
  async function load(withHistory = true) {
    if (inFlight) return;
    inFlight = true;
    try {
      const next = await regionalApi.health(monitorId);
      if (!active) return;
      health = next;
      error = "";
      if (!withHistory) return;
      const historyVersion = heartbeatVersion;
      const rows = await Promise.all(
        next.regions.map(
          async (region) =>
            [
              region.probe_id,
              await regionalApi
                .history(monitorId, region.probe_id, {
                  hours: 24,
                  limit: 30,
                  order: "desc",
                })
                .catch(() => []),
            ] as const,
        ),
      );
      if (active) {
        histories = Object.fromEntries(
          rows.map(([id, snapshot]) => {
            if (heartbeatVersion === historyVersion) return [id, snapshot];
            const merged = new Map(snapshot.map((beat) => [beat.id, beat]));
            for (const beat of histories[id] ?? []) merged.set(beat.id, beat);
            return [
              id,
              [...merged.values()]
                .sort(
                  (a, b) =>
                    Date.parse(b.time) - Date.parse(a.time) || b.id - a.id,
                )
                .slice(0, 30),
            ];
          }),
        );
      }
    } catch (e) {
      if (active) {
        unavailable = errorCode(e) === "probes_disabled";
        if (!unavailable) error = errorMessage(e, m.probes_load_failed());
      }
    } finally {
      inFlight = false;
      loading = false;
    }
  }
  let refreshTimer: ReturnType<typeof setTimeout> | undefined;
  let seenEpoch = 0;
  function schedule() {
    if (refreshTimer) return;
    refreshTimer = setTimeout(() => {
      refreshTimer = undefined;
      void load(false);
    }, 500);
  }
  $effect(() => {
    const epoch = realtime.connectionEpoch;
    untrack(() => {
      if (seenEpoch && epoch !== seenEpoch) void load();
      seenEpoch = epoch;
    });
  });
  onMount(() => {
    active = true;
    void load();
    const offHealth = realtime.on("monitor.health", (payload) => {
      if (
        typeof payload === "object" &&
        payload !== null &&
        "monitor_id" in payload &&
        payload.monitor_id === monitorId
      )
        schedule();
    });
    const offStatus = realtime.on("monitor.probe.status", (payload) => {
      if (
        typeof payload === "object" &&
        payload !== null &&
        "monitor_id" in payload &&
        payload.monitor_id === monitorId
      )
        schedule();
    });
    const offBeat = realtime.on("monitor.probe.heartbeat", (payload) => {
      if (typeof payload !== "object" || payload === null) return;
      const row = payload as Record<string, unknown>;
      if (
        row.monitor_id !== monitorId ||
        typeof row.probe_id !== "string" ||
        typeof row.id !== "number" ||
        typeof row.time !== "string"
      )
        return;
      const beat: RegionalHeartbeat = {
        id: row.id,
        monitor_id: monitorId,
        probe_id: row.probe_id,
        status: row.status as RegionalHeartbeat["status"],
        ping: typeof row.ping === "number" ? row.ping : 0,
        message: typeof row.message === "string" ? row.message : "",
        time: row.time,
        important: row.important === true,
        received_at:
          typeof row.received_at === "string" ? row.received_at : row.time,
        assignment_generation: String(row.assignment_generation ?? "0"),
        config_revision: String(row.config_revision ?? "0"),
      };
      heartbeatVersion += 1;
      histories = {
        ...histories,
        [beat.probe_id]: [
          beat,
          ...(histories[beat.probe_id] ?? []).filter(
            (existing) => existing.id !== beat.id,
          ),
        ].slice(0, 30),
      };
    });
    const interval = setInterval(() => {
      if (!document.hidden) void load(false);
    }, 30000);
    return () => {
      active = false;
      clearInterval(interval);
      clearTimeout(refreshTimer);
      offHealth();
      offStatus();
      offBeat();
    };
  });
</script>

{#if !unavailable}
  <section
    class="overflow-hidden rounded-xl border border-border bg-card"
    aria-label={m.probes_health()}
    data-testid="regional-health"
  >
    <div class="flex items-center justify-between gap-3 px-5 py-4">
      <div class="flex flex-wrap items-baseline gap-x-3 gap-y-1">
        <h2 class="text-sm font-semibold">{m.probes_health()}</h2>
        {#if health}<p class="text-xs text-muted-foreground">
            {health.health_policy === "all_down"
              ? m.probes_all_down()
              : m.probes_any_down()}
          </p>{/if}
      </div>
      <button
        type="button"
        onclick={() => load()}
        aria-label={m.probes_refresh()}
        title={m.probes_refresh()}
        class="-my-1 rounded-lg p-2 text-muted-foreground hover:bg-accent hover:text-foreground"
        ><RefreshCw class="h-4 w-4" /></button
      >
    </div>
    {#if error}<p role="alert" class="px-5 pb-4 text-sm text-danger">
        {error}
      </p>{/if}
    {#if loading && !health}<p
        role="status"
        class="animate-pulse px-5 pb-4 text-sm text-muted-foreground"
      >
        {m.probes_loading()}
      </p>{:else if health}
      <ul class="divide-y divide-border border-t border-border">
        {#each regions as region (region.probe_id)}
          {@const beats = histories[region.probe_id] ?? []}
          {@const stale = regionalHistoryStale(region, beats)}
          {@const failure = failureText(regionalFailureMessage(region, beats))}
          {@const ping = region.status === "up" ? (beats[0]?.ping ?? 0) : 0}
          <li
            class="grid grid-cols-[1fr_4.5rem] items-center gap-x-6 gap-y-2.5 px-5 py-3.5 md:grid-cols-[13rem_1fr_5rem_6rem]"
            data-testid="regional-health-row"
          >
            <button
              type="button"
              class="flex min-w-0 items-center gap-3 text-left hover:text-primary"
              title={m.probes_view_region({
                name: region.name || region.probe_id,
              })}
              onclick={() => onSelect?.(region.probe_id)}
            >
              <span
                class="h-0.5 w-4 shrink-0 rounded-full"
                style:background-color={colors[region.probe_id]}
              ></span>
              <span class="min-w-0"
                ><span class="block truncate text-sm font-medium"
                  >{region.name || region.probe_id}</span
                >{#if region.location}<span
                    class="block truncate text-xs text-muted-foreground"
                    >{region.location}</span
                  >{/if}</span
              ></button
            >
            <div
              aria-label={m.probes_history()}
              role="group"
              class="order-3 flex h-5 min-w-0 items-stretch gap-0.5 md:order-none {stale
                ? 'opacity-40 grayscale'
                : ''}"
              data-stale={stale ? "true" : undefined}
            >
              {#each [...beats].reverse() as beat (beat.id)}<span
                  class="min-w-0.5 flex-1 rounded-sm {beat.status ===
                  'up'
                    ? 'bg-success'
                    : beat.status === 'down'
                      ? 'bg-danger'
                      : beat.status === 'pending'
                        ? 'bg-warning'
                        : 'bg-muted'}"
                  title={`${time(beat.time)} · ${beat.status}`}
                  ><span class="sr-only">{time(beat.time)}: {beat.status}</span
                  ></span
                >{:else}<span
                  class="self-center text-xs text-muted-foreground"
                  >{m.probes_no_history()}</span
                >{/each}
            </div>
            <span
              class="order-4 text-right text-sm tabular-nums md:order-none"
              title={m.probes_response_now()}
              ><span class="sr-only">{m.probes_response_now()}: </span
              >{#if ping > 0}{ping}<span class="ml-0.5 text-muted-foreground"
                  >ms</span
                >{:else}<span class="text-muted-foreground">—</span>{/if}</span
            >
            <span class="order-2 text-right md:order-none"
              ><ProbeStatus status={region.status} /></span
            >
            {#if failure}<p
                class="order-5 col-span-full min-w-0 break-words text-xs md:order-none md:pl-7"
                data-testid="regional-failure-reason"
              >
                <span class="text-muted-foreground"
                  >{m.probes_failure_reason()}:</span
                >
                {failure}
              </p>{/if}
            {#if stale}<p
                class="order-5 col-span-full text-xs text-warning md:order-none md:pl-7"
                data-testid="regional-history-stale"
              >
                {m.probes_history_stale({ time: time(beats[0]?.time ?? null) })}
              </p>{/if}
            {#if connectionProblem(region.connection_status) || configProblem(region.config_sync_status)}
              <p
                class="order-5 col-span-full flex flex-wrap items-center gap-x-4 gap-y-1.5 text-xs text-muted-foreground md:order-none md:pl-7"
              >
                {#if connectionProblem(region.connection_status)}<span
                    >{m.probes_connection()}
                    <ProbeStatus status={region.connection_status} /></span
                  >{/if}
                {#if configProblem(region.config_sync_status)}<span
                    >{m.probes_config()}
                    <ProbeStatus status={region.config_sync_status} /></span
                  >{/if}
              </p>
            {/if}
          </li>{/each}
      </ul>
      <details class="group border-t border-border text-xs">
        <summary
          class="flex cursor-pointer list-none items-center gap-2 px-5 py-3 text-muted-foreground hover:bg-accent/50 [&::-webkit-details-marker]:hidden"
        >
          <ChevronRight
            class="h-4 w-4 transition-transform group-open:rotate-90"
          />{m.probes_health_details()}
        </summary>
        <div class="space-y-3 border-t border-border px-5 py-4">
          <div class="overflow-x-auto">
            <table class="w-full min-w-[44rem] text-left">
              <thead>
                <tr class="text-muted-foreground">
                  {#each [m.monitor_detail_region_label(), m.probes_connection(), m.probes_config(), m.probes_observed(), m.probes_received(), m.probes_fresh_until()] as label (label)}
                    <th scope="col" class="pb-2 pr-4 font-normal">{label}</th>
                  {/each}
                </tr>
              </thead>
              <tbody class="tabular-nums">
                {#each regions as region (region.probe_id)}
                  <tr>
                    <th scope="row" class="py-1.5 pr-4 font-medium"
                      >{region.name || region.probe_id}</th
                    >
                    <td class="py-1.5 pr-4"
                      ><ProbeStatus status={region.connection_status} /></td
                    >
                    <td class="py-1.5 pr-4"
                      ><ProbeStatus status={region.config_sync_status} /></td
                    >
                    <td class="py-1.5 pr-4">{time(region.observed_at)}</td>
                    <td class="py-1.5 pr-4">{time(region.received_at)}</td>
                    <td class="py-1.5 pr-4">{time(region.fresh_until)}</td>
                  </tr>
                {/each}
              </tbody>
            </table>
          </div>
          <p class="text-muted-foreground">
            {m.probes_coverage()}: {health.coverage_percent === null
              ? m.probes_unreported()
              : `${health.coverage_percent.toFixed(1)}%`}. {m.probes_unknown_help()}
          </p>
        </div>
      </details>
    {/if}
  </section>
{/if}
