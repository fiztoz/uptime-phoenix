import * as m from "#lib/paraglide/messages.js";
import type { OverallReasonTexts } from "./heartbeat-message.js";

/** Overall reasons in the current language. */
export const overallReasonTexts: OverallReasonTexts = {
  downIn: m.monitor_reason_down_in,
  codes: {
    regional_down: m.monitor_reason_regional_down,
    unconfirmed_checks: m.monitor_reason_unconfirmed_checks,
    incomplete_evidence: m.monitor_reason_incomplete_evidence,
    no_active_assignments: m.monitor_reason_no_active_assignments,
    missing_assignment_history: m.monitor_reason_missing_assignment_history,
  },
};
