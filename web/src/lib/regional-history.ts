// The Regional health row reads its badge from /health (current state) and its
// bar from the history endpoint. They come from different pipelines: current
// state can stay fresh while stored history stops (#192). The bar is stale
// when its newest beat is older than the row's observed_at by more than the
// freshness window the hub itself uses for that badge (fresh_until -
// observed_at), with a one-minute floor.

const MIN_WINDOW_MS = 60_000;

/** Whether a region's history bar lags its current observation. */
export function regionalHistoryStale(
  region: { observed_at: string | null; fresh_until: string | null },
  beats: ReadonlyArray<{ time: string }>,
): boolean {
  const observed = region.observed_at ? Date.parse(region.observed_at) : NaN;
  if (!Number.isFinite(observed)) return false;
  let newest = -Infinity;
  for (const beat of beats) {
    const at = Date.parse(beat.time);
    if (Number.isFinite(at) && at > newest) newest = at;
  }
  if (!Number.isFinite(newest)) return false;
  const freshUntil = region.fresh_until ? Date.parse(region.fresh_until) : NaN;
  const window = Number.isFinite(freshUntil)
    ? Math.max(freshUntil - observed, MIN_WINDOW_MS)
    : MIN_WINDOW_MS;
  return observed - newest > window;
}

/**
 * Why a region is failing now: the message of its newest check, while the
 * region is down or confirming a failure. Empty when the newest stored check
 * is not that failure, so an old reason is never shown as the current one.
 */
export function regionalFailureMessage(
  region: { status: string },
  beats: ReadonlyArray<{ time: string; status: string; message: string }>,
): string {
  if (region.status !== "down" && region.status !== "pending") return "";
  let newest: (typeof beats)[number] | undefined;
  for (const beat of beats) {
    if (!newest || Date.parse(beat.time) > Date.parse(newest.time))
      newest = beat;
  }
  return newest?.status === region.status ? newest.message : "";
}

/**
 * "http check DOWN: redirect failed" says "redirect failed" to a reader. Probes
 * before 0.7.0 stored only "http check DOWN", which says nothing: "".
 */
export function failureText(message: string): string {
  return message.replace(/^\S+ check DOWN(: |$)/i, "");
}
