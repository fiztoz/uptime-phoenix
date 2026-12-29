import { expect, test } from "bun:test";
import {
  appendBounded,
  WS_DEBUG_LOG_LIMIT,
  type WsDebugEvent,
} from "./ws-debug-log";

test("the debug log keeps only the newest events, in order", () => {
  const log: WsDebugEvent[] = [];
  const total = WS_DEBUG_LOG_LIMIT * 3 + 7;
  for (let id = 1; id <= total; id++)
    appendBounded(log, { type: "heartbeat", monitorId: id, at: "" });
  expect(log.length).toBe(WS_DEBUG_LOG_LIMIT);
  expect(log[0].monitorId).toBe(total - WS_DEBUG_LOG_LIMIT + 1);
  expect(log.at(-1)?.monitorId).toBe(total);
});

test("a log that is already over the limit is cut on the next event", () => {
  const log = [1, 2, 3, 4].map((id) => ({
    type: "heartbeat",
    monitorId: id,
    at: "",
  }));
  appendBounded(log, { type: "heartbeat", monitorId: 5, at: "" }, 2);
  expect(log.map((event) => event.monitorId)).toEqual([4, 5]);
});
