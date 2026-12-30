/// <reference types="bun-types" />
import { describe, expect, test } from "bun:test";
import { hasOpenNestedOverlay } from "./modalFocus";

describe("hasOpenNestedOverlay", () => {
  test("detects open bits-ui selects, popovers, and listboxes", () => {
    for (const selector of [
      '[data-select-content][data-state="open"]',
      '[data-popover-content][data-state="open"]',
      '[role="listbox"]',
    ]) {
      const root = {
        querySelector: (s: string) =>
          s.includes(selector) ? ({} as Element) : null,
      } as unknown as ParentNode;
      expect(hasOpenNestedOverlay(root)).toBe(true);
    }

    const empty = {
      querySelector: () => null,
    } as unknown as ParentNode;
    expect(hasOpenNestedOverlay(empty)).toBe(false);
  });
});
