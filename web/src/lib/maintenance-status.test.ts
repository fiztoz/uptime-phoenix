/// <reference types="bun-types" />
import { describe, expect, test } from "bun:test";
import { getMaintenanceScheduleState } from "./maintenance-status";

describe("getMaintenanceScheduleState", () => {
  const now = Date.parse("2026-12-30T08:00:00Z");

  test("returns disabled when active flag is false", () => {
    expect(
      getMaintenanceScheduleState(
        {
          active: false,
          strategy: "single",
          start_date: "2026-12-30T07:00:00Z",
          end_date: "2026-12-30T09:00:00Z",
        },
        now,
      ),
    ).toBe("disabled");
  });

  test("returns recurring for enabled cron windows", () => {
    expect(
      getMaintenanceScheduleState({ active: true, strategy: "cron" }, now),
    ).toBe("recurring");
  });

  test("distinguishes scheduled, in_progress, and ended single windows", () => {
    expect(
      getMaintenanceScheduleState(
        {
          active: true,
          strategy: "single",
          start_date: "2026-12-31T08:00:00Z",
          end_date: "2026-12-31T10:00:00Z",
        },
        now,
      ),
    ).toBe("scheduled");

    expect(
      getMaintenanceScheduleState(
        {
          active: true,
          strategy: "single",
          start_date: "2026-12-30T07:00:00Z",
          end_date: "2026-12-30T09:00:00Z",
        },
        now,
      ),
    ).toBe("in_progress");

    expect(
      getMaintenanceScheduleState(
        {
          active: true,
          strategy: "single",
          start_date: "2026-10-30T07:00:00Z",
          end_date: "2026-10-30T09:00:00Z",
        },
        now,
      ),
    ).toBe("ended");
  });
});
