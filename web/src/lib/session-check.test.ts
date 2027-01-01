/// <reference types="bun-types" />
import { expect, test } from "bun:test";
import { endsSession, untilAnswered } from "./session-check";

test("only a 401 ends the session", () => {
  expect(
    endsSession({ message: "invalid or expired token", status: 401 }),
  ).toBe(true);
  expect(endsSession({ message: "HTTP 502", status: 502 })).toBe(false);
  expect(endsSession({ message: "HTTP 503", status: 503 })).toBe(false);
  expect(endsSession(new TypeError("Failed to fetch"))).toBe(false);
});

test("the check is repeated with growing waits until the hub answers", async () => {
  const waits: number[] = [];
  let asked = 0;
  const answered = await untilAnswered(async () => ++asked === 7, {
    cancelled: () => false,
    wait: async (ms) => void waits.push(ms),
  });
  expect(answered).toBe(true);
  expect(waits).toEqual([1_000, 2_000, 4_000, 8_000, 10_000, 10_000]);
});

test("leaving the page stops the check", async () => {
  let left = false;
  let asked = 0;
  const answered = await untilAnswered(async () => ++asked > 100, {
    cancelled: () => left,
    onWait: () => (left = true),
    wait: async () => {},
  });
  expect(answered).toBe(false);
  expect(asked).toBe(1);
});
