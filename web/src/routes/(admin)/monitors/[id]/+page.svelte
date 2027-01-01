<script lang="ts">
  import { page } from "$app/state";
  import {
    readChartRange,
    writeChartRange,
    rangeKey,
    type ChartRange,
    type ChartZone,
  } from "#lib/chart-range.js";
  import {
    realtime,
    type Heartbeat as WsHeartbeat,
  } from "#lib/stores/ws.svelte.js";
  import { heartbeatsApi, type Heartbeat } from "#lib/api/heartbeats.js";
  import {
    regionalApi,
    type MonitorHealthView,
    type MonitorProbeAssignmentView,
  } from "#lib/api/regional.js";
  import {
    orderRegions,
    regionColor,
    regionSeries,
  } from "#lib/region-series.js";
  import { statsApi, type MonitorStats } from "#lib/api/stats.js";
  import {
    defaultCheckProbe,
    mergeRecentChecks,
    regionalCheckEvent,
  } from "#lib/recent-checks.js";
  import { conditionsApi, type MonitorCondition } from "#lib/api/conditions.js";
  import {
    notificationsApi,
    type MonitorNotification,
  } from "#lib/api/notifications.js";
  import { tagsApi, type MonitorTag, type Tag } from "#lib/api/tags.js";
  import StatusPill from "#lib/components/StatusPill.svelte";
  import MetricCard from "#lib/components/MetricCard.svelte";
  import ResponseTimeChart, {
    type ChartPayload,
  } from "#lib/components/ResponseTimeChart.svelte";
  import StatusHistoryTable from "#lib/components/StatusHistoryTable.svelte";
  import RecentCheckBar from "#lib/components/RecentCheckBar.svelte";
  import MonitorConditions from "#lib/components/MonitorConditions.svelte";
  import MonitorForm from "#lib/components/MonitorForm.svelte";
  import EmptyState from "#lib/components/EmptyState.svelte";
  import LoadErrorNotice from "#lib/components/LoadErrorNotice.svelte";
  import Skeleton from "#lib/components/Skeleton.svelte";
  import WebMcpConsent from "#lib/components/WebMcpConsent.svelte";
  import { monitorsApi } from "#lib/api/monitors.js";
  import { errorCode } from "#lib/api/probes.js";
  import type { Monitor } from "#lib/stores/ws.svelte.js";
  import {
    acceptLiveHeartbeat,
    compareHeartbeatTime,
    deriveStatusHint,
    displayedMonitor,
    latestObservedTime,
    liveDisplayRow,
    monitorDataSource,
    monitorFromApi,
    shouldStopPostClearPolling,
    heartbeatsAfterClear,
  } from "#lib/monitor-detail-state.js";
  import {
    mergeLiveStatusHistory,
    mergeLiveTimeline,
    settle,
    type Settled,
  } from "#lib/monitor-detail-live.js";
  import { confirmAction } from "#lib/stores/confirm.svelte.js";
  import { toast } from "svelte-sonner";
  import {
    ArrowLeft,
    Bell,
    Tag as TagIcon,
    Activity,
    Pause,
    Play,
    Pencil,
    Copy,
    Trash2,
    ExternalLink,
    BadgeCheck,
    ClipboardCopy,
    AlertTriangle,
  } from "@lucide/svelte";
  import { goto } from "$app/navigation";
  import RegionalAlerts from "#lib/components/RegionalAlerts.svelte";
  import RegionalHealth from "#lib/components/RegionalHealth.svelte";
  import ProbeAssignments from "#lib/components/ProbeAssignments.svelte";
  import { untrack } from "svelte";
  import * as m from "#lib/paraglide/messages.js";
  import Select from "#lib/components/Select.svelte";
  import { auth } from "#lib/stores/auth.svelte.js";
  import {
    canCreateMonitors as userCanCreateMonitors,
    canEditMonitor as userCanEditMonitor,
    canManageNotifications as userCanManageNotifications,
    isAdmin as userIsAdmin,
  } from "#lib/permissions.js";

  let monitorId = $derived(Number(page.params.id));
  let fetchedMonitor = $state<Monitor | null>(null);
  let monitor = $derived.by(() => {
    const latestTimeline = timelineHeartbeats[timelineHeartbeats.length - 1];
    // displayedMonitor keeps the live row's current, versioned overall status
    // and only fills the API-only case from the hint — older history rows must
    // never overwrite live health (GitHub #57).
    return displayedMonitor(
      realtime.monitors.find((mo) => mo.id === monitorId) ?? null,
      fetchedMonitor,
      deriveStatusHint(
        statusHistory[0] ?? latestTimeline,
        realtime.heartbeats.get(monitorId),
        stats,
      ),
    );
  });

  let chartData = $state<ChartPayload | null>(null);
  let timelineHeartbeats = $state<Heartbeat[]>([]);
  let statusHistory = $state<Heartbeat[]>([]);
  let stats = $state<MonitorStats | null>(null);
  // Per-request load errors: a failed request is shown with a Retry, never
  // rendered as an empty stream (GitHub #193).
  let historyError = $state(false);
  let timelineError = $state(false);
  let chartError = $state(false);
  let statsError = $state(false);
  /** Source and range of the chart on screen; a failed reload keeps it only for the same key. */
  let chartKey: string | null = null;
  let statsRequestGeneration = 0;
  let conditionClock = $state(Date.now());
  const chartUrl = $derived(page.shallow?.url ?? page.url);
  const chartRange = $derived(readChartRange(chartUrl.searchParams));
  const chartZone = $derived<ChartZone>(
    chartUrl.searchParams.get("tz") === "utc" ? "utc" : "local",
  );
  const chartSource = $derived(chartUrl.searchParams.get("source"));
  let chartLoading = $state(false);
  let chartRequestGeneration = 0;
  let pendingChartKey: string | null = null;
  let chartRefreshQueued = false;
  /** Regional members for the latency-selection picker (empty for local-only). */
  let assignments = $state<{ id: number; rows: MonitorProbeAssignmentView[] } | null>(null);
  const regionProbes = $derived(assignments?.id === monitorId ? assignments.rows : []);
  const selectedProbeId = $derived(
    chartSource === "all" ? null : chartSource || defaultCheckProbe(regionProbes),
  );
  let regionalChecks = $state<Heartbeat[]>([]);
  let regionalChecksError = $state(false);
  let regionalChecksClearedAt = $state<string | null>(null);
  let assignmentRequestGeneration = 0;
  let checksRequestGeneration = 0;
  let regionalChecksVersion = 0;
  const hasRemoteRegions = $derived(
    regionProbes.some((probe) => probe.probe_id !== "local"),
  );
  /** The overall view of several regions draws every region's own line. */
  const overallRegions = $derived(
    selectedProbeId === null && hasRemoteRegions
      ? orderRegions(regionProbes).map((probe, index) => ({
          id: probe.probe_id,
          name: probe.name || probe.probe_id,
          color: regionColor(index),
        }))
      : [],
  );
  const regionColors = $derived(
    Object.fromEntries(
      orderRegions(regionProbes).map((probe, index) => [
        probe.probe_id,
        regionColor(index),
      ]),
    ),
  );
  const chartRequestKey = $derived(
    JSON.stringify([
      monitorId,
      selectedProbeId,
      rangeKey(chartRange),
      overallRegions.map((region) => region.id),
    ]),
  );
  let regionalHealth = $state<MonitorHealthView | null>(null);
  const downRegions = $derived(
    regionalHealth?.monitor_id === monitorId
      ? regionalHealth.regions.filter((region) => region.status === "down")
      : [],
  );
  const overallTimeline = $derived(
    selectedProbeId === null &&
      (hasRemoteRegions ||
        timelineHeartbeats.some((beat) => beat.scope === "overall")),
  );
  let lastKnownStatus = $state<string | null>(null);
  let lastProcessedHeartbeatTime = $state<string | null>(null);
  let lastAcceptedHeartbeat: WsHeartbeat | null = null;
  let historyRequestGeneration = 0;
  let pendingHistory: Promise<void> | null = null;
  let historyRefreshQueued = false;
  let historyLoading = $state(true);
  let timelineLoading = $state(true);
  let statsLoading = $state(true);
  let notificationsError = $state(false);
  // Keep only beats received during a pending REST history/timeline snapshot.
  let pendingLiveBeats: Heartbeat[] | null = null;

  let assignedNotifications = $state<MonitorNotification[]>([]);
  let allNotifications = $state<any[]>([]);
  let assignedTags = $state<MonitorTag[]>([]);
  let allTags = $state<Tag[]>([]);
  let loading = $state(true);
  let loadError = $state<string | null>(null);
  let selectedNotifToAdd = $state("");
  let selectedTagToAdd = $state("");
  let tagValueInput = $state("");
  /** The complete monitor the edit form opened on; null keeps the form closed. */
  let editingMonitor = $state<Monitor | null>(null);
  let clearingHistory = $state(false);
  let actionLoading = $state(false);
  let historyClearedAt = $state<string | null>(null);
  let postClearPollGeneration = 0;
  let detailsGeneration = 0;
  let dataSource = $derived(
    monitorDataSource(monitorId, realtime.monitors, fetchedMonitor),
  );
  /** Source at first successful load — unchanged when WS hydrates later. */
  let initialDataSource = $state<"api" | "ws" | null>(null);

  let monitorConditions = $derived.by((): MonitorCondition[] => {
    void realtime.conditionSeq;
    return [...realtime.conditions.values()]
      .filter((condition) => condition.monitor_id === monitorId)
      .sort((a, b) => a.kind.localeCompare(b.kind));
  });

  $effect(() => {
    const timer = setInterval(() => (conditionClock = Date.now()), 30_000);
    return () => clearInterval(timer);
  });

  $effect(() => {
    const id = monitorId;
    if (!id) return;
    // loadDetails reads conditionSeq (via beginConditionSnapshot) and then
    // applyConditionSnapshot increments it. That pair must stay untracked or
    // this effect refetches in a loop until the API returns 429.
    untrack(() => {
      stopPostClearPolling();
      initialDataSource = null;
      fetchedMonitor = null;
      chartData = null;
      stats = null;
      timelineHeartbeats = [];
      statusHistory = [];
      assignedNotifications = [];
      assignedTags = [];
      notificationsError = false;
      lastKnownStatus = null;
      lastProcessedHeartbeatTime = null;
      lastAcceptedHeartbeat = null;
      pendingChartKey = null;
      chartRefreshQueued = false;
      pendingHistory = null;
      pendingLiveBeats = null;
      historyRefreshQueued = false;
      regionalChecks = [];
      regionalChecksError = false;
      regionalChecksClearedAt = null;
      checksRequestGeneration += 1;
      assignmentRequestGeneration += 1;
      assignments = null;
      chartRequestGeneration += 1;
      historyRequestGeneration += 1;
      statsRequestGeneration += 1;
      historyError = false;
      timelineError = false;
      chartError = false;
      statsError = false;
      chartKey = null;
      void loadDetails();
      void loadRegionProbes();
    });
    return () => {
      detailsGeneration++;
      assignmentRequestGeneration++;
      chartRequestGeneration++;
      checksRequestGeneration++;
      historyRequestGeneration++;
      statsRequestGeneration++;
      postClearPollGeneration++;
    };
  });

  // Read the latest aggregate once per burst. Reconcile once more if an event
  // arrived while that snapshot was in flight.
  let chartTimer: ReturnType<typeof setTimeout> | undefined;
  function scheduleChart() {
    if (chartTimer || !chartRange || !("hours" in chartRange)) return;
    chartTimer = setTimeout(() => {
      chartTimer = undefined;
      void loadChartData(true);
    }, 2000);
  }

  $effect(() => {
    const id = monitorId;
    let historyTimer: ReturnType<typeof setTimeout> | undefined;
    // Overall transitions rewrite the synthesized overall stream: refetch the
    // overall history/timeline so Status History advances without a reload
    // (GitHub #57).
    const scheduleHistory = () => {
      if (historyTimer) return;
      historyTimer = setTimeout(() => {
        historyTimer = undefined;
        void refreshOverallHistory(true);
      }, 2000);
    };
    const offLocal = realtime.on("heartbeat", (payload) => {
      const beat = payload as WsHeartbeat;
      if (beat.monitor_id === id && !selectedProbeId && !hasRemoteRegions &&
          beat.overall_status == null) scheduleChart();
    });
    const offBeat = realtime.on("monitor.probe.heartbeat", (payload) => {
      const check = regionalCheckEvent(payload, id, selectedProbeId);
      if (
        check &&
        acceptLiveHeartbeat({
          clearedAt: regionalChecksClearedAt,
          hbTime: check.time,
          lastProcessedTime: null,
        })
      ) {
        regionalChecksVersion += 1;
        regionalChecks = mergeRecentChecks(regionalChecks, [check]);
      }
      if (
        typeof payload !== "object" ||
        payload === null ||
        !("monitor_id" in payload) ||
        payload.monitor_id !== id
      )
        return;
      if ("probe_id" in payload && payload.probe_id === selectedProbeId)
        scheduleChart();
    });
    const offHealth = realtime.on("monitor.health", (payload) => {
      if (
        typeof payload === "object" &&
        payload !== null &&
        "monitor_id" in payload &&
        payload.monitor_id === id
      ) {
        scheduleHistory();
        if (selectedProbeId === null) scheduleChart();
      }
    });
    return () => {
      clearTimeout(chartTimer);
      chartTimer = undefined;
      clearTimeout(historyTimer);
      offLocal();
      offBeat();
      offHealth();
    };
  });
  let regionConnectionEpoch = 0;
  $effect(() => {
    const epoch = realtime.connectionEpoch;
    untrack(() => {
      if (regionConnectionEpoch && epoch !== regionConnectionEpoch) {
        void loadRegionProbes();
        void refreshOverallHistory(true);
        void loadStats();
        void loadChartData(true);
      }
      regionConnectionEpoch = epoch;
    });
  });

  $effect(() => {
    const id = monitorId;
    const timer = setInterval(() => {
      if (document.hidden || id !== monitorId) return;
      if (selectedProbeId) void loadRegionalChecks();
      if (chartRange && "hours" in chartRange && !realtime.isConnected && !pendingChartKey)
        void loadChartData();
    }, 30_000);
    return () => clearInterval(timer);
  });

  function stopPostClearPolling() {
    postClearPollGeneration += 1;
    historyClearedAt = null;
  }

  async function runPostClearPoll(gen: number, attempt: number) {
    if (gen !== postClearPollGeneration || !historyClearedAt) return;
    if (attempt >= 8) {
      stopPostClearPolling();
      return;
    }
    await refreshObservabilityAfterClear();
    if (gen !== postClearPollGeneration || !historyClearedAt) return;
    if (
      shouldStopPostClearPolling(
        timelineHeartbeats.length,
        statusHistory.length,
      )
    ) {
      stopPostClearPolling();
      return;
    }
    setTimeout(() => void runPostClearPoll(gen, attempt + 1), 1000);
  }

  function startPostClearPolling() {
    const gen = ++postClearPollGeneration;
    void runPostClearPoll(gen, 0);
  }

  function liveHistoryEntry(live: WsHeartbeat): Heartbeat {
    return {
      id: -Date.now(),
      monitor_id: monitorId,
      ...liveDisplayRow(live),
      important: true,
    };
  }

  // Merge live WS heartbeats into chart + status history.
  $effect(() => {
    // Read the map reference so Svelte tracks WS heartbeat updates.
    const hbMap = realtime.heartbeats;
    const live = hbMap.get(monitorId);
    if (!live) return;
    const timelineTime = timelineHeartbeats.at(-1)?.time;
    const historyTime = statusHistory[0]?.time;
    if (
      (timelineTime && compareHeartbeatTime(live.time, timelineTime) < 0) ||
      (historyTime && compareHeartbeatTime(live.time, historyTime) < 0) ||
      !acceptLiveHeartbeat({
        clearedAt: historyClearedAt,
        hbTime: live.time,
        lastProcessedTime: lastProcessedHeartbeatTime,
        previousHeartbeat: lastAcceptedHeartbeat,
        heartbeat: live,
      })
    ) {
      return;
    }

    lastAcceptedHeartbeat = live;
    lastProcessedHeartbeatTime = live.time;
    // Overall streams carry policy status: a remote assignment reports the
    // aggregate in `overall_status` and its raw status is only the local
    // measurement (an any_down monitor stays DOWN while local checks are UP).
    const row = liveDisplayRow(live);
    const newStatus = row.status;
    const entry = liveHistoryEntry(live);

    statusHistory = mergeLiveStatusHistory(
      statusHistory,
      entry,
      lastKnownStatus,
      // A first snapshot may still fail. Keep its live beats buffered until
      // it succeeds so one event never stands in for the whole history.
      { loadFailed: historyError || historyLoading },
    );
    lastKnownStatus = newStatus;

    const timelineEntry: Heartbeat = {
      id: 0,
      monitor_id: monitorId,
      ...row,
      important: false,
    };
    if (pendingLiveBeats) {
      pendingLiveBeats.push(entry);
      if (pendingLiveBeats.length > 100) pendingLiveBeats.shift();
    }
    timelineHeartbeats = mergeLiveTimeline(timelineHeartbeats, timelineEntry, {
      loadFailed: timelineError || timelineLoading,
    });

    if (
      historyClearedAt &&
      shouldStopPostClearPolling(
        timelineHeartbeats.length,
        statusHistory.length,
      )
    ) {
      stopPostClearPolling();
    }

    if (stats) {
      stats = { ...stats, current_ping_ms: row.ping };
    }
  });

  /**
   * Refetch the synthesized overall history/timeline. Overall health changes
   * (monitor.health) rewrite that stream server-side; without this the page
   * kept showing rows fetched at mount (GitHub #57).
   */
  function refreshOverallHistory(reconcile = false): Promise<void> {
    if (pendingHistory) {
      historyRefreshQueued ||= reconcile;
      return pendingHistory;
    }
    historyRefreshQueued = false;
    const id = monitorId;
    const generation = ++historyRequestGeneration;
    const beats: Heartbeat[] = [];
    pendingLiveBeats = beats;
    const current = () =>
      generation === historyRequestGeneration && id === monitorId;
    historyLoading = true;
    timelineLoading = true;
    pendingHistory = Promise.all([
      settle(fetchStatusHistory(id)).then((result) => {
        if (!current()) return;
        historyLoading = false;
        historyError = !result.ok;
        if (!result.ok) return;
        let history = result.value;
        let status = history[0]?.status ?? null;
        for (const beat of beats) {
          if (history[0] && compareHeartbeatTime(beat.time, history[0].time) < 0) continue;
          history = mergeLiveStatusHistory(history, beat, status);
          status = beat.status;
        }
        if (history.length || !historyClearedAt) {
          statusHistory = history;
          lastKnownStatus = status;
        }
      }),
      settle(fetchTimeline(id)).then((result) => {
        if (!current()) return;
        timelineLoading = false;
        timelineError = !result.ok;
        if (!result.ok) return;
        let timeline = result.value;
        for (const beat of beats) {
          timeline = mergeLiveTimeline(timeline, { ...beat, id: 0, important: false });
        }
        if (timeline.length || !historyClearedAt) timelineHeartbeats = timeline;
      }),
    ]).then(() => {
      if (!current()) return;
      pendingHistory = null;
      pendingLiveBeats = null;
      if (historyRefreshQueued) void refreshOverallHistory();
    });
    return pendingHistory;
  }

  function fetchStatusHistory(id: number): Promise<Heartbeat[]> {
    return heartbeatsApi.listOptions(id, {
      hours: 720,
      limit: 100,
      order: "desc",
      important: true,
    });
  }

  function fetchTimeline(id: number): Promise<Heartbeat[]> {
    return heartbeatsApi.listOptions(id, { hours: 24, limit: 60, order: "asc" });
  }

  async function loadStats() {
    const id = monitorId;
    const generation = ++statsRequestGeneration;
    const startedWith = lastAcceptedHeartbeat;
    statsLoading = true;
    const result = await settle(statsApi.get(id));
    if (generation !== statsRequestGeneration || id !== monitorId) return;
    statsLoading = false;
    statsError = !result.ok;
    if (result.ok) {
      const live = lastAcceptedHeartbeat;
      stats = live && startedWith !== live
        ? { ...result.value, current_ping_ms: liveDisplayRow(live).ping }
        : result.value;
    }
  }

  /** Retry every observability request; each clears its own error on success. */
  function retryObservability() {
    void refreshOverallHistory();
    void loadChartData();
    void loadStats();
  }

  async function refreshObservabilityAfterClear() {
    await Promise.all([
      refreshOverallHistory(),
      loadStats(),
      selectedProbeId ? loadRegionalChecks() : Promise.resolve(),
    ]);
  }

  $effect(() => {
    void chartRequestKey;
    untrack(() => void loadChartData());
  });

  async function loadChartData(reconcile = false) {
    const range = chartRange;
    if (reconcile && (!range || !("hours" in range))) return;
    const id = monitorId;
    const key = chartRequestKey;
    if (!range) {
      chartRequestGeneration++;
      pendingChartKey = null;
      chartLoading = false;
      chartData = null;
      chartError = false;
      chartKey = null;
      return;
    }
    if (pendingChartKey === key) {
      chartRefreshQueued ||= reconcile;
      return;
    }
    const generation = ++chartRequestGeneration;
    pendingChartKey = key;
    chartRefreshQueued = false;
    if (chartKey !== key) {
      chartData = null;
      chartError = false;
    }
    chartLoading = true;
    // Latency selection: a selected region reads its own measured regional
    // endpoint; the overall stream carries no measured latency.
    const result = await settle<ChartPayload>(
      selectedProbeId
        ? regionalApi.chart(id, selectedProbeId, range).then((c) => ({
            ...c,
            scope: "regional" as const,
            latency_available: true,
          }))
        : overallRegions.length
          ? loadOverallChart(id, range, (chart) => {
              if (generation === chartRequestGeneration && key === chartRequestKey)
                applyChart({ ok: true, value: chart }, key);
            })
          : heartbeatsApi.chart(id, range),
    );
    if (generation !== chartRequestGeneration || key !== chartRequestKey) return;
    pendingChartKey = null;
    applyChart(result, key);
    chartLoading = false;
    if (chartRefreshQueued) void loadChartData();
  }

  /**
   * Overall downtime with each region's own response times over it. Each part
   * is shown when it arrives, so one slow region never holds back the rest; a
   * reload keeps a region's last line until, or unless, a new one arrives.
   */
  async function loadOverallChart(
    id: number,
    range: ChartRange,
    show: (chart: ChartPayload) => void,
  ): Promise<ChartPayload> {
    const shown = chartKey === chartRequestKey ? chartData : null;
    const last = (region: { id: string }) =>
      shown?.regions?.find((series) => series.id === region.id);
    let overall = shown;
    let regions = overallRegions.map(
      (region) =>
        last(region) ?? { ...region, points: [], down: [], loading: true },
    );
    const update = () => overall && show({ ...overall, regions });
    const [latest] = await Promise.all([
      heartbeatsApi.chart(id, range).then((chart: ChartPayload) => {
        overall = chart;
        update();
        return chart;
      }),
      ...overallRegions.map((region, i) =>
        regionalApi.chart(id, region.id, range).then(
          (chart) => {
            regions = regions.with(i, regionSeries(region, chart));
            update();
          },
          () => {
            if (last(region)?.points?.length) return;
            regions = regions.with(i, regionSeries(region, null));
            update();
          },
        ),
      ),
    ]);
    return { ...latest, regions };
  }

  /**
   * Show a chart response. A failed reload of the chart already on screen
   * keeps it; a failure for another range or source clears it, since the
   * old chart would answer a different question.
   */
  function applyChart(result: Settled<ChartPayload>, key: string) {
    chartError = !result.ok;
    if (result.ok) {
      chartData = result.value;
      chartKey = key;
    } else if (chartKey !== key) {
      chartData = null;
      chartKey = null;
    }
  }

  function handleRegionChange(probeId: string) {
    const url = new URL(chartUrl.href);
    url.searchParams.set("source", probeId);
    if (url.href !== chartUrl.href)
      void goto(url, { shallow: true, state: page.state });
  }

  $effect(() => {
    void monitorId;
    const probe = selectedProbeId;
    untrack(() => {
      regionalChecks = [];
      regionalChecksError = false;
      checksRequestGeneration++;
      if (probe) void loadRegionalChecks();
    });
  });

  async function loadRegionProbes() {
    const id = monitorId;
    const generation = ++assignmentRequestGeneration;
    const result = await regionalApi.assignments(id).catch(() => null);
    if (generation !== assignmentRequestGeneration || id !== monitorId) return;
    if (result) assignments = { id, rows: result.assignments };
  }

  async function loadRegionalChecks() {
    const id = monitorId;
    const probeId = selectedProbeId;
    const generation = ++checksRequestGeneration;
    const version = regionalChecksVersion;
    if (!probeId) return;
    try {
      const rows = await regionalApi.history(id, probeId, {
        hours: 24,
        limit: 60,
        order: "asc",
      });
      if (
        generation !== checksRequestGeneration ||
        id !== monitorId ||
        probeId !== selectedProbeId
      )
        return;
      const snapshot = heartbeatsAfterClear(rows, regionalChecksClearedAt).map(
        (beat) => ({
          ...beat,
          scope: "regional" as const,
          latency_available: true,
        }),
      );
      regionalChecks = mergeRecentChecks(
        snapshot,
        version === regionalChecksVersion ? [] : regionalChecks,
      );
      regionalChecksError = false;
    } catch {
      if (
        generation === checksRequestGeneration &&
        id === monitorId &&
        probeId === selectedProbeId
      )
        regionalChecksError = true;
    }
  }

  async function loadDetails() {
    const generation = ++detailsGeneration;
    const id = monitorId;
    const current = () => generation === detailsGeneration && id === monitorId;
    loading = true;
    loadError = null;
    const snapshotAt = realtime.beginConditionSnapshot();
    void conditionsApi
      .list(id)
      .catch(() => null)
      .then((conditions) => {
        if (current())
          realtime.applyConditionSnapshot(conditions, snapshotAt, id);
      });
    void loadStats();
    void refreshOverallHistory();
    void loadNotifications();
    void settle(tagsApi.listForMonitor(id)).then((tags) => {
      if (current() && tags.ok) assignedTags = tags.value;
    });
    void settle(tagsApi.list()).then((tags) => {
      if (current() && tags.ok) allTags = tags.value;
    });
    try {
      const data = await monitorsApi.get(id);
      if (!current()) return;
      fetchedMonitor = monitorFromApi(data);
      initialDataSource ??= realtime.monitors.some((row) => row.id === id)
        ? "ws"
        : "api";
    } catch (e: any) {
      if (!current()) return;
      const message = e?.message || m.monitor_detail_page_load_failed();
      loadError = message;
      toast.error(message);
    } finally {
      if (current()) loading = false;
    }
  }

  /**
   * The page can show a live row before its details arrive, or details from
   * before someone else's edit. The form saves every setting it holds, so it
   * opens on the monitor as it is now or not at all.
   */
  async function openEditForm() {
    const id = monitorId;
    try {
      const complete = await monitorsApi.get(id);
      if (id === monitorId) editingMonitor = complete;
    } catch (e: any) {
      if (id === monitorId)
        toast.error(e?.message || m.monitor_detail_page_load_failed());
    }
  }

  async function loadNotifications() {
    const id = monitorId;
    const generation = detailsGeneration;
    const [assigned, available] = await Promise.all([
      settle(notificationsApi.listForMonitor(id)),
      settle(notificationsApi.list()),
    ]);
    if (generation !== detailsGeneration || id !== monitorId) return;
    notificationsError = !assigned.ok || !available.ok;
    if (assigned.ok) assignedNotifications = assigned.value;
    if (available.ok) allNotifications = available.value;
  }

  function handleChartRangeChange(range: ChartRange, zone: ChartZone) {
    const url = new URL(chartUrl.href);
    writeChartRange(url, range, zone);
    // A link always identifies the source that was displayed when shared.
    url.searchParams.set("source", selectedProbeId ?? "all");
    if (url.href !== chartUrl.href)
      void goto(url, { shallow: true, state: page.state });
  }

  async function assignNotification() {
    if (!selectedNotifToAdd) return;
    try {
      await notificationsApi.assignToMonitor(
        monitorId,
        Number(selectedNotifToAdd),
      );
      toast.success(m.monitor_detail_page_notification_assigned());
      selectedNotifToAdd = "";
      await loadDetails();
    } catch (e: any) {
      toast.error(e?.message || m.monitor_detail_page_assign_failed());
    }
  }

  async function assignTag() {
    if (!selectedTagToAdd) return;
    try {
      await tagsApi.assignToMonitor(
        monitorId,
        Number(selectedTagToAdd),
        tagValueInput.trim() || undefined,
      );
      toast.success(m.monitor_detail_page_tag_assigned());
      selectedTagToAdd = "";
      tagValueInput = "";
      await loadDetails();
    } catch (e: any) {
      toast.error(e?.message || m.monitor_detail_page_assign_tag_failed());
    }
  }

  async function unassignTag(tagId: number) {
    const tag = tagMeta(tagId);
    const ok = await confirmAction({
      title: tag
        ? m.monitor_detail_page_remove_tag_named({ name: tag.name })
        : m.monitor_detail_page_remove_tag_generic(),
      message: m.monitor_detail_page_remove_tag_message(),
      confirmLabel: m.monitor_detail_page_remove_tag_confirm(),
      destructive: true,
    });
    if (!ok) return;
    try {
      await tagsApi.unassignFromMonitor(monitorId, tagId);
      toast.success(m.monitor_detail_page_tag_removed());
      await loadDetails();
    } catch (e: any) {
      toast.error(e?.message || m.monitor_detail_page_remove_tag_failed());
    }
  }

  function tagMeta(tagId: number): Tag | undefined {
    return (
      allTags.find((t) => t.id === tagId) ??
      assignedTags.find((mt) => mt.tag_id === tagId)?.tag
    );
  }

  async function unassignNotification(nid: number) {
    const name = assignedNotifications.find((n) => n.id === nid)?.name;
    const ok = await confirmAction({
      title: name
        ? m.monitor_detail_page_stop_sending_named({ name })
        : m.monitor_detail_page_stop_sending_generic(),
      message: m.monitor_detail_page_unassign_message(),
      confirmLabel: m.monitor_detail_page_unassign_confirm(),
      destructive: true,
    });
    if (!ok) return;
    try {
      await notificationsApi.unassignFromMonitor(monitorId, nid);
      toast.success(m.monitor_detail_page_notification_unassigned());
      await loadDetails();
    } catch (e: any) {
      toast.error(e?.message || m.monitor_detail_page_unassign_failed());
    }
  }

  async function toggleIncludeTarget(n: MonitorNotification) {
    const next = !n.include_target;
    // Optimistic flip so the checkbox responds immediately; reload reconciles.
    n.include_target = next;
    try {
      await notificationsApi.setMonitorIncludeTarget(monitorId, n.id, next);
    } catch (e: any) {
      n.include_target = !next;
      toast.error(e?.message || m.monitor_detail_page_assign_failed());
    }
  }

  function goBack() {
    goto("/monitors");
  }

  const targetUrl = $derived(() => {
    if (!monitor) return "";
    // Prefer the authoritative config value over the denormalized `target`
    // field. `target` is a WS-only convenience field computed by the server
    // from config — after an optimistic edit patch it can be stale because
    // the HTTP API response does not include `target`.
    const cfg = monitor.config ?? {};
    if (typeof cfg.url === "string") return cfg.url;
    if (typeof cfg.hostname === "string") {
      const port = cfg.port != null ? `:${cfg.port}` : "";
      return `${cfg.hostname}${port}`;
    }
    return "";
  });

  const isPaused = $derived(
    monitor?.status === "paused" || monitor?.active === false,
  );

  // Mutation buttons mirror the server gates (see $lib/permissions). Without
  // the permission the API answers 403, so the button is hidden, not disabled.
  // Ownership comes from the REST fetch (fetchedMonitor.user_id); the WS row
  // carries it too, used as fallback before the fetch lands.
  const canEdit = $derived(
    userCanEditMonitor(auth.user, fetchedMonitor ?? monitor),
  );
  const canClone = $derived(userCanCreateMonitors(auth.user));
  const canManageNotif = $derived(userCanManageNotifications(auth.user));
  const isAdminUser = $derived(userIsAdmin(auth.user));

  async function togglePause() {
    if (!monitor) return;
    // isPaused follows the patch below, so remember which action this is.
    const resuming = isPaused;
    actionLoading = true;
    try {
      const updated = resuming
        ? await monitorsApi.resume(monitorId)
        : await monitorsApi.pause(monitorId);
      const patched = monitorFromApi(
        updated,
        updated.active === false
          ? "paused"
          : monitor.status === "paused"
            ? "pending"
            : monitor.status,
      );
      fetchedMonitor = patched;
      realtime.patchMonitor(patched);
      toast.success(
        resuming
          ? m.monitor_detail_page_resumed_toast()
          : m.monitor_detail_page_paused_toast(),
      );
    } catch (e: any) {
      toast.error(e?.message || m.monitor_detail_page_action_failed());
    } finally {
      actionLoading = false;
    }
  }

  async function handleClone() {
    if (!monitor) return;
    const ok = await confirmAction({
      title: m.monitor_detail_clone_title(),
      message: m.monitor_detail_clone_message({ name: monitor.name }),
      confirmLabel: m.monitor_detail_page_clone(),
    });
    if (!ok) return;
    actionLoading = true;
    try {
      const cloned = await monitorsApi.clone(monitorId);
      toast.success(m.monitor_detail_page_cloned_toast({ name: cloned.name }));
      const url = new URL(`/monitors/${cloned.id}`, chartUrl.href);
      if (chartRange) writeChartRange(url, chartRange, chartZone);
      void goto(url);
    } catch (e: any) {
      toast.error(
        errorCode(e) === "clone_credentials_forbidden"
          ? m.monitor_detail_clone_credentials_forbidden()
          : e?.message || m.monitor_detail_page_clone_failed(),
      );
    } finally {
      actionLoading = false;
    }
  }

  async function handleDelete() {
    if (!monitor) return;
    const ok = await confirmAction({
      title: m.monitors_page_delete_title({ name: monitor.name }),
      message: m.monitors_page_delete_message(),
      confirmLabel: m.monitors_page_delete_confirm(),
      destructive: true,
    });
    if (!ok) return;
    actionLoading = true;
    try {
      await monitorsApi.remove(monitorId);
      toast.success(m.monitors_page_deleted_toast());
      goto("/monitors");
    } catch (e: any) {
      toast.error(e?.message || m.monitors_page_delete_failed());
    } finally {
      actionLoading = false;
    }
  }

  async function handleClearHistory() {
    clearingHistory = true;
    try {
      const anchor =
        latestObservedTime([
          ...statusHistory,
          ...timelineHeartbeats,
          ...regionalChecks,
        ]) ?? "1970-01-01T00:00:00.000Z";
      lastKnownStatus = null;
      lastProcessedHeartbeatTime = anchor;
      lastAcceptedHeartbeat = null;
      const id = monitorId;
      await heartbeatsApi.clear(id);
      if (monitorId !== id) return;
      historyClearedAt = anchor;
      regionalChecksClearedAt = anchor;
      statusHistory = [];
      chartData = { buckets: [], downtime_intervals: [] };
      timelineHeartbeats = [];
      regionalChecks = [];
      checksRequestGeneration += 1;
      historyRequestGeneration += 1;
      statsRequestGeneration += 1;
      chartRequestGeneration += 1;
      pendingChartKey = null;
      chartRefreshQueued = false;
      pendingHistory = null;
      pendingLiveBeats = null;
      historyRefreshQueued = false;
      chartLoading = false;
      stats = stats
        ? {
            ...stats,
            current_ping_ms: 0,
            avg_ping_24h: 0,
            uptime_24h: null,
            uptime_30d: stats.uptime_30d,
          }
        : null;
      startPostClearPolling();
      toast.success(m.monitor_detail_page_history_cleared());
    } catch (e: any) {
      stopPostClearPolling();
      toast.error(e?.message || m.monitor_detail_page_clear_failed());
    } finally {
      clearingHistory = false;
    }
  }

  const currentPing = $derived(() => {
    if (selectedProbeId) return regionalChecks.at(-1)?.ping ?? 0;
    if (overallTimeline) return 0;
    const live = realtime.heartbeats.get(monitorId);
    const latest = timelineHeartbeats.at(-1);
    if (live && (!latest || compareHeartbeatTime(live.time, latest.time) >= 0))
      return liveDisplayRow(live).ping;
    return latest?.ping ?? stats?.current_ping_ms ?? 0;
  });

  const avgPing24h = $derived(
    !hasRemoteRegions && !overallTimeline && stats?.avg_ping_24h != null
      ? Math.round(stats.avg_ping_24h)
      : null,
  );

  const uptime24h = $derived(
    stats?.uptime_24h != null ? `${stats.uptime_24h.toFixed(2)}%` : "—",
  );

  const uptime30d = $derived(
    stats?.uptime_30d != null ? `${stats.uptime_30d.toFixed(2)}%` : "—",
  );

  const certExpiry = $derived(() => {
    if (!stats?.cert_expiry_date) return null;
    const date = new Date(stats.cert_expiry_date);
    if (Number.isNaN(date.getTime())) return null;
    const days = stats.cert_days_left ?? 0;
    return {
      date: date.toISOString().slice(0, 10),
      days,
    };
  });

  const showCert = $derived(
    stats?.cert_expiry_date != null &&
      stats?.cert_days_left != null &&
      certExpiry() !== null,
  );

  const metricCount = $derived(
    3 + (hasRemoteRegions ? 0 : 1) + (showCert ? 1 : 0),
  );

  // --- Status badge (embeddable shields.io-style SVGs, public endpoints) ---
  const badgeOrigin = $derived(page.url.origin);
  const statusBadgeUrl = $derived(
    `${badgeOrigin}/api/badge/${monitorId}/status.svg`,
  );
  const uptimeBadgeUrl = $derived(
    `${badgeOrigin}/api/badge/${monitorId}/uptime.svg?duration=24h`,
  );
  const pingBadgeUrl = $derived(
    `${badgeOrigin}/api/badge/${monitorId}/ping.svg`,
  );
  const badgeMarkdownSnippet = $derived(
    `[![${monitor?.name ?? "Status"}](${statusBadgeUrl})](${badgeOrigin}) [![Uptime](${uptimeBadgeUrl})](${badgeOrigin})`,
  );

  async function copyToClipboard(text: string, what: string) {
    try {
      await navigator.clipboard.writeText(text);
      toast.success(m.monitor_detail_page_copied_toast({ what }));
    } catch {
      toast.error(m.monitor_detail_page_copy_failed());
    }
  }
</script>

<svelte:head>
  <title
    >{m.app_name()} · {monitor?.name ??
      m.monitor_detail_page_title_fallback()}</title
  >
</svelte:head>

<div class="max-w-7xl space-y-6">
  <button
    onclick={goBack}
    class="inline-flex items-center gap-2 text-sm text-muted-foreground transition-colors hover:text-foreground"
  >
    <ArrowLeft class="h-4 w-4" />
    {m.monitor_detail_page_back_to_monitors()}
  </button>

  {#snippet retryLoadAction()}
    <button
      type="button"
      onclick={loadDetails}
      class="inline-flex items-center gap-2 rounded-lg border border-border px-4 py-2 text-sm font-medium transition-colors hover:bg-accent focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring"
      >{m.monitor_group_form_retry()}</button
    >
  {/snippet}

  {#if loading && !monitor}
    <div class="space-y-6" role="status">
      <span class="sr-only">{m.monitor_detail_page_loading()}</span>
      <div class="flex items-start justify-between gap-4">
        <div class="space-y-3">
          <Skeleton class="h-8 w-64 max-w-full" />
          <Skeleton class="h-4 w-48 max-w-full" />
        </div>
        <Skeleton class="h-9 w-28" />
      </div>
      <div class="grid gap-3 sm:grid-cols-2 lg:grid-cols-4">
        {#each Array(4) as _}
          <div class="rounded-xl border border-border bg-card p-5">
            <Skeleton class="h-3 w-24" />
            <Skeleton class="mt-4 h-8 w-20" />
          </div>
        {/each}
      </div>
      <div class="rounded-xl border border-border bg-card p-5">
        <Skeleton class="h-5 w-40" />
        <Skeleton class="mt-6 h-64 w-full" />
      </div>
    </div>
  {:else if loadError}
    <EmptyState
      icon={AlertTriangle}
      title={m.monitor_detail_page_load_failed()}
      description={loadError}
      action={retryLoadAction}
    />
  {:else if !monitor}
    {#snippet notFoundAction()}
      <button
        type="button"
        onclick={goBack}
        class="inline-flex items-center gap-2 rounded-lg border border-border px-4 py-2 text-sm font-medium transition-colors hover:bg-accent"
      >
        <ArrowLeft class="h-4 w-4" />
        {m.monitor_detail_page_back_to_monitors_lower()}
      </button>
    {/snippet}
    <EmptyState
      icon={Activity}
      title={m.monitor_detail_page_not_found_title()}
      description={m.monitor_detail_page_not_found_description()}
      action={notFoundAction}
    />
  {:else}
    {#if import.meta.env.VITE_WEBMCP_ENABLED === "true" && monitor.id === monitorId}
      {#key monitorId}
        <WebMcpConsent {monitorId} />
      {/key}
    {/if}
    <!-- Header + actions -->
    <div
      data-testid="monitor-detail-root"
      data-monitor-source={dataSource}
      data-initial-monitor-source={initialDataSource ?? "loading"}
      class="flex flex-col gap-4 lg:flex-row lg:items-start lg:justify-between"
    >
      <div class="min-w-0 flex-1">
        <h1 class="truncate text-2xl font-semibold tracking-tight">
          {monitor.name}
        </h1>
        <p class="mt-1 text-sm text-muted-foreground">
          <span class="font-mono text-xs">{monitor.type}</span>
          <span class="mx-1 text-faint">·</span>
          {m.monitor_detail_page_every_seconds({
            seconds: monitor.interval || 60,
          })}
        </p>
        {#if monitor.effective_owner || monitor.owner}
          <p class="mt-1 text-sm text-muted-foreground">
            {m.monitor_detail_page_owner({
              owner: monitor.effective_owner || monitor.owner || "",
            })}
            {#if monitor.inherit_group_owner}
              <span class="text-faint">
                · {m.monitor_detail_page_owner_inherited()}</span
              >
            {/if}
          </p>
        {/if}
        {#if targetUrl()}
          {@const url = targetUrl()}
          {@const href =
            url.startsWith("http://") || url.startsWith("https://")
              ? url
              : monitor.type === "http" || monitor.type === "websocket"
                ? `https://${url}`
                : null}
          {#if href}
            <a
              {href}
              target="_blank"
              rel="noopener noreferrer"
              class="mt-2 inline-flex items-center gap-1.5 text-sm text-primary transition-colors hover:text-primary/80"
            >
              <span class="break-all font-mono text-xs">{url}</span>
              <ExternalLink class="h-3.5 w-3.5 shrink-0" />
            </a>
          {:else}
            <p class="mt-2 font-mono text-xs text-muted-foreground">{url}</p>
          {/if}
        {/if}
      </div>
      <div
        class="flex flex-wrap items-center gap-2"
        data-testid="monitor-toolbar"
      >
        <div data-testid="monitor-status-pill">
          <StatusPill status={monitor.status} />
        </div>
        {#if canEdit}
          <button
            type="button"
            data-testid="monitor-toolbar-pause"
            onclick={togglePause}
            disabled={actionLoading}
            class="inline-flex items-center gap-1.5 rounded-lg border border-border px-3 py-1.5 text-sm transition-colors hover:bg-accent disabled:opacity-50"
            title={isPaused
              ? m.monitor_detail_page_resume()
              : m.monitor_detail_page_pause()}
          >
            {#if isPaused}<Play class="h-4 w-4" />{:else}<Pause
                class="h-4 w-4"
              />{/if}
            {isPaused
              ? m.monitor_detail_page_resume()
              : m.monitor_detail_page_pause()}
          </button>
          <button
            type="button"
            onclick={openEditForm}
            class="inline-flex items-center gap-1.5 rounded-lg border border-border px-3 py-1.5 text-sm transition-colors hover:bg-accent"
          >
            <Pencil class="h-4 w-4" />
            {m.btn_edit()}
          </button>
        {/if}
        {#if canClone}
          <button
            type="button"
            onclick={handleClone}
            disabled={actionLoading}
            class="inline-flex items-center gap-1.5 rounded-lg border border-border px-3 py-1.5 text-sm transition-colors hover:bg-accent disabled:opacity-50"
          >
            <Copy class="h-4 w-4" />
            {m.monitor_detail_page_clone()}
          </button>
        {/if}
        {#if canEdit}
          <button
            type="button"
            onclick={handleDelete}
            disabled={actionLoading}
            class="inline-flex items-center gap-1.5 rounded-lg border border-danger/30 px-3 py-1.5 text-sm text-danger transition-colors hover:bg-danger/10 disabled:opacity-50"
          >
            <Trash2 class="h-4 w-4" />
            {m.btn_delete()}
          </button>
        {/if}
      </div>
    </div>

    {#if hasRemoteRegions || selectedProbeId}
      <div class="flex items-center gap-3">
        <span class="text-sm text-muted-foreground"
          >{m.monitor_detail_region_label()}</span
        >
        <div class="w-56">
          <Select
            options={[
              { value: "all", label: m.monitor_detail_region_all() },
              ...(selectedProbeId && !regionProbes.some((row) => row.probe_id === selectedProbeId)
                ? [{ value: selectedProbeId, label: selectedProbeId }] : []),
              ...regionProbes.map((probe) => ({
                value: probe.probe_id,
                label: probe.name || probe.probe_id,
              })),
            ]}
            value={selectedProbeId ?? "all"}
            onValueChange={handleRegionChange}
            ariaLabel={m.monitor_detail_region_label()}
            size="sm"
            class="w-full"
          />
        </div>
      </div>
    {/if}
    {#if selectedProbeId && regionalChecksError}
      <p role="alert" class="text-sm text-danger">
        {m.monitor_detail_regional_checks_failed()}
      </p>
    {/if}
    {#if !selectedProbeId && timelineLoading && !timelineHeartbeats.length}
      <div aria-label={m.monitor_detail_page_loading()} role="status">
        <Skeleton class="h-20 w-full" />
      </div>
    {:else}
      {#key `${monitorId}:${selectedProbeId ?? "overall"}`}
        <RecentCheckBar
          heartbeats={selectedProbeId ? regionalChecks : timelineHeartbeats}
          overall={overallTimeline}
          zone={chartZone}
          loadError={!selectedProbeId && timelineError
            ? m.monitor_detail_timeline_load_failed()
            : null}
          onRetry={retryObservability}
        />
      {/key}
    {/if}

    {#if statsError}
      <LoadErrorNotice
        message={m.monitor_detail_stats_load_failed()}
        onRetry={retryObservability}
      />
    {/if}

    <!-- Metrics row -->
    <div
      class="grid grid-cols-2 gap-3 {metricCount === 5
        ? 'sm:grid-cols-2 lg:grid-cols-3 xl:grid-cols-5'
        : metricCount === 4
          ? 'lg:grid-cols-4'
          : 'lg:grid-cols-3'} {metricCount % 2
        ? '[&>*:first-child]:col-span-2 lg:[&>*:first-child]:col-span-1'
        : ''}"
    >
      {#if overallTimeline}
        <MetricCard
          label={m.monitor_detail_regions_up()}
          value={regionalHealth?.monitor_id === monitorId
            ? m.monitor_detail_regions_up_value({
                up: regionalHealth.probe_counts.up,
                total: regionalHealth.probe_counts.assigned,
              })
            : "—"}
          hint={downRegions.length
            ? m.monitor_detail_regions_down_hint({
                regions: downRegions
                  .map((region) => region.name || region.probe_id)
                  .join(", "),
              })
            : undefined}
        />
      {:else}
        <MetricCard
          label={m.monitor_detail_page_metric_response_current()}
          value={currentPing() > 0 ? currentPing() : "—"}
          unit={currentPing() > 0 ? "ms" : undefined}
          highlight
          hint={selectedProbeId
            ? regionProbes.find((probe) => probe.probe_id === selectedProbeId)
                ?.name || selectedProbeId
            : undefined}
        />
      {/if}
      {#if !hasRemoteRegions}
        <MetricCard
          label={m.monitor_detail_page_metric_avg_response()}
          value={avgPing24h != null ? avgPing24h : "—"}
          unit={avgPing24h != null ? "ms" : undefined}
        />
      {/if}
      <MetricCard
        label={m.monitor_detail_page_metric_uptime_24h()}
        value={!stats && statsLoading ? m.loading() : uptime24h}
        hint={selectedProbeId && hasRemoteRegions
          ? m.monitor_detail_all_regions_hint()
          : undefined}
      />
      <MetricCard
        label={m.monitor_detail_page_metric_uptime_30d()}
        value={!stats && statsLoading ? m.loading() : uptime30d}
        hint={selectedProbeId && hasRemoteRegions
          ? m.monitor_detail_all_regions_hint()
          : undefined}
      />
      {#if showCert}
        <MetricCard
          label={m.monitor_detail_page_metric_cert_exp()}
          value={certExpiry() ? certExpiry()!.date : "—"}
          unit={certExpiry()
            ? m.monitor_detail_page_days_unit({ days: certExpiry()!.days })
            : undefined}
        />
      {/if}
    </div>

    <MonitorConditions conditions={monitorConditions} now={conditionClock} />

    {#if hasRemoteRegions}
      {#key monitorId}
        <RegionalHealth
          {monitorId}
          colors={regionColors}
          bind:health={regionalHealth}
          onSelect={handleRegionChange}
        />
      {/key}
    {/if}

    <!-- Response time chart -->
    <ResponseTimeChart
      chart={chartData}
      range={chartRange}
      zone={chartZone}
      onRangeChange={handleChartRangeChange}
      loading={chartLoading}
      loadError={!chartRange ? m.chart_link_invalid() : chartError ? m.monitor_detail_chart_load_failed() : null}
      onRetry={chartRange ? () => void loadChartData() : undefined}
    ></ResponseTimeChart>

    {#key monitorId}
      <RegionalAlerts {monitorId} canDelete={isAdminUser} />
      {#if isAdminUser && monitor}
        <details class="rounded-xl border border-border bg-card p-5">
          <summary class="cursor-pointer text-sm font-semibold"
            >{m.probes_regions()}</summary
          >
          <div class="mt-4">
            <ProbeAssignments
              {monitorId}
              monitorType={monitor.type}
              standalone
              onSaved={loadRegionProbes}
            />
          </div>
        </details>
      {/if}
    {/key}

    <!-- Status history table (clearing destroys data: admin-only, like the API) -->
    {#if historyLoading && !statusHistory.length}
      <div role="status" aria-label={m.monitor_detail_page_loading()}>
        <Skeleton class="h-24 w-full" />
      </div>
    {:else}
      <StatusHistoryTable
        heartbeats={statusHistory}
        onClear={isAdminUser ? handleClearHistory : undefined}
        clearing={clearingHistory}
        monitorName={monitor?.name}
        zone={chartZone}
        loadError={historyError ? m.monitor_detail_history_load_failed() : null}
        onRetry={() => void refreshOverallHistory()}
      />
    {/if}

    <!-- Config + Tags/Notifications -->
    <div class="grid gap-4 md:grid-cols-2">
      <div class="rounded-xl border border-border bg-card p-5">
        <h3
          class="flex items-center gap-2 text-sm font-semibold tracking-tight"
        >
          <Activity class="h-4 w-4 text-muted-foreground" />
          {m.monitor_detail_config()}
        </h3>
        <div class="mt-4 space-y-2 text-sm">
          <div class="flex items-center justify-between gap-4">
            <span class="shrink-0 text-muted-foreground"
              >{m.monitors_target()}</span
            >
            <span class="break-all text-right font-mono text-xs"
              >{targetUrl() ||
                JSON.stringify(monitor.config).slice(0, 60)}</span
            >
          </div>
          <div
            class="flex items-center justify-between border-t border-border pt-2"
          >
            <span class="text-muted-foreground"
              >{m.monitor_detail_page_created_label()}</span
            >
            <span class="tnum"
              >{new Date(monitor.created_at).toLocaleDateString()}</span
            >
          </div>
        </div>
      </div>

      <!-- Assigned Tags -->
      <div class="rounded-xl border border-border bg-card p-5">
        <div
          class="flex flex-col gap-2 sm:flex-row sm:items-center sm:justify-between"
        >
          <h3
            class="flex items-center gap-2 text-sm font-semibold tracking-tight"
          >
            <TagIcon class="h-4 w-4 text-muted-foreground" />
            {m.monitor_detail_tags()}
          </h3>
          {#if isAdminUser}
            <div class="flex flex-wrap gap-2">
              <div class="flex-1 sm:w-auto">
                <Select
                  options={[
                    { value: "", label: m.monitor_detail_page_select_tag() },
                    ...allTags
                      .filter(
                        (t) => !assignedTags.some((a) => a.tag_id === t.id),
                      )
                      .map((t) => ({ value: String(t.id), label: t.name })),
                  ]}
                  value={selectedTagToAdd}
                  ariaLabel={m.monitor_detail_page_select_tag()}
                  onValueChange={(v) => (selectedTagToAdd = v)}
                  class="w-full"
                />
              </div>
              <input
                type="text"
                bind:value={tagValueInput}
                placeholder={m.monitor_detail_page_optional_value()}
                class="w-full rounded-lg border border-border bg-surface px-3 py-1.5 text-sm placeholder:text-faint focus:border-primary/40 focus:outline-none focus:ring-2 focus:ring-ring sm:w-32"
              />
              <button
                type="button"
                onclick={assignTag}
                disabled={!selectedTagToAdd}
                class="inline-flex items-center gap-1 rounded-lg bg-primary px-3 py-1.5 text-sm font-medium text-primary-foreground transition-colors hover:bg-primary/90 disabled:opacity-50"
                >{m.btn_assign()}</button
              >
            </div>
          {/if}
        </div>
        {#if assignedTags.length === 0}
          <p class="mt-4 text-sm text-muted-foreground">
            {m.monitor_detail_no_tags()}
          </p>
        {:else}
          <div class="mt-4 flex flex-wrap gap-2">
            {#each assignedTags as mt (mt.tag_id)}
              {@const meta = tagMeta(mt.tag_id)}
              {@const color = meta?.color ?? "#666666"}
              <span
                class="inline-flex items-center gap-2 rounded px-1.5 py-0.5 text-[11px] font-medium"
                style="background-color: {color}22; color: {color}; border: 1px solid {color}44;"
              >
                {meta?.name ??
                  m.monitor_detail_page_tag_fallback({ id: mt.tag_id })}
                {#if mt.value}
                  <span class="opacity-80">= {mt.value}</span>
                {/if}
                {#if isAdminUser}
                  <button
                    type="button"
                    class="opacity-70 transition-opacity hover:opacity-100"
                    onclick={() => unassignTag(mt.tag_id)}
                    aria-label={m.monitor_detail_page_remove_tag_confirm()}
                    >×</button
                  >
                {/if}
              </span>
            {/each}
          </div>
        {/if}
      </div>
    </div>

    <!-- Status badge -->
    <div class="rounded-xl border border-border bg-card p-5">
      <h3 class="flex items-center gap-2 text-sm font-semibold tracking-tight">
        <BadgeCheck class="h-4 w-4 text-muted-foreground" />
        {m.monitor_detail_page_status_badge_heading()}
      </h3>
      <p class="mt-1 text-sm text-muted-foreground">
        {m.monitor_detail_page_status_badge_description()}
      </p>

      <div class="mt-4 flex flex-wrap items-center gap-4">
        <img
          src={statusBadgeUrl}
          alt={m.monitor_detail_page_badge_alt_status({ name: monitor.name })}
          class="h-5"
        />
        <img
          src={uptimeBadgeUrl}
          alt={m.monitor_detail_page_badge_alt_uptime({ name: monitor.name })}
          class="h-5"
        />
        <img
          src={pingBadgeUrl}
          alt={m.monitor_detail_page_badge_alt_ping({ name: monitor.name })}
          class="h-5"
        />
      </div>

      <div class="mt-4 space-y-2">
        {#each [{ id: 'status', label: m.monitor_detail_page_badge_status(), url: statusBadgeUrl }, { id: 'uptime', label: m.monitor_detail_page_badge_uptime_24h(), url: uptimeBadgeUrl }, { id: 'ping', label: m.monitor_detail_page_badge_ping(), url: pingBadgeUrl }] as badge (badge.id)}
          <div class="flex items-center gap-2">
            <span class="w-24 shrink-0 text-xs text-muted-foreground"
              >{badge.label}</span
            >
            <code
              class="min-w-0 flex-1 truncate rounded-lg border border-border bg-surface px-3 py-1.5 font-mono text-xs"
              >{badge.url}</code
            >
            <button
              type="button"
              onclick={() =>
                copyToClipboard(
                  badge.url,
                  m.monitor_detail_page_badge_url_label({ label: badge.label }),
                )}
              class="inline-flex shrink-0 items-center gap-1.5 rounded-lg border border-border px-2.5 py-1.5 text-xs transition-colors hover:bg-accent"
            >
              <Copy class="h-3.5 w-3.5" />
              {m.monitor_detail_page_copy()}
            </button>
          </div>
        {/each}

        <div class="flex items-start gap-2 border-t border-border pt-3">
          <span class="w-24 shrink-0 pt-1.5 text-xs text-muted-foreground"
            >{m.monitor_detail_page_markdown_label()}</span
          >
          <code
            class="min-w-0 flex-1 whitespace-pre-wrap break-all rounded-lg border border-border bg-surface px-3 py-1.5 font-mono text-xs"
            >{badgeMarkdownSnippet}</code
          >
          <button
            type="button"
            onclick={() =>
              copyToClipboard(
                badgeMarkdownSnippet,
                m.monitor_detail_page_markdown_snippet(),
              )}
            class="inline-flex shrink-0 items-center gap-1.5 rounded-lg border border-border px-2.5 py-1.5 text-xs transition-colors hover:bg-accent"
          >
            <ClipboardCopy class="h-3.5 w-3.5" />
            {m.monitor_detail_page_copy()}
          </button>
        </div>
      </div>
    </div>

    <!-- Assigned Notifications -->
    <div class="rounded-xl border border-border bg-card p-5">
      <div
        class="flex flex-col gap-2 sm:flex-row sm:items-center sm:justify-between"
      >
        <h3
          class="flex items-center gap-2 text-sm font-semibold tracking-tight"
        >
          <Bell class="h-4 w-4 text-muted-foreground" />
          {m.monitor_detail_notifications()}
        </h3>
        {#if canManageNotif}
          <div class="flex flex-wrap gap-2">
            <div class="flex-1 sm:w-auto">
              <Select
                options={[
                  {
                    value: "",
                    label: m.monitor_detail_page_select_to_assign(),
                  },
                  ...allNotifications
                    .filter(
                      (n) => !assignedNotifications.some((a) => a.id === n.id),
                    )
                    .map((n) => ({
                      value: String(n.id),
                      label: `${n.name} (${n.type})`,
                    })),
                ]}
                value={selectedNotifToAdd}
                ariaLabel={m.monitor_detail_page_select_to_assign()}
                onValueChange={(v) => (selectedNotifToAdd = v)}
                class="w-full"
              />
            </div>
            <button
              onclick={assignNotification}
              disabled={!selectedNotifToAdd}
              class="inline-flex items-center gap-1 rounded-lg bg-primary px-3 py-1.5 text-sm font-medium text-primary-foreground transition-colors hover:bg-primary/90 disabled:opacity-50"
              >{m.btn_assign()}</button
            >
          </div>
        {/if}
      </div>

      {#if notificationsError}
        <LoadErrorNotice
          message={m.notifications_page_load_failed()}
          onRetry={() => void loadNotifications()}
        />
      {:else if assignedNotifications.length === 0}
        <p class="mt-4 text-sm text-muted-foreground">
          {m.monitor_detail_no_notifications()}
        </p>
      {:else}
        <div class="mt-4 overflow-hidden rounded-lg border border-border">
          {#each assignedNotifications as n, i (n.id)}
            <div
              class="flex items-center justify-between px-4 py-3 text-sm transition-colors hover:bg-accent/40 {i !==
              assignedNotifications.length - 1
                ? 'border-b border-border'
                : ''}"
            >
              <div>
                <div class="font-medium">{n.name}</div>
                <div class="text-xs text-muted-foreground">{n.type}</div>
              </div>
              <div class="flex items-center gap-3">
                <label
                  class="flex items-center gap-1.5 text-xs text-muted-foreground"
                >
                  <input
                    type="checkbox"
                    checked={n.include_target}
                    onchange={() => toggleIncludeTarget(n)}
                    disabled={!canManageNotif}
                    class="h-4 w-4 rounded border-border accent-primary disabled:opacity-50"
                  />
                  {m.monitor_detail_include_target()}
                </label>
                {#if canManageNotif}
                  <button
                    onclick={() => unassignNotification(n.id)}
                    class="text-xs text-danger transition-colors hover:text-danger/80"
                    >{m.btn_remove()}</button
                  >
                {/if}
              </div>
            </div>
          {/each}
        </div>
        {#if hasRemoteRegions}
          <p class="mt-3 text-xs text-muted-foreground">
            {m.monitor_detail_probe_channels_note()}
          </p>
        {/if}
      {/if}
    </div>
  {/if}
</div>

{#if editingMonitor}
  <MonitorForm
    monitor={editingMonitor}
    onSaved={() => {
      editingMonitor = null;
      loadDetails();
    }}
    onClose={() => (editingMonitor = null)}
  />
{/if}
