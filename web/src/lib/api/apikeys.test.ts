import { expect, test } from "bun:test";
import { availableKeyScopes, validSelfServiceExpiry } from "./apikeys";
import { normalizeExtensions } from "./extensions";

test("self-service scopes follow the current catalog level", () => {
  const catalog = normalizeExtensions([
    { id: "view", title: "Viewer", path: "/view", level: "view" },
    { id: "logs", title: "Logs", path: "/logs", level: "read" },
    { id: "events", title: "Events", path: "/events", level: "write" },
    { id: "legacy", title: "Legacy", path: "/legacy" },
    { id: "unknown", title: "Unknown", path: "/unknown", level: "other" },
  ]);
  expect(availableKeyScopes(false, catalog)).toEqual([
    "read",
    "mcp",
    "mcp:read",
    "ext:logs",
    "ext:logs:read",
    "ext:events",
    "ext:events:read",
  ]);
  expect(availableKeyScopes(true, [])).toEqual([
    "read",
    "mcp",
    "mcp:read",
    "write",
    "metrics",
    "ext:*",
    "regional:read",
  ]);
});

test("self-service expiry is required, in the future and within the configured lifetime", () => {
  const now = Date.parse("2026-03-28T12:34:00Z");
  for (const expiry of [
    "",
    "invalid",
    "2026-03-28T12:34:00Z",
    "2026-04-04T12:34:01Z",
  ]) {
    expect(validSelfServiceExpiry(expiry, 7, now)).toBe(false);
  }
  expect(validSelfServiceExpiry("2026-03-28T12:34:01Z", 7, now)).toBe(true);
  expect(validSelfServiceExpiry("2026-04-04T12:34:00Z", 7, now)).toBe(true);
});
