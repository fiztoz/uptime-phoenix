import { describe, expect, test } from "bun:test";
import en from "../../messages/en.json";
import th from "../../messages/th.json";
import {
  heartbeatMessage,
  type OverallReasonCode,
  type OverallReasonTexts,
} from "./heartbeat-message";

const codes: OverallReasonCode[] = [
  "regional_down",
  "unconfirmed_checks",
  "incomplete_evidence",
  "no_active_assignments",
  "missing_assignment_history",
];

function textsFrom(messages: Record<string, unknown>): OverallReasonTexts {
  const text = (key: string) => String(messages[`monitor_reason_${key}`]);
  return {
    downIn: ({ regions }) => text("down_in").replace("{regions}", regions),
    codes: Object.fromEntries(
      codes.map((code) => [code, () => text(code)]),
    ) as OverallReasonTexts["codes"],
  };
}

const english = textsFrom(en);
const overall = (message: string) => ({ message, scope: "overall" as const });

// GitHub #381: Down rows showed a dash and Pending rows a raw code.
describe("overall status history messages", () => {
  test("a Down row names its regions and their reasons", () => {
    const row = {
      ...overall("Down in Bangkok (http check DOWN: timed out), p2"),
      failing_regions: [
        {
          probe_id: "p1",
          name: "Bangkok",
          message: "http check DOWN: timed out",
        },
        { probe_id: "p2", name: "", message: "" },
      ],
    };
    expect(heartbeatMessage(row, english)).toBe(
      "Down in Bangkok (http check DOWN: timed out), p2",
    );
    expect(heartbeatMessage(row, textsFrom(th))).toContain(
      "Bangkok (http check DOWN: timed out), p2",
    );
  });

  test("every reason code reads as text in both languages", () => {
    for (const texts of [english, textsFrom(th)])
      for (const code of codes) {
        const text = heartbeatMessage(overall(code), texts);
        expect(text).not.toBe("undefined");
        expect(text).not.toContain("_");
        expect(text.length).toBeGreaterThan(0);
      }
  });

  test("an unknown code is shown as it is", () => {
    expect(heartbeatMessage(overall("new_code"), english)).toBe("new_code");
    expect(heartbeatMessage(overall("toString"), english)).toBe("toString");
    expect(heartbeatMessage(overall(""), english)).toBe("");
  });

  test("a measured row keeps the checker's message", () => {
    expect(
      heartbeatMessage(
        { message: "unconfirmed_checks", scope: "local" },
        english,
      ),
    ).toBe("unconfirmed_checks");
    expect(heartbeatMessage({ message: "200 - OK" }, english)).toBe("200 - OK");
  });
});
