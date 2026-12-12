import { api } from "./client";

/** Fetch the default evidence window. Validate the wire response before sharing it. */
export function fetchInvestigation(monitorId: number, signal: AbortSignal) {
  return api.get<unknown>(
    `/automation/v1/monitors/${monitorId}/investigation`,
    undefined,
    signal,
  );
}
