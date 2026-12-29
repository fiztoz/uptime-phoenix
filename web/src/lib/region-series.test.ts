import { describe, expect, it } from "bun:test";
import {
  orderRegions,
  readingsAt,
  regionAverage,
  regionColor,
  regionSeries,
  splitAtGaps,
} from "./region-series.js";

const at = (minute: number) =>
  new Date(Date.UTC(2026, 11, 29, 0, minute)).toISOString();
const chart = (minutes: number[], down: Array<[number, number]> = []) => ({
  buckets: minutes.map((minute) => ({
    time: at(minute),
    min: minute,
    avg: minute * 10,
    max: minute * 20,
  })),
  downtime_intervals: down.map(([start, end]) => ({
    start: at(start),
    end: at(end),
  })),
  unknown_intervals: [],
});
const region = (id: string, index: number) => ({
  id,
  name: id,
  color: regionColor(index),
});

describe("region series", () => {
  it("puts Local first and keeps the order of the others", () => {
    const rows = [{ probe_id: "b" }, { probe_id: "local" }, { probe_id: "a" }];
    expect(orderRegions(rows).map((row) => row.probe_id)).toEqual([
      "local",
      "b",
      "a",
    ]);
  });

  it("breaks a line where checks are missing, not at every slow check", () => {
    const { points } = regionSeries(
      region("a", 0),
      chart([0, 5, 10, 20, 50, 55]),
    );
    expect(
      splitAtGaps(points!).map((part) => part.map((point) => point.value)),
    ).toEqual([
      [0, 50, 100, 200],
      [500, 550],
    ]);
    expect(splitAtGaps([])).toEqual([]);
    // The same short gap breaks the line when the region was down in it.
    expect(
      splitAtGaps(points!, [
        { start: Date.parse(at(12)), end: Date.parse(at(18)) },
      ]).length,
    ).toBe(3);
  });

  it("reads every region at one time, and says which one was down", () => {
    const local = regionSeries(region("local", 0), chart([0, 5, 10]));
    const edge = regionSeries(region("edge", 1), chart([0, 10], [[5, 10]]));
    const failed = regionSeries(region("failed", 2), null);
    const read = (minute: number) =>
      readingsAt(new Date(at(minute)), [local, edge, failed]).map((row) => [
        row.value,
        row.down,
      ]);
    expect(read(5)).toEqual([
      [50, false],
      [null, true],
      [null, false],
    ]);
    expect(read(10)).toEqual([
      [100, false],
      [100, false],
      [null, false],
    ]);
    expect([local, edge, failed].map(regionAverage)).toEqual([50, 50, null]);
  });
});
