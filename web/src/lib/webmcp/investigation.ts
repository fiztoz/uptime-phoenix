// Only reviewed data may leave the page. A new backend field or a new free-form
// error must not automatically become visible to a browser assistant.
const statuses = ["up", "down", "pending", "maintenance", "unknown"] as const;
type Status = (typeof statuses)[number];
const gapCodes = new Set([
  "no_local_observations",
  "policy_history_incomplete",
  "alerts_unavailable",
  "overall_alerts_unavailable",
  "maintenance_unavailable",
]);

interface Observation {
  time: string;
  status: Status;
  end?: string;
  ping_ms?: number;
}

function record(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null && !Array.isArray(value);
}

function timestamp(value: unknown): value is string {
  return (
    typeof value === "string" &&
    /^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(?:\.\d{1,9})?Z$/.test(value) &&
    Number.isFinite(Date.parse(value))
  );
}

function nullableBool(value: unknown): value is boolean | null {
  return value === null || typeof value === "boolean";
}

export function projectInvestigation(raw: unknown) {
  if (!record(raw)) return null;
  const {
    monitor_id,
    as_of,
    window,
    scope,
    current,
    coverage,
    observations,
    truncated,
  } = raw;
  if (
    typeof monitor_id !== "number" ||
    !Number.isSafeInteger(monitor_id) ||
    monitor_id < 1 ||
    !timestamp(as_of) ||
    !record(window) ||
    !timestamp(window.from) ||
    !timestamp(window.to) ||
    (scope !== "local" && scope !== "overall") ||
    !record(current) ||
    typeof current.paused !== "boolean" ||
    !nullableBool(current.maintenance_active) ||
    !nullableBool(current.open_alert) ||
    !record(coverage) ||
    typeof coverage.complete !== "boolean" ||
    !Array.isArray(coverage.gaps) ||
    coverage.gaps.length > gapCodes.size ||
    new Set(coverage.gaps).size !== coverage.gaps.length ||
    !coverage.gaps.every(
      (v): v is string => typeof v === "string" && gapCodes.has(v),
    ) ||
    !Array.isArray(observations) ||
    observations.length > 100 ||
    typeof truncated !== "boolean"
  )
    return null;
  const rows: Observation[] = [];
  for (const row of observations) {
    if (!record(row) || !timestamp(row.time)) return null;
    const status = statuses.find((s) => row.status === s);
    if (!status) return null;
    const obs: Observation = { time: row.time, status };
    if (scope === "overall") {
      if (!timestamp(row.end)) return null;
      obs.end = row.end;
    } else if (row.ping_ms !== undefined) {
      if (
        typeof row.ping_ms !== "number" ||
        !Number.isSafeInteger(row.ping_ms) ||
        row.ping_ms < 1
      )
        return null;
      obs.ping_ms = row.ping_ms;
    }
    rows.push(obs);
  }
  return {
    monitor_id,
    as_of,
    scope,
    truncated,
    window: { from: window.from, to: window.to },
    current: {
      paused: current.paused,
      maintenance_active: current.maintenance_active,
      open_alert: current.open_alert,
    },
    coverage: { complete: coverage.complete, gaps: [...coverage.gaps] },
    observations: rows,
  };
}

export type InvestigationSnapshot = NonNullable<
  ReturnType<typeof projectInvestigation>
>;
