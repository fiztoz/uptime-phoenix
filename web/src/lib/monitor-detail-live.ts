/**
 * Pure helpers that merge one live WS heartbeat into the monitor detail
 * page's Status History and timeline streams. Unit-tested in isolation.
 */
import { compareHeartbeatTime } from "./monitor-detail-state";
import type { Heartbeat } from "#lib/monitor-types.js";

/** Status History table keeps at most this many transition rows. */
const STATUS_HISTORY_MAX = 100;
/** The timeline strip keeps at most this many segments. */
const TIMELINE_MAX = 60;

/** Outcome of one detail-page request, kept apart from an empty answer. */
export type Settled<T> = { ok: true; value: T } | { ok: false };

/**
 * Resolve a request to its outcome without throwing, so a failed history,
 * chart or stats load can be told apart from an empty one (GitHub #193).
 */
export async function settle<T>(request: Promise<T>): Promise<Settled<T>> {
  try {
    return { ok: true, value: await request };
  } catch {
    return { ok: false };
  }
}

export interface LiveMergeOptions {
  /** The stream's last API load failed: its emptiness is not "no data". */
  loadFailed?: boolean;
}

/**
 * Merge a live heartbeat into the Status History rows (newest first). The
 * table lists status *changes*: a new row is prepended only when the status
 * differs from `lastKnownStatus`; an empty table is seeded with the beat
 * unless its load failed.
 */
export function mergeLiveStatusHistory(
  history: Heartbeat[],
  entry: Heartbeat,
  lastKnownStatus: string | null,
  options: LiveMergeOptions = {},
): Heartbeat[] {
  // After a failed load the table shows an error; one live row under it
  // would read as the monitor's whole history (GitHub #193).
  if (options.loadFailed && history.length === 0) return history;
  const latest = history[0];
  if (latest && compareHeartbeatTime(entry.time, latest.time) < 0)
    return history;
  if (lastKnownStatus !== null && lastKnownStatus !== entry.status) {
    // A corrected live transition at the same instant supersedes the synthetic
    // row. Keep timestamp-tied persisted rows, which may have distinct IDs.
    if (
      latest &&
      latest.id < 0 &&
      compareHeartbeatTime(entry.time, latest.time) === 0
    ) {
      return latest.status === entry.status
        ? history
        : [entry, ...history.slice(1)];
    }
    // Status transition — prepend a new history row.
    if (history.some((h) => h.time === entry.time && h.status === entry.status))
      return history;
    return [entry, ...history].slice(0, STATUS_HISTORY_MAX);
  }
  // Same status: the leading row is the transition that started this status.
  // Its time and message describe that change, not the latest check, so a
  // live beat leaves it as-is (GitHub #197). Overwriting it also fought the
  // server row that refreshOverallHistory puts back.
  if (history.length === 0) return [entry];
  return history;
}

/**
 * Merge a live heartbeat into the timeline strip (oldest first): append it
 * when it is newer than the latest segment (for overall intervals, only when
 * the status changes); an empty strip is seeded with it unless its load
 * failed.
 */
export function mergeLiveTimeline(
  timeline: Heartbeat[],
  entry: Heartbeat,
  options: LiveMergeOptions = {},
): Heartbeat[] {
  if (timeline.length === 0) {
    // A failed load is not "no checks yet": seeding it drew one full-width
    // bar captioned "1 checks" over a backend error (GitHub #193).
    return options.loadFailed ? timeline : [entry];
  }
  const latest = timeline[timeline.length - 1];
  const order = compareHeartbeatTime(entry.time, latest.time);
  if (order === 0) {
    if (latest.scope === "overall" && entry.scope !== "overall")
      return timeline;
    if (
      latest.status === entry.status &&
      latest.ping === entry.ping &&
      latest.message === entry.message &&
      latest.scope === entry.scope
    )
      return timeline;
    return [
      ...timeline.slice(0, -1),
      { ...entry, id: latest.id, important: latest.important },
    ];
  }
  // Overall rows are intervals, not checks: a beat with the latest
  // interval's status only extends it (it runs until now). Appending one row
  // per beat split the interval and, at 60 rows, pushed the day's history
  // off the strip (GitHub #194).
  if (
    (entry.scope === "overall" || latest.scope === "overall") &&
    entry.status === latest.status
  )
    return timeline;
  if (order > 0) return [...timeline, entry].slice(-TIMELINE_MAX);
  return timeline;
}
