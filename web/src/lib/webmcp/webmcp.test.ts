import { expect, test } from "bun:test";
import { projectInvestigation } from "./investigation.js";
import {
  eligibleContext,
  registerInvestigationTool,
  type WebMcpTool,
  type ModelContextLike,
} from "./registration.js";

const evidence = {
  monitor_id: 42,
  as_of: "2026-12-10T03:00:05Z",
  window: { from: "2026-12-10T02:00:00Z", to: "2026-12-10T03:00:00Z" },
  scope: "local",
  current: { paused: false, maintenance_active: true, open_alert: null },
  observations: [
    { time: "2026-12-10T02:04:11Z", status: "down" as const, ping_ms: 12 },
  ],
  coverage: { complete: false, gaps: ["alerts_unavailable"] },
  truncated: false,
};

function fixture(
  fetchInvestigation: (
    id: number,
    signal: AbortSignal,
  ) => Promise<unknown> = async () => evidence,
) {
  let tool: WebMcpTool | undefined;
  let signal: AbortSignal | undefined;
  let current = true;
  const controller = new AbortController();
  const modelContext: ModelContextLike = {
    async registerTool(t, options) {
      tool = t;
      signal = options.signal;
    },
  };
  const options = {
    modelContext,
    monitorId: 42,
    description: "Read this monitor",
    signal: controller.signal,
    isCurrent: () => current,
    fetchInvestigation,
  };
  return {
    options,
    controller,
    invalidate() {
      current = false;
    },
    get signal() {
      return signal;
    },
    async start() {
      expect(await registerInvestigationTool(options)).toBe(true);
      if (!tool) throw new Error("tool not registered");
      return tool;
    },
  };
}

test("only a secure top-level current monitor with draft support is eligible", () => {
  const { modelContext } = fixture().options;
  const top = {};
  const win = (overrides: object = {}) =>
    ({
      document: { modelContext },
      location: { pathname: "/monitors/42" },
      isSecureContext: true,
      top,
      self: top,
      ...overrides,
    }) as unknown as Window;
  expect(eligibleContext(win(), true, 42)).toBe(modelContext);
  expect(eligibleContext(win(), false, 42)).toBeNull();
  expect(eligibleContext(win(), true, 43)).toBeNull();
  for (const override of [
    { document: {} },
    { isSecureContext: false },
    { self: {} },
    { location: { pathname: "/login" } },
    { location: { pathname: "/status/42" } },
  ]) {
    expect(eligibleContext(win(override), true, 42)).toBeNull();
  }
});

test("registration handles rejection and missing consent without exposing browser errors", async () => {
  const f = fixture();
  f.options.modelContext.registerTool = async () => {
    throw new Error("browser refused");
  };
  expect(await registerInvestigationTool(f.options)).toBe(false);
  f.invalidate();
  let calls = 0;
  f.options.modelContext.registerTool = async () => {
    calls++;
  };
  expect(await registerInvestigationTool(f.options)).toBe(false);
  expect(calls).toBe(0);
});

test("no tool arguments, only the approved monitor and allowlisted fields", async () => {
  const ids: number[] = [];
  const f = fixture(async (id) => {
    ids.push(id);
    return {
      ...evidence,
      config: "private",
      observations: [{ ...evidence.observations[0], msg: "do not share" }],
    };
  });
  const tool = await f.start();
  expect(tool.name).toBe("phoenix_investigate_current_monitor");
  expect(tool.annotations.readOnlyHint).toBe(true);
  expect(tool.inputSchema.additionalProperties).toBe(false);
  expect(await tool.execute({ monitor_id: 12 })).toEqual({
    ok: false,
    error: "invalid_arguments",
  });
  expect(await tool.execute({})).toEqual({ ok: true, data: evidence });
  expect(ids).toEqual([42]);
  f.controller.abort();
  expect(f.signal?.aborted).toBe(true);
  expect(await tool.execute({})).toEqual({ ok: false, error: "unavailable" });
  expect(ids).toEqual([42]);
});

test("reject malformed evidence instead of forwarding free text or guessing health", async () => {
  for (const changes of [
    { scope: "other" },
    { monitor_id: 1.1 },
    { as_of: "private" },
    { coverage: { complete: false, gaps: ["untrusted input"] } },
    {
      coverage: {
        complete: false,
        gaps: ["alerts_unavailable", "alerts_unavailable"],
      },
    },
    { observations: Array(101).fill(evidence.observations[0]) },
    { current: {} },
  ]) {
    expect(projectInvestigation({ ...evidence, ...changes })).toBeNull();
  }
  const tool = await fixture(async () => ({
    ...evidence,
    monitor_id: 12,
  })).start();
  expect(await tool.execute({})).toEqual({
    ok: false,
    error: "malformed_response",
  });
  const failing = await fixture(async () => {
    throw new Error("private error");
  }).start();
  expect(await failing.execute({})).toEqual({
    ok: false,
    error: "request_failed",
  });
});

test("policy evidence never forwards raw latency, region names or reasons", () => {
  const row = {
    time: evidence.window.from,
    end: evidence.window.to,
    status: "unknown" as const,
  };
  const data = projectInvestigation({
    ...evidence,
    scope: "overall",
    observations: [
      { ...row, ping_ms: 10, reason: "private", region: "private" },
    ],
  });
  expect(data?.observations).toEqual([row]);
});

for (const cancel of ["withdraw", "session change", "invocation abort"]) {
  test(`discard pending results after ${cancel}`, async () => {
    const response = Promise.withResolvers<unknown>();
    const invocation = new AbortController();
    const requests: AbortSignal[] = [];
    const f = fixture(async (_, signal) => {
      requests.push(signal);
      return response.promise;
    });
    const tool = await f.start();
    const result = tool.execute({}, { signal: invocation.signal });
    if (cancel === "withdraw") f.controller.abort();
    else if (cancel === "session change") f.invalidate();
    else invocation.abort();
    if (cancel !== "session change") expect(requests[0].aborted).toBe(true);
    response.resolve(evidence);
    expect(await result).toEqual({ ok: false, error: "unavailable" });
  });
}
