import type { MaintenanceWindow } from "#lib/api/maintenance.js";

export type MaintenanceScheduleState =
  "disabled" | "recurring" | "scheduled" | "in_progress" | "ended";

/** Derives honest schedule state instead of showing green "Active" for past windows. */
export function getMaintenanceScheduleState(
  window: Pick<MaintenanceWindow, "active" | "strategy"> &
    Partial<Pick<MaintenanceWindow, "start_date" | "end_date">>,
  nowMs: number = Date.now(),
): MaintenanceScheduleState {
  if (!window.active) return "disabled";
  if (window.strategy === "cron") return "recurring";

  const startMs = window.start_date
    ? Date.parse(window.start_date)
    : Number.NaN;
  const endMs = window.end_date ? Date.parse(window.end_date) : Number.NaN;

  if (Number.isFinite(endMs) && nowMs > endMs) return "ended";
  if (Number.isFinite(startMs) && nowMs < startMs) return "scheduled";
  if (Number.isFinite(startMs) || Number.isFinite(endMs)) return "in_progress";
  return "scheduled";
}
