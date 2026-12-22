import type { Heartbeat } from "#lib/monitor-types.js";

// An overall row (a monitor with remote probes) carries a reason code or the
// regions that were down instead of a checker's message (#381). The API names
// the codes in internal/core/services/regional_health.go and overall_history.go.

/** Translated texts, passed in so this module needs no compiled messages. */
export interface OverallReasonTexts {
  downIn: (inputs: { regions: string }) => string;
  codes: Record<OverallReasonCode, () => string>;
}

export type OverallReasonCode =
  | "regional_down"
  | "unconfirmed_checks"
  | "incomplete_evidence"
  | "no_active_assignments"
  | "missing_assignment_history";

/** The text to show for a heartbeat row, or "" when it has none. */
export function heartbeatMessage(
  hb: Pick<Heartbeat, "message" | "scope" | "failing_regions">,
  texts: OverallReasonTexts,
): string {
  if (hb.scope !== "overall") return hb.message ?? "";
  if (hb.failing_regions?.length) {
    return texts.downIn({
      regions: hb.failing_regions
        .map((region) => {
          const name = region.name || region.probe_id;
          return region.message ? `${name} (${region.message})` : name;
        })
        .join(", "),
    });
  }
  const code = hb.message as OverallReasonCode;
  // An unknown code from a newer server is still better than a dash.
  return Object.hasOwn(texts.codes, code)
    ? texts.codes[code]()
    : (hb.message ?? "");
}
