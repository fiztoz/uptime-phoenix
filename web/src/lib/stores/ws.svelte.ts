/**
 * Runes-based WebSocket store — single source of real-time state.
 *
 * Usage:
 *   import { realtime } from '#lib/stores/ws.svelte.js';
 *   realtime.connect();
 *   $effect(() => { console.log(realtime.status); });
 */
import { dashboardInsights } from "#lib/api/insights.js";
import { monitorGroupsCatalog } from "#lib/api/monitorGroups.js";
import { api } from "#lib/api/client.js";
import { appendBounded, type WsDebugEvent } from "#lib/ws-debug-log.js";
import { websocketURL } from "#lib/ws-url.js";
import type { Status } from "#lib/monitor-types.js";
import {
  createProjectionInvalidator,
  decideProjectionVersion,
} from "#lib/projection-version.js";
import {
  clearMonitorSnapshotCache,
  readMonitorSnapshotCache,
  writeMonitorSnapshotCache,
} from "#lib/monitor-snapshot-cache.js";
import { shouldApplyHeartbeat } from "#lib/monitor-detail-state.js";
import { isWsAuthFailure } from "#lib/ws-auth-close.js";
import {
  applyConditionSnapshotToMap,
  conditionKey,
  type ConditionKind,
  type ConditionState,
  type MonitorCondition,
} from "#lib/api/conditions.js";

// Canonical Status lives in monitor-types.ts (single source of truth). Re-exported
// here so existing `import type { Status } from "#lib/stores/ws.svelte.js"` (if any)
// and local usages keep working.
export type { Status };

export type WsStatus =
  "connecting" | "connected" | "disconnected" | "reconnecting";

export interface Monitor {
  id: number;
  name: string;
  /**
   * Creator's user id (ownership). Mirrors REST MonitorView.user_id and the
   * WS wire user_id (internal/adapters/ws/wire.go). The frontend gates
   * per-monitor edit/delete on `is_admin || user_id === me.id` — see
   * $lib/permissions canEditMonitor, mirroring AccessService.CanEditMonitor.
   * Absent on snapshots cached before this field existed: gate fails closed.
   */
  user_id?: number;
  /** Informational service/team contact; unrelated to the creating user. */
  owner?: string;
  inherit_group_owner?: boolean;
  /** Resolved contact (prefer over owner for display). */
  effective_owner?: string;
  type: string;
  /**
   * Monitor's own display state — mirrors the latest Heartbeat's domain Status
   * (up/down/pending/maintenance) plus one frontend-only addition: "paused"
   * means `active === false`, a state no Heartbeat ever reports.
   */
  status: "up" | "down" | "pending" | "maintenance" | "unknown" | "paused";
  active?: boolean;
  /** Seconds between checks (top-level API/WS field, not inside config). */
  interval?: number;
  /** Check timeout in seconds (top-level API/WS field). */
  timeout?: number;
  target?: string;
  config: Record<string, unknown>;
  description?: string;
  /** Seconds between retries after a failed check. */
  retry_interval?: number;
  /** Retries before marking the monitor DOWN. */
  max_retries?: number;
  /** Re-notify every N consecutive failures (0 = notify once). */
  resend_interval?: number;
  /** Flip UP/DOWN interpretation of the check result. */
  upside_down?: boolean;
  /** HTTP: skip TLS certificate verification — insecure (top-level, not in config). */
  tls_ignore?: boolean;
  /** HTTP: opt into certificate-expiry alerts (30/14/7 day thresholds). */
  cert_expiry_notify?: boolean;
  /** HTTP: accepted status code ranges, e.g. ["200-299", "301"] (top-level, not in config). */
  accepted_statuscodes?: string[];
  /**
   * Manual display order (lower first). Dashboard / folder trees sort by
   * weight, then name. Default from the API is 2000 when omitted on create.
   */
  weight?: number;
  tags?: MonitorTagView[];
  created_at: string;
  updated_at: string;
}

/**
 * A tag as EMBEDDED on a monitor payload, on both the REST list/detail response
 * (internal/adapters/http/handlers/monitor.go MonitorView.Tags) and the WS wire
 * (internal/adapters/ws/wire.go). Always an array — never null.
 *
 * `id`/`name`/`color` are the TAG's; `value` is the per-monitor annotation from
 * the join row (empty string when unset).
 *
 * Distinct from `MonitorTag` in $lib/api/tags.ts, which is the join ROW returned
 * by `GET /monitors/:id/tags` (`{ monitor_id, tag_id, value, tag }`).
 */
export interface MonitorTagView {
  id: number;
  name: string;
  color: string;
  value: string;
}

/**
 * Live heartbeat delivered over the WS `heartbeat` event (internal/adapters/ws/wire.go
 * HeartbeatView): monitor_id, status, time, ping, msg. This is a lighter subset of the
 * full REST Heartbeat record (no id/important) — normalized from the wire payload by
 * normalizeHeartbeat() below. `status` uses the same canonical Status union as the REST
 * API. A heartbeat never reports "paused": that is a monitor whose checks are off.
 */
export interface Heartbeat {
  monitor_id: number;
  status: Status;
  /** Policy status for a remotely assigned monitor. Absent on local-only checks. */
  overall_status?: Status;
  /** Newest overall projection applied for this check. Absent on local-only checks. */
  projection_version?: number;
  time: string;
  ping: number;
  msg?: string;
}

export interface StatsUpdate {
  total: number;
  up: number;
  down: number;
  pending: number;
}

export interface WsEvent {
  type: string;
  payload: unknown;
}

function appendWsDebugEvent(type: string, monitorId?: number) {
  if (typeof globalThis === "undefined") return;
  const w = globalThis as typeof globalThis & {
    __phoenixWsEventLog?: WsDebugEvent[];
  };
  if (!w.__phoenixWsEventLog) w.__phoenixWsEventLog = [];
  appendBounded(w.__phoenixWsEventLog, {
    type,
    monitorId,
    at: new Date().toISOString(),
  });
}

/**
 * Map a lowercase wire status string to the canonical Status union. Hubs up to
 * 0.7.9 send "paused" for a check in a maintenance window, which still happens
 * while an update replaces them one by one.
 */
function normalizeWireStatus(statusRaw: string): Status {
  switch (statusRaw) {
    case "down":
      return "down";
    case "pending":
      return "pending";
    case "maintenance":
    case "paused":
      return "maintenance";
    case "unknown":
      return "unknown";
    default:
      return "up";
  }
}

/** Normalize heartbeat wire payloads (Redis / map shapes use MonitorID etc.). */
function normalizeHeartbeat(raw: unknown): Heartbeat | null {
  if (!raw || typeof raw !== "object") return null;
  const o = raw as Record<string, unknown>;
  const monitorId = Number(o.monitor_id ?? o.MonitorID ?? o.monitorId);
  if (!Number.isFinite(monitorId) || monitorId <= 0) return null;
  const statusField = o.status ?? o.Status ?? "";
  const statusRaw = (
    typeof statusField === "string" ? statusField : ""
  ).toLowerCase();
  const status: Status = normalizeWireStatus(statusRaw);
  const overallRaw = o.overall_status ?? o.OverallStatus;
  const overall_status =
    typeof overallRaw === "string" && overallRaw !== ""
      ? normalizeWireStatus(overallRaw.toLowerCase())
      : undefined;
  const versionRaw = Number(o.projection_version ?? o.ProjectionVersion ?? 0);
  const projection_version =
    Number.isFinite(versionRaw) && versionRaw > 0 ? versionRaw : undefined;
  const time = String(o.time ?? o.Time ?? "");
  const ping = Number(o.ping ?? o.Ping ?? 0);
  const msg = o.msg ?? o.Msg;
  return {
    monitor_id: monitorId,
    status,
    overall_status,
    projection_version,
    time,
    ping: Number.isFinite(ping) ? ping : 0,
    msg: typeof msg === "string" && msg ? msg : undefined,
  };
}

function normalizeCondition(raw: unknown): MonitorCondition | null {
  if (!raw || typeof raw !== "object") return null;
  const value = raw as Record<string, unknown>;
  const monitorId = Number(
    value.monitor_id ?? value.MonitorID ?? value.monitorId,
  );
  if (!Number.isFinite(monitorId) || monitorId <= 0) return null;
  const kind = String(value.kind ?? value.Kind ?? "") as ConditionKind;
  if (kind !== "session_pool" && kind !== "storage") return null;
  const rawState = String(value.state ?? value.State ?? "").toLowerCase();
  const state: ConditionState = ["ok", "warning", "error", "stale"].includes(
    rawState,
  )
    ? (rawState as ConditionState)
    : "error";
  const nullableNumber = (field: unknown): number | null => {
    if (field == null || field === "") return null;
    const parsed = Number(field);
    return Number.isFinite(parsed) ? parsed : null;
  };
  const nullableString = (field: unknown): string | null =>
    typeof field === "string" && field ? field : null;
  return {
    monitor_id: monitorId,
    kind,
    state,
    used: nullableNumber(value.used ?? value.Used),
    limit: nullableNumber(value.limit ?? value.Limit),
    percent: nullableNumber(value.percent ?? value.Percent),
    threshold: nullableNumber(value.threshold ?? value.Threshold),
    unit: String(value.unit ?? value.Unit ?? ""),
    resource: String(value.resource ?? value.Resource ?? ""),
    scope: String(value.scope ?? value.Scope ?? ""),
    source: String(value.source ?? value.Source ?? ""),
    message: String(value.message ?? value.Message ?? ""),
    observed_at: String(value.observed_at ?? value.ObservedAt ?? ""),
    stale_after: String(value.stale_after ?? value.StaleAfter ?? ""),
    last_success_at: nullableString(
      value.last_success_at ?? value.LastSuccessAt,
    ),
  };
}

function createWsStore() {
  let status = $state<WsStatus>("disconnected");
  let monitors = $state<Monitor[]>([]);
  /** True after the server has sent the initial (possibly empty) monitor list. */
  let hasMonitorSnapshot = $state(false);
  /** False while the list came from REST alone, which has no live status. */
  let hasLiveStatus = $state(false);
  /** Who last filled the snapshot. REST may replace a cache; it must not clobber WS. */
  let snapshotSource: "none" | "cache" | "rest" | "ws" = "none";
  let heartbeats = $state<Map<number, Heartbeat>>(new Map());
  /** Bumped on every heartbeat so UIs can subscribe without relying on monitors identity. */
  let heartbeatSeq = $state(0);
  /** The heartbeat that last arrived over the socket; UIs merge this instead of scanning the map. */
  let lastHeartbeat = $state<Heartbeat | null>(null);
  let conditions = $state<Map<string, MonitorCondition>>(new Map());
  let conditionSeq = $state(0);
  let reconnectAttempt = $state(0);
  let connectionEpoch = $state(0);
  const listeners = new Map<string, Set<(payload: unknown) => void>>();
  const regionalVersions = new Map<number, { version: bigint; asOf: number }>();
  let lastError = $state<string | null>(null);
  let stats = $state<StatsUpdate>({ total: 0, up: 0, down: 0, pending: 0 });

  let isConnected = $derived(status === "connected");

  let ws: WebSocket | null = null;
  let reconnectTimer: ReturnType<typeof setTimeout> | null = null;
  let connectUrl = "";
  let connectGeneration = 0;
  const projectionVersions = new Map<number, number>();
  const invalidateNavigation = createProjectionInvalidator(() => {
    monitorGroupsCatalog.invalidate();
    dashboardInsights.invalidate();
  });

  function noteProjection(monitorId: number, version: number | undefined) {
    const regional = regionalVersions.get(monitorId);
    if (
      regional &&
      version !== undefined &&
      (!Number.isSafeInteger(version) || BigInt(version) < regional.version)
    )
      return "stale";
    const decision = decideProjectionVersion(
      projectionVersions.get(monitorId),
      version ?? 0,
    );
    if (decision === "newer") {
      projectionVersions.set(monitorId, version ?? 0);
      invalidateNavigation();
    }
    return decision;
  }

  function on(type: string, listener: (payload: unknown) => void): () => void {
    let group = listeners.get(type);
    if (!group) {
      group = new Set();
      listeners.set(type, group);
    }
    group.add(listener);
    return () => {
      group?.delete(listener);
      if (!group?.size) listeners.delete(type);
    };
  }

  function regionalEvent(event: WsEvent): boolean {
    if (!event.payload || typeof event.payload !== "object") return false;
    const payload = event.payload as Record<string, unknown>;
    if (event.type === "monitor.health") {
      const id = payload.monitor_id;
      const revision = payload.projection_version;
      if (
        typeof id !== "number" ||
        !Number.isSafeInteger(id) ||
        id <= 0 ||
        typeof revision !== "string" ||
        !/^(0|[1-9][0-9]*)$/.test(revision)
      )
        return false;
      const version = BigInt(revision);
      if (version > 9223372036854775807n) return false;
      const asOf = Date.parse(String(payload.as_of));
      if (!Number.isFinite(asOf)) return false;
      const previous = regionalVersions.get(id);
      if (
        previous &&
        (version < previous.version ||
          (version === previous.version && asOf < previous.asOf))
      )
        return false;
      regionalVersions.set(id, { version, asOf });
      if (!previous || version > previous.version) invalidateNavigation();
      if (
        ["up", "down", "pending", "maintenance", "unknown"].includes(
          String(payload.status),
        )
      ) {
        monitors = monitors.map((monitor) =>
          monitor.id === id && monitor.active !== false
            ? { ...monitor, status: payload.status as Status }
            : monitor,
        );
      }
    }
    for (const listener of listeners.get(event.type) ?? [])
      listener(event.payload);
    return true;
  }

  function getWebSocketUrl(): string {
    return websocketURL(location, connectUrl);
  }

  /**
   * Parse an ArrayBuffer message as a typed JSON event.
   * The backend sends binary frames with a 4-byte JSON length prefix.
   */
  function parseArrayBuffer(data: ArrayBuffer): WsEvent | null {
    try {
      const view = new DataView(data);
      if (view.byteLength < 4) return null;
      const jsonLen = view.getUint32(0, true);
      const decoder = new TextDecoder();
      const jsonStr = decoder.decode(data.slice(4, 4 + jsonLen));
      return JSON.parse(jsonStr) as WsEvent;
    } catch {
      return null;
    }
  }

  function handleEvent(event: WsEvent): void {
    switch (event.type) {
      case "access.changed":
        regionalVersions.clear();
        projectionVersions.clear();
        clearMonitorSnapshotCache();
        monitors = [];
        heartbeats = new Map();
        lastHeartbeat = null;
        conditions = new Map();
        conditionSeq += 1;
        monitorGroupsCatalog.clear();
        dashboardInsights.clear();
        connectionEpoch += 1;
        break;
      case "probe.status":
      case "probe.config.status":
      case "probe.command.status":
      case "monitor.probe.heartbeat":
      case "monitor.probe.status":
      case "monitor.health":
        regionalEvent(event);
        break;
      case "monitor.list": {
        const list = Array.isArray(event.payload)
          ? (event.payload as Monitor[])
          : [];
        applyMonitorSnapshot(list);
        for (const m of list) appendWsDebugEvent("monitor.list", m.id);
        break;
      }
      case "monitor.create":
      case "monitor.update": {
        const m = event.payload as Monitor;
        monitors = [...monitors.filter((x) => x.id !== m.id), m];
        appendWsDebugEvent(event.type, m.id);
        break;
      }
      case "monitor.delete": {
        const id = event.payload as number;
        monitors = monitors.filter((x) => x.id !== id);
        heartbeats = new Map([...heartbeats].filter(([k]) => k !== id));
        conditions = new Map(
          [...conditions].filter(
            ([, condition]) => condition.monitor_id !== id,
          ),
        );
        conditionSeq += 1;
        break;
      }
      case "heartbeat": {
        const hb = normalizeHeartbeat(event.payload);
        if (!hb) break;
        const decision = noteProjection(hb.monitor_id, hb.projection_version);
        // A late observation can change a historical bucket even though it
        // cannot replace the current sample. Let chart subscribers reconcile.
        if (decision !== "stale") {
          for (const listener of listeners.get("heartbeat") ?? []) listener(hb);
        }
        if (
          !shouldApplyHeartbeat(
            decision,
            hb.time,
            heartbeats.get(hb.monitor_id)?.time,
          )
        )
          break;
        appendWsDebugEvent("heartbeat", hb.monitor_id);
        const next = new Map(heartbeats);
        next.set(hb.monitor_id, hb);
        heartbeats = next;
        lastHeartbeat = hb;
        heartbeatSeq += 1;
        // Keep monitor status in sync with the latest check result (skip paused).
        // A remote assignment publishes overall_status; that is the badge status.
        const pillStatus = hb.overall_status
          ? hb.overall_status
          : regionalVersions.has(hb.monitor_id)
            ? null
            : hb.status === "up" ||
                hb.status === "down" ||
                hb.status === "maintenance"
              ? hb.status
              : null;
        if (pillStatus) {
          const syncedStatus = pillStatus;
          monitors = monitors.map((m) =>
            m.id === hb.monitor_id &&
            m.active !== false &&
            m.status !== "paused"
              ? { ...m, status: syncedStatus }
              : m,
          );
        }
        break;
      }
      case "status.change": {
        const {
          monitor_id,
          status: newStatus,
          projection_version,
        } = event.payload as {
          monitor_id: number;
          status: string;
          projection_version?: number;
        };
        if (noteProjection(monitor_id, projection_version) === "stale") break;
        appendWsDebugEvent("status.change", monitor_id);
        // The last check of a monitor can still end after it was paused.
        monitors = monitors.map((m) =>
          m.id === monitor_id && m.active !== false
            ? { ...m, status: newStatus as Monitor["status"] }
            : m,
        );
        break;
      }
      case "condition.update": {
        const condition = normalizeCondition(event.payload);
        if (!condition) break;
        const next = new Map(conditions);
        next.set(conditionKey(condition), condition);
        conditions = next;
        conditionSeq += 1;
        appendWsDebugEvent("condition.update", condition.monitor_id);
        break;
      }
      case "condition.delete": {
        if (!event.payload || typeof event.payload !== "object") break;
        const value = event.payload as Record<string, unknown>;
        const monitorId = Number(
          value.monitor_id ?? value.MonitorID ?? value.monitorId,
        );
        const kind = String(value.kind ?? value.Kind ?? "") as ConditionKind;
        if (
          !Number.isFinite(monitorId) ||
          monitorId <= 0 ||
          (kind !== "session_pool" && kind !== "storage")
        ) {
          break;
        }
        const next = new Map(conditions);
        next.delete(conditionKey({ monitor_id: monitorId, kind }));
        conditions = next;
        conditionSeq += 1;
        appendWsDebugEvent("condition.delete", monitorId);
        break;
      }
      case "stats.update": {
        const s = event.payload as StatsUpdate;
        stats = {
          total: s.total ?? 0,
          up: s.up ?? 0,
          down: s.down ?? 0,
          pending: s.pending ?? 0,
        };
        void import("#lib/utils/favicon.svelte.js").then(
          ({ updateFaviconBadge }) => updateFaviconBadge(stats.down),
        );
        break;
      }
      default:
        // Unknown events are silently ignored for forward compatibility
        break;
    }
  }

  /** REST payloads omit live status; WS snapshots include it. */
  function withDefaultStatus(monitor: Monitor): Monitor {
    if (monitor.status) return monitor;
    return {
      ...monitor,
      status: monitor.active === false ? "paused" : "pending",
    };
  }

  /**
   * Apply a monitor snapshot. The WS `monitor.list` frame is authoritative and
   * always overwrites. REST hydration is first-paint only relative to WS: it
   * must not clobber a snapshot that already arrived over the socket, but it
   * MAY replace a cached first-paint so a stale sessionStorage list does not
   * stick after monitors were added or deleted.
   */
  function applyMonitorSnapshot(
    list: Monitor[],
    source: "ws" | "rest" | "cache" = "ws",
  ): void {
    if (source === "cache" && snapshotSource !== "none") return;
    if (source === "rest" && snapshotSource === "ws") return;
    if (source === "rest") {
      // REST rows carry no status: keep the ones already on screen.
      const shown = new Map(monitors.map((m) => [m.id, m.status]));
      list = list.map((m) =>
        m.active === false || m.status || !shown.has(m.id)
          ? m
          : { ...m, status: shown.get(m.id)! },
      );
    } else {
      hasLiveStatus = true;
    }
    monitors = list.map(withDefaultStatus);
    if (source === "ws") {
      const allowed = new Set(monitors.map((monitor) => monitor.id));
      heartbeats = new Map([...heartbeats].filter(([id]) => allowed.has(id)));
      conditions = new Map(
        [...conditions].filter(([, row]) => allowed.has(row.monitor_id)),
      );
      if (lastHeartbeat && !allowed.has(lastHeartbeat.monitor_id))
        lastHeartbeat = null;
    }
    hasMonitorSnapshot = true;
    snapshotSource = source;
    if (source === "cache") return;
    const token =
      typeof localStorage !== "undefined"
        ? localStorage.getItem("phoenix_jwt")
        : null;
    writeMonitorSnapshotCache(token, monitors);
  }

  /**
   * First paint must not depend on a single WS frame. If the hub is slow
   * building monitor.list — or drops it — GET /api/monitors still unblocks
   * the dashboard. Live heartbeats then patch status on the REST rows.
   *
   * Retries a couple of times: a canceled request (navigation, a reconnect
   * that aborted the previous fetch) must not leave the grid on skeleton
   * cards until monitor.list finishes.
   */
  function snapshotIsFromWs(): boolean {
    return snapshotSource === "ws";
  }

  async function hydrateMonitorsFromRest(): Promise<void> {
    if (snapshotIsFromWs()) return;
    for (let attempt = 0; attempt < 3; attempt++) {
      if (snapshotIsFromWs()) return;
      try {
        // Loading the module can fail like any other request.
        const { monitorsApi } = await import("#lib/api/monitors.js");
        const list = await monitorsApi.list();
        if (snapshotIsFromWs()) return;
        const rows = Array.isArray(list) ? list : [];
        applyMonitorSnapshot(rows, "rest");
        for (const m of rows) appendWsDebugEvent("monitor.list.rest", m.id);
        return;
      } catch {
        if (attempt < 2) {
          await new Promise((resolve) =>
            setTimeout(resolve, 400 * (attempt + 1)),
          );
        }
      }
    }
  }

  function restoreCachedSnapshot(): void {
    if (hasMonitorSnapshot) return;
    const token =
      typeof localStorage !== "undefined"
        ? localStorage.getItem("phoenix_jwt")
        : null;
    const cached = readMonitorSnapshotCache<Monitor>(token);
    if (!cached || cached.length === 0) return;
    applyMonitorSnapshot(cached, "cache");
  }

  function scheduleReconnect(): void {
    status = "reconnecting";
    if (reconnectTimer) clearTimeout(reconnectTimer);
    const delay = Math.min(1000 * 2 ** reconnectAttempt, 30_000);
    reconnectTimer = setTimeout(() => {
      reconnectAttempt++;
      lastError = `Reconnecting (attempt ${reconnectAttempt})`;
      connect();
    }, delay);
  }

  function socketIsLive(): boolean {
    return (
      status === "connecting" ||
      (ws !== null &&
        (ws.readyState === WebSocket.OPEN ||
          ws.readyState === WebSocket.CONNECTING))
    );
  }

  function openSocket(wsUrl: string, generation: number): void {
    if (generation !== connectGeneration) return;
    try {
      ws = new WebSocket(wsUrl);
      ws.binaryType = "arraybuffer";

      ws.onopen = () => {
        if (generation !== connectGeneration) return;
        status = "connected";
        connectionEpoch += 1;
        reconnectAttempt = 0;
        lastError = null;
      };

      ws.onmessage = (e: MessageEvent) => {
        if (generation !== connectGeneration) return;
        let event: WsEvent | null = null;

        if (e.data instanceof ArrayBuffer) {
          event = parseArrayBuffer(e.data);
        } else if (typeof e.data === "string") {
          try {
            event = JSON.parse(e.data) as WsEvent;
          } catch {
            return;
          }
        }

        if (event) handleEvent(event);
      };

      ws.onclose = (e: CloseEvent) => {
        if (generation !== connectGeneration) return;
        status = "disconnected";
        ws = null;
        projectionVersions.clear();
        regionalVersions.clear();
        invalidateNavigation();
        // 4001–4003 from the hub, plus 1008 from pre-fix servers: the JWT is
        // dead. Reconnecting with it loops 101 → close forever and the
        // dashboard never leaves "pending".
        if (isWsAuthFailure(e.code)) {
          localStorage.removeItem("phoenix_jwt");
          clearMonitorSnapshotCache();
          if (
            typeof window !== "undefined" &&
            !location.pathname.startsWith("/login")
          ) {
            location.href = "/login";
          }
          return;
        }
        if (e.code !== 1000 && e.code !== 1001) {
          // 1000 = normal close, 1001 = going away (page navigation)
          scheduleReconnect();
        }
      };

      ws.onerror = () => {
        lastError = "WebSocket connection error";
      };
    } catch (err) {
      status = "disconnected";
      lastError = err instanceof Error ? err.message : String(err);
      scheduleReconnect();
    }
  }

  async function openAuthenticatedSocket(
    wsUrl: string,
    generation: number,
  ): Promise<void> {
    try {
      // Browsers cannot attach an Authorization header to a WebSocket
      // handshake. Exchange the existing Bearer-authenticated request for a
      // short-lived, HttpOnly cookie scoped to /ws, then open the socket.
      await api.post<void>("/auth/ws-session");
    } catch {
      if (generation !== connectGeneration) return;
      status = "disconnected";
      lastError = "WebSocket authentication failed";
      // ApiClient removes rejected sessions and redirects on 401. Retry only
      // transient failures while the browser still has a session.
      if (localStorage.getItem("phoenix_jwt")) scheduleReconnect();
      return;
    }
    openSocket(wsUrl, generation);
  }

  function connect(url?: string): void {
    if (url) connectUrl = url;

    const auth = localStorage.getItem("phoenix_jwt");
    if (!auth) {
      disconnect();
      status = "disconnected";
      lastError = "No auth token";
      return; // do not connect without token
    }

    // Retry / layout remount used to call disconnect() here, which closed the
    // socket mid-monitor.list and aborted GET /api/monitors (context canceled).
    if (socketIsLive()) {
      if (snapshotSource !== "ws") void hydrateMonitorsFromRest();
      return;
    }

    disconnect();
    restoreCachedSnapshot();

    const wsUrl = getWebSocketUrl();
    const generation = ++connectGeneration;
    status = "connecting";
    lastError = null;

    // WS and REST now race in parallel. The old flow serialized the socket
    // behind a 2s REST race: when GET /api/monitors was slow, the hub's
    // monitor.list did not even begin connecting for seconds, so first paint
    // and live heartbeats were both delayed by the slowest of the two paths.
    // applyMonitorSnapshot's precedence (cache < rest < ws) keeps whichever
    // arrives first and lets the authoritative WS frame overwrite the REST
    // rows when it lands; hydrateMonitorsFromRest also aborts itself once a
    // WS snapshot has won.
    void hydrateMonitorsFromRest();
    void openAuthenticatedSocket(wsUrl, generation);
  }

  function disconnect(): void {
    connectGeneration += 1;
    if (reconnectTimer) {
      clearTimeout(reconnectTimer);
      reconnectTimer = null;
    }
    if (ws) {
      ws.onclose = null; // prevent reconnect on intentional close
      ws.close(1000);
      ws = null;
    }
    status = "disconnected";
  }

  function send(data: string | Record<string, unknown>): void {
    if (ws && ws.readyState === WebSocket.OPEN) {
      ws.send(typeof data === "string" ? data : JSON.stringify(data));
    }
  }

  /**
   * Apply a local monitor patch (e.g. optimistic pause/resume before WS catches
   * up). A REST row carries no status: it keeps the one on screen.
   */
  function patchMonitor(monitor: Monitor): void {
    const shown = monitors.find((x) => x.id === monitor.id);
    const patched =
      monitor.status ||
      monitor.active === false ||
      !shown ||
      shown.status === "paused"
        ? withDefaultStatus(monitor)
        : { ...monitor, status: shown.status };
    monitors = [...monitors.filter((x) => x.id !== monitor.id), patched];
  }

  // Read of conditionSeq. Callers that later applyConditionSnapshot (which
  // increments this) must untrack the read, or a $effect will refetch forever.
  function beginConditionSnapshot(): number {
    return conditionSeq;
  }

  /** Apply a REST snapshot only if no newer live update/delete arrived. */
  function applyConditionSnapshot(
    snapshot: MonitorCondition[] | null,
    startedAt: number,
    monitorId?: number,
  ): boolean {
    const next = applyConditionSnapshotToMap(
      conditions,
      snapshot,
      startedAt,
      conditionSeq,
      monitorId,
    );
    if (!next) return false;
    conditions = next;
    conditionSeq += 1;
    return true;
  }

  return {
    get status() {
      return status;
    },
    get isConnected() {
      return isConnected;
    },
    get monitors() {
      return monitors;
    },
    get hasMonitorSnapshot() {
      return hasMonitorSnapshot;
    },
    get hasLiveStatus() {
      return hasLiveStatus;
    },
    get heartbeats() {
      return heartbeats;
    },
    get heartbeatSeq() {
      return heartbeatSeq;
    },
    get lastHeartbeat() {
      return lastHeartbeat;
    },
    get conditions() {
      return conditions;
    },
    get conditionSeq() {
      return conditionSeq;
    },
    get connectionEpoch() {
      return connectionEpoch;
    },
    on,
    get reconnectAttempt() {
      return reconnectAttempt;
    },
    get lastError() {
      return lastError;
    },
    get stats() {
      return stats;
    },
    connect,
    disconnect,
    send,
    patchMonitor,
    beginConditionSnapshot,
    applyConditionSnapshot,
  };
}

/** Singleton WebSocket store — import and use anywhere. */
export const realtime = createWsStore();

/** E2E hook: inspect WS hydration without importing the module in Playwright. */
if (typeof globalThis !== "undefined") {
  (
    globalThis as typeof globalThis & {
      __phoenixRealtime?: typeof realtime;
    }
  ).__phoenixRealtime = realtime;
}
