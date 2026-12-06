export type ChartRange = { hours: number } | { from: string; to: string };
export type ChartZone = "local" | "utc";

export interface ChartCoverage {
  first_at: string | null;
  last_at: string | null;
  runs_truncated: boolean;
}

export const chartPresets = [1, 3, 6, 24, 168];
export const maxChartSpan = 30 * 24 * 60 * 60 * 1000;

export function rangeKey(range: ChartRange | null): string {
  if (!range) return "invalid";
  return "hours" in range ? String(range.hours) : range.from + "/" + range.to;
}

export function isValidSpan(start: Date, end: Date): boolean {
  const span = end.getTime() - start.getTime();
  return span > 0 && span <= maxChartSpan;
}

// datetime-local has no offset. Reject normalized calendar dates, DST gaps and
// repeated hours instead of silently selecting a different instant.
export function formatChartInput(date: Date, zone: ChartZone): string {
  const offset = zone === "local" ? date.getTimezoneOffset() * 60_000 : 0;
  return new Date(date.getTime() - offset).toISOString().slice(0, -1);
}

export function parseChartInput(value: string, zone: ChartZone): Date | null {
  if (!/^\d{4}-\d\d-\d\dT\d\d:\d\d(?::\d\d(?:\.\d{1,3})?)?$/.test(value))
    return null;
  const normalized =
    value +
    (value.length === 16
      ? ":00.000"
      : value.length === 19
        ? ".000"
        : "0".repeat(23 - value.length));
  const date = new Date(value + (zone === "utc" ? "Z" : ""));
  if (!Number.isFinite(+date) || formatChartInput(date, zone) !== normalized)
    return null;
  if (zone === "local") {
    for (const day of [-1, 1]) {
      const otherOffset = new Date(
        +date + day * 86_400_000,
      ).getTimezoneOffset();
      const delta = (otherOffset - date.getTimezoneOffset()) * 60_000;
      if (
        delta &&
        formatChartInput(new Date(+date + delta), zone) === normalized
      )
        return null;
    }
  }
  return date;
}

function readInstant(value: string | null): Date | null {
  if (!value) return null;
  const match =
    /^(\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(?:\.\d{1,3})?)(Z|[+-]\d\d:\d\d)$/.exec(
      value,
    );
  if (!match || !parseChartInput(match[1], "utc")) return null;
  const date = new Date(value);
  return Number.isFinite(+date) ? date : null;
}

export function readChartRange(
  params: Pick<URLSearchParams, "get" | "has" | "getAll">,
): ChartRange | null {
  if (["from", "to", "hours"].some((key) => params.getAll(key).length > 1))
    return null;
  if (params.has("from") || params.has("to")) {
    const from = readInstant(params.get("from"));
    const to = readInstant(params.get("to"));
    if (params.has("hours") || !from || !to || !isValidSpan(from, to))
      return null;
    return { from: from.toISOString(), to: to.toISOString() };
  }
  const raw = params.get("hours") ?? "24";
  const hours = chartPresets.find((preset) => String(preset) === raw);
  return hours === undefined ? null : { hours };
}

export function writeChartRange(url: URL, range: ChartRange, zone: ChartZone) {
  for (const key of ["hours", "from", "to"]) url.searchParams.delete(key);
  for (const [key, value] of Object.entries(range))
    url.searchParams.set(key, String(value));
  url.searchParams.set("tz", zone);
}
