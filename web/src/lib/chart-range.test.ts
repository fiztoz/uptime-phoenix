import { describe, expect, test } from "bun:test";
import {
  formatChartInput,
  maxChartSpan,
  parseChartInput,
  readChartRange,
  writeChartRange,
} from "./chart-range.js";

describe("chart links", () => {
  test("retains the exact absolute instants across midnight and URL roundtrips", () => {
    const url = new URL(
      "https://example.test/monitors/1?source=west&hours=3&unrelated=value",
    );
    const from = "2024-12-31T23:59:59.900Z";
    const to = "2025-01-01T00:00:00.001Z";
    writeChartRange(url, { from, to }, "utc");
    expect(readChartRange(url.searchParams)).toEqual({ from, to });
    expect(url.searchParams.get("source")).toBe("west");
    expect(url.searchParams.get("unrelated")).toBe("value");
    writeChartRange(url, { hours: 168 }, "local");
    expect([...url.searchParams.keys()].sort()).toEqual([
      "hours",
      "source",
      "tz",
      "unrelated",
    ]);
    expect(readChartRange(url.searchParams)).toEqual({ hours: 168 });
  });

  test("normalizes offset timestamps and rejects ambiguous, invalid or excessive links", () => {
    const from = "2026-03-01T10:30:00+07:00";
    const to = "2026-03-02T03:30:00Z";
    const read = (query: Record<string, string>) =>
      readChartRange(new URLSearchParams(query));
    expect(read({ from, to })).toEqual({
      from: "2026-03-01T03:30:00.000Z",
      to: "2026-03-02T03:30:00.000Z",
    });
    for (const invalid of [
      { from },
      { to },
      { from, to, hours: "3" },
      { from: to, to },
      { from: to, to: from },
      { from: "2026-02-30T00:00:00Z", to },
      { from: "2026-03-01T00:00:00", to },
      { hours: "2" },
    ]) {
      expect(read(invalid as Record<string, string>)).toBeNull();
    }
    expect(readChartRange(new URLSearchParams("hours=1&hours=3"))).toBeNull();
    const start = "2025-01-01T00:00:00Z";
    const limit = Date.parse(start) + maxChartSpan;
    expect(
      read({ from: start, to: new Date(limit).toISOString() }),
    ).not.toBeNull();
    expect(
      read({ from: start, to: new Date(limit + 1).toISOString() }),
    ).toBeNull();
  });

  test("local fields reject both sides of a DST discontinuity and UTC can name either repeated hour", () => {
    const old = process.env.TZ;
    try {
      process.env.TZ = "America/New_York";
      expect(parseChartInput("2025-03-09T02:30", "local")).toBeNull();
      expect(parseChartInput("2025-11-02T01:30", "local")).toBeNull();
      for (const value of ["2025-11-02T05:30", "2025-11-02T06:30"]) {
        const date = parseChartInput(value, "utc")!;
        expect(formatChartInput(date, "local")).toBe("2025-11-02T01:30:00.000");
        expect(formatChartInput(date, "utc")).toBe(value + ":00.000");
      }
      const start = parseChartInput("2025-03-09T00:00", "local")!;
      const end = parseChartInput("2025-03-10T00:00", "local")!;
      expect(+end - +start).toBe(23 * 3_600_000);
    } finally {
      if (old === undefined) delete process.env.TZ;
      else process.env.TZ = old;
    }
  });
});
