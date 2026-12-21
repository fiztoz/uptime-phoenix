import { describe, expect, test } from "bun:test";
import {
  enrollmentActive,
  validOperationId,
  type AutomationEnrollment,
} from "./automation";

describe("automation helpers", () => {
  test("accepts only well-formed operation IDs", () => {
    expect(validOperationId("op_ABCDEFGHIJKLMNOPQRSTUVWXYZ")).toBe(true);
    expect(validOperationId("op_ABCDEFGHIJKLMNOPQRSTUVWXY")).toBe(false);
    expect(validOperationId("op_abcdefghijklmnopqrstuvwxyz")).toBe(false);
    expect(validOperationId("../enrollments")).toBe(false);
  });

  test("an enrollment ends when revoked or expired", () => {
    const now = new Date("2026-12-21T00:00:00Z");
    const base: AutomationEnrollment = {
      id: 1,
      key_id: 2,
      key_name: "bot",
      actions: ["monitor.create"],
      group_ids: [3],
      created_at: "2026-12-20T00:00:00Z",
      expires_at: "2026-12-22T00:00:00Z",
    };
    expect(enrollmentActive(base, now)).toBe(true);
    expect(
      enrollmentActive({ ...base, revoked_at: base.created_at }, now),
    ).toBe(false);
    expect(
      enrollmentActive({ ...base, expires_at: "2026-12-20T12:00:00Z" }, now),
    ).toBe(false);
  });
});
