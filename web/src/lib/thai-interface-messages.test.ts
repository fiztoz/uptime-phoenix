import { describe, expect, test } from "bun:test";
import en from "../../messages/en.json";
import th from "../../messages/th.json";

// These texts shipped in English only with the admin redesign (#445).
const keys = [
  "monitor_form_interval_min",
  "monitor_form_timeout_min",
  "alerts_message_show_more",
  "alerts_message_show_less",
  "probes_toast_status_updated",
  "probes_toast_enrollment_started",
  "probes_toast_rotation_started",
  "probes_toast_reset_requested",
  "probes_toast_deleted",
  "settings_nav_automation_keys",
  "monitor_detail_clone_credentials_forbidden",
  "status_page_health_no_services",
  "status_page_health_empty_title",
  "status_page_health_empty_subtitle",
  "status_page_health_unknown_title",
  "status_page_health_unknown_subtitle",
] as const;

describe("admin redesign messages", () => {
  test.each(keys)("%s has a Thai translation", (key) => {
    expect(en[key]).toBeTruthy();
    expect(th[key]).toMatch(/[\u0E00-\u0E7F]/);
  });
});

// Saving a probe used to reuse the monitor form's message.
test("the message for a saved probe is about the probe", () => {
  expect(en.probes_toast_updated).toBe("Probe updated");
  expect(th.probes_toast_updated).toBe("อัปเดตโพรบแล้ว");
});
