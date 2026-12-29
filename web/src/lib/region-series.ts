// Response times of several regions on one chart. Buckets start on the same
// clock in every region, so their times line up.
import type { RegionalChartPayload } from "#lib/api/regional.js";

/** The palette has five colours that stay apart for colour-blind readers. */
export const MAX_REGION_LINES = 5;

/** Fixed per region: selecting or losing one never repaints the others. */
export function regionColor(index: number): string {
  return index < MAX_REGION_LINES
    ? `var(--color-series-${index + 1})`
    : "var(--color-muted-foreground)";
}

/** Local first, then the order of assignment. */
export function orderRegions<T extends { probe_id: string }>(rows: T[]): T[] {
  return [
    ...rows.filter((row) => row.probe_id === "local"),
    ...rows.filter((row) => row.probe_id !== "local"),
  ];
}

export interface RegionPoint {
  time: Date;
  value: number;
}

export interface RegionSeries {
  id: string;
  name: string;
  color: string;
  /** Null when this region's chart could not be loaded. */
  points: RegionPoint[] | null;
  down: Array<{ start: number; end: number }>;
  /** Its chart has not arrived yet. */
  loading?: boolean;
}

export function regionSeries(
  region: { id: string; name: string; color: string },
  chart: RegionalChartPayload | null,
): RegionSeries {
  return {
    ...region,
    points:
      chart?.buckets
        .map((bucket) => ({ time: new Date(bucket.time), value: bucket.avg }))
        .filter((point) => Number.isFinite(point.time.getTime()))
        .sort((a, b) => a.time.getTime() - b.time.getTime()) ?? null,
    down: (chart?.downtime_intervals ?? []).map((interval) => ({
      start: Date.parse(interval.start),
      end: Date.parse(interval.end),
    })),
  };
}

/** Mean of the drawn values, or null without any. */
export function regionAverage(series: RegionSeries): number | null {
  if (!series.points?.length) return null;
  const sum = series.points.reduce((total, point) => total + point.value, 0);
  return Math.round(sum / series.points.length);
}

/**
 * Splits a line where checks are missing, so it never suggests values nobody
 * measured: at a gap of more than 2.5 times the usual distance between points,
 * and at any longer than usual gap the region was down in.
 */
export function splitAtGaps(
  points: RegionPoint[],
  down: RegionSeries["down"] = [],
): RegionPoint[][] {
  if (points.length < 2) return points.length ? [points] : [];
  const gaps = points
    .slice(1)
    .map((point, i) => point.time.getTime() - points[i].time.getTime());
  const usual = [...gaps].sort((a, b) => a - b)[Math.floor(gaps.length / 2)];
  const parts: RegionPoint[][] = [[points[0]]];
  for (let i = 1; i < points.length; i++) {
    const from = points[i - 1].time.getTime();
    const wasDown = down.some(
      (span) => span.start < from + gaps[i - 1] && span.end > from,
    );
    if (gaps[i - 1] > usual * (wasDown ? 1.5 : 2.5)) parts.push([]);
    parts[parts.length - 1].push(points[i]);
  }
  return parts;
}

export interface RegionReading {
  series: RegionSeries;
  value: number | null;
  down: boolean;
}

/** What every region measured at one bucket time. */
export function readingsAt(
  time: Date,
  regions: RegionSeries[],
): RegionReading[] {
  const at = time.getTime();
  return regions.map((series) => ({
    series,
    value:
      series.points?.find((point) => point.time.getTime() === at)?.value ??
      null,
    down: series.down.some((span) => at >= span.start && at < span.end),
  }));
}
