/**
 * Browser regressions for the live monitor / probe surfaces: GitHub #57
 * (overall_status on the monitor detail page), #61 (probe.status payload
 * identity) and #62 (rolling response-chart window).
 *
 * REAL (not mocked): the Go app under test (the Playwright webServer builds
 * and runs the real binary), login + session, monitor/probe creation through
 * the admin API, and every REST GET the pages issue unless a test deliberately
 * replaces that specific response.
 *
 * MOCKED (explicitly labelled per test):
 *  - WS frame stream: `page.routeWebSocket` WITHOUT `connectToServer()` — the
 *    hub's frames are replaced by deterministic injections, so the real
 *    scheduler can never interleave a real heartbeat with the scripted ones.
 *  - REST history/chart endpoints whose payload shape is under test, served
 *    from mutable fixtures so "a refreshed payload arrived" is observable.
 */
import { expect, test, type Page, type WebSocketRoute } from "@playwright/test";
import {
  API_BASE,
  BASE_URL,
  authToken,
  createHttpMonitorViaApi,
  loginViaUI,
  uniqueName,
  type MonitorView,
} from "./helpers";

/** Mocked WS: the test owns every frame the page receives. */
interface LiveSocketMock {
  send(type: string, payload: unknown): void;
}

function mockLiveSocket(page: Page, snapshot: () => unknown[]): LiveSocketMock {
  let socket: WebSocketRoute | undefined;
  void page.routeWebSocket(/\/ws(?:\?|$)/, (ws) => {
    // Deliberately no connectToServer(): fully mocked frame stream.
    socket = ws;
    ws.send(JSON.stringify({ type: "monitor.list", payload: snapshot() }));
  });
  return {
    send(type, payload) {
      expect(socket, "WS mock should have a connected client").toBeDefined();
      socket?.send(JSON.stringify({ type, payload }));
    },
  };
}

/** Row shape for a mocked `monitor.list` snapshot entry. */
function liveMonitorRow(monitor: MonitorView, status: string) {
  return {
    id: monitor.id,
    name: monitor.name,
    type: monitor.type,
    status,
    active: true,
    config: monitor.config ?? {},
    created_at: new Date().toISOString(),
    updated_at: new Date().toISOString(),
  };
}

interface HistoryRow {
  id: number;
  monitor_id: number;
  status: string;
  ping: number;
  message: string;
  time: string;
  important: boolean;
}

function historyRow(
  monitorId: number,
  status: string,
  time: string,
  message: string,
  id: number,
): HistoryRow {
  return {
    id,
    monitor_id: monitorId,
    status,
    ping: 12,
    message,
    time,
    important: true,
  };
}

test("overall DOWN survives local UP heartbeats and stale history rows (#57)", async ({
  page,
}) => {
  // --- MOCK: WS frames + the two history endpoints (payload under test). ---
  let monitor: MonitorView | null = null;
  const live = mockLiveSocket(page, () =>
    monitor ? [liveMonitorRow(monitor, "down")] : [],
  );

  const staleTime = new Date(Date.now() - 60 * 60 * 1000).toISOString();
  await page.route(
    /\/api\/monitors\/\d+\/heartbeats(\?|$)/,
    (route) =>
      void route.fulfill({
        status: 200,
        contentType: "application/json",
        body: JSON.stringify(
          new URL(route.request().url()).searchParams.get("important") ===
            "true"
            ? // Stale history row: older than the live stream, and UP.
              [historyRow(monitor!.id, "up", staleTime, "stale history row", 1)]
            : [],
        ),
      }),
  );
  await page.route(
    /\/api\/monitors\/\d+\/heartbeats\/chart(\?|$)/,
    (route) =>
      void route.fulfill({
        status: 200,
        contentType: "application/json",
        body: JSON.stringify({
          buckets: [],
          downtime_intervals: [],
          unknown_intervals: [],
          latency_available: true,
        }),
      }),
  );

  // --- REAL: login + monitor creation through the admin API. ---
  await loginViaUI(page);
  const token = await authToken(page);
  monitor = await createHttpMonitorViaApi(
    page,
    token,
    uniqueName("overall-down"),
  );

  await page.goto(`${BASE_URL}/monitors/${monitor.id}`);

  // Wait for the stale history row to be applied first — the badge assertion
  // below must run against the post-load state, not the first-paint one.
  await expect(page.getByText("stale history row")).toBeVisible({
    timeout: 15_000,
  });

  // The live WS row reports overall DOWN while the (older) history row says
  // UP: the badge must follow live health, not the stale row (#57).
  await expect(page.getByTestId("monitor-status-pill")).toContainText("Down");

  // MOCK (WS): a local measurement reports UP but the policy result is DOWN
  // (any_down over local + remote). The local UP must never surface as the
  // overall health of the monitor.
  live.send("heartbeat", {
    monitor_id: monitor.id,
    status: "up",
    overall_status: "down",
    time: new Date(Date.now() + 1000).toISOString(),
    ping: 42,
    msg: "local check passed",
    projection_version: 1,
  });

  // Overall timeline row carries the policy status (DOWN), not the local UP.
  await expect(
    page
      .getByTestId("recent-check-timeline")
      .getByRole("button", { name: /^DOWN, / }),
  ).toBeVisible({ timeout: 10_000 });

  // Status history gains a DOWN transition row for the live check.
  const transitionRow = page
    .getByRole("row")
    .filter({ hasText: "local check passed" });
  await expect(transitionRow).toBeVisible({ timeout: 10_000 });
  await expect(transitionRow).toContainText("Down");

  // Stability: neither a later history hint nor the local UP re-flips the
  // badge back to Operational.
  await page.waitForTimeout(1200);
  await expect(page.getByTestId("monitor-status-pill")).toContainText("Down");
});

test("monitor.health refetches the overall history stream (#57)", async ({
  page,
}) => {
  // --- MOCK: WS frames + history endpoint with a mutable fixture. ---
  let monitor: MonitorView | null = null;
  const live = mockLiveSocket(page, () =>
    monitor ? [liveMonitorRow(monitor, "up")] : [],
  );

  let importantCalls = 0;
  let historyFixture: HistoryRow[] = [];
  await page.route(/\/api\/monitors\/\d+\/heartbeats(\?|$)/, (route) => {
    const important =
      new URL(route.request().url()).searchParams.get("important") === "true";
    if (important) importantCalls += 1;
    void route.fulfill({
      status: 200,
      contentType: "application/json",
      body: JSON.stringify(important ? historyFixture : []),
    });
  });
  await page.route(
    /\/api\/monitors\/\d+\/heartbeats\/chart(\?|$)/,
    (route) =>
      void route.fulfill({
        status: 200,
        contentType: "application/json",
        body: JSON.stringify({
          buckets: [],
          downtime_intervals: [],
          unknown_intervals: [],
          latency_available: true,
        }),
      }),
  );

  // --- REAL: login + monitor creation. ---
  await loginViaUI(page);
  const token = await authToken(page);
  monitor = await createHttpMonitorViaApi(
    page,
    token,
    uniqueName("health-refresh"),
  );

  const seedTime = new Date(Date.now() - 60 * 60 * 1000).toISOString();
  historyFixture = [
    historyRow(monitor.id, "up", seedTime, "seed history row", 1),
  ];

  await page.goto(`${BASE_URL}/monitors/${monitor.id}`);
  await expect(page.getByText("seed history row")).toBeVisible({
    timeout: 15_000,
  });
  expect(importantCalls).toBe(1);

  // MOCK (WS): an overall health transition rewrites the synthesized overall
  // stream server-side; the page must refetch it instead of keeping the rows
  // fetched at mount (#57).
  historyFixture = [
    historyRow(
      monitor.id,
      "down",
      new Date().toISOString(),
      "refreshed overall row",
      2,
    ),
  ];
  live.send("monitor.health", {
    monitor_id: monitor.id,
    projection_version: "1",
    as_of: new Date().toISOString(),
    status: "down",
  });

  await expect(page.getByText("refreshed overall row")).toBeVisible({
    timeout: 10_000,
  });
  // The refetch is the load-bearing effect: a fresh GET for the overall
  // history fired after the event (debounced ~2s), not a cache hit.
  await expect
    .poll(() => importantCalls, { timeout: 5_000 })
    .toBeGreaterThanOrEqual(2);
});

test("probe.status {id} refetches the matching probe detail and fleet list (#61)", async ({
  page,
}) => {
  // --- MOCK: WS frames only; all probe REST reads stay REAL. ---
  const live = mockLiveSocket(page, () => []);

  // --- REAL: login + probe registration through the admin API. ---
  await loginViaUI(page);
  const token = await authToken(page);
  const probeName = uniqueName("Status event probe");
  const probeRes = await page.request.post(`${API_BASE}/api/probes`, {
    headers: { Authorization: `Bearer ${token}` },
    data: {
      key: uniqueName("status-event"),
      name: probeName,
      location: "SG",
      endpoint: "sg.example:8443",
      tls_fingerprint: "a".repeat(64),
    },
  });
  expect(probeRes.ok(), await probeRes.text()).toBe(true);
  const probe = (await probeRes.json()) as { id: string };
  expect(probe.id).toBeTruthy();

  let detailCalls = 0;
  let listCalls = 0;
  page.on("request", (request) => {
    const { pathname } = new URL(request.url());
    if (request.method() !== "GET") return;
    if (pathname === `/api/probes/${probe.id}`) detailCalls += 1;
    if (pathname === "/api/probes") listCalls += 1;
  });

  // ---- Detail page ----
  await page.goto(`${BASE_URL}/probes/${probe.id}`);
  await expect(page.getByRole("heading", { name: probeName })).toBeVisible({
    timeout: 15_000,
  });
  await page.waitForTimeout(600); // settle the initial detail load
  const detailBaseline = detailCalls;
  expect(detailBaseline).toBeGreaterThanOrEqual(1);

  // MOCK (WS): `probe.status` names the probe with `id` — the detail page
  // must refetch on it (#61: a shared probe_id-only check dropped these).
  live.send("probe.status", { id: probe.id, status: "disconnected" });
  await expect
    .poll(() => detailCalls, { timeout: 5_000 })
    .toBe(detailBaseline + 1);

  // MOCK (WS): a status event for a DIFFERENT probe must not refetch ours.
  live.send("probe.status", { id: "not-our-probe", status: "online" });
  await page.waitForTimeout(1200);
  expect(detailCalls).toBe(detailBaseline + 1);

  // MOCK (WS): `probe.config.status` identifies with `probe_id` — the other
  // half of the identifier contract.
  live.send("probe.config.status", { probe_id: probe.id, status: "applied" });
  await expect
    .poll(() => detailCalls, { timeout: 5_000 })
    .toBe(detailBaseline + 2);

  // ---- Fleet list page ----
  await page.goto(`${BASE_URL}/probes`);
  await expect(
    page
      .getByText(probeName, { exact: true })
      .filter({ visible: true })
      .first(),
  ).toBeVisible({ timeout: 15_000 });
  await page.waitForTimeout(600); // settle the initial list load
  const listBaseline = listCalls;
  expect(listBaseline).toBeGreaterThanOrEqual(1);

  // MOCK (WS): the same {id} identity on the list page.
  live.send("probe.status", { id: probe.id, status: "online" });
  await expect
    .poll(() => listCalls, { timeout: 5_000 })
    .toBeGreaterThan(listBaseline);
});

test("response chart window end advances with an accepted refreshed payload (#62)", async ({
  page,
}) => {
  // --- MOCK: WS frames + chart endpoint with a mutable fixture. ---
  let monitor: MonitorView | null = null;
  const live = mockLiveSocket(page, () =>
    monitor ? [liveMonitorRow(monitor, "up")] : [],
  );

  let chartCalls = 0;
  let chartFixture: unknown = null;
  await page.route(/\/api\/monitors\/\d+\/heartbeats\/chart(\?|$)/, (route) => {
    chartCalls += 1;
    void route.fulfill({
      status: 200,
      contentType: "application/json",
      body: JSON.stringify(chartFixture),
    });
  });
  await page.route(
    /\/api\/monitors\/\d+\/heartbeats(\?|$)/,
    (route) =>
      void route.fulfill({
        status: 200,
        contentType: "application/json",
        body: JSON.stringify([]),
      }),
  );

  // --- REAL: login + monitor creation. ---
  await loginViaUI(page);
  const token = await authToken(page);
  monitor = await createHttpMonitorViaApi(
    page,
    token,
    uniqueName("chart-window"),
  );

  const now = Date.now();
  const bucket = (offsetMs: number, avg: number) => ({
    time: new Date(now + offsetMs).toISOString(),
    min: avg - 2,
    avg,
    max: avg + 2,
  });
  // Payload A: buckets one/two hours old.
  chartFixture = {
    buckets: [bucket(-2 * 3600_000, 10), bucket(-3600_000, 12)],
    downtime_intervals: [],
    unknown_intervals: [],
    latency_available: true,
  };

  await page.goto(`${BASE_URL}/monitors/${monitor.id}`);
  const chart = page.getByTestId("response-chart");
  await expect(chart).toBeVisible({ timeout: 15_000 });

  interface ChartGeometry {
    path: string;
    xs: number[];
    labels: string[];
    width: number;
  }
  const geometry = (): Promise<ChartGeometry> =>
    chart.evaluate((root) => {
      const d =
        root.querySelector("svg path.path-line")?.getAttribute("d") ?? "";
      const nums = /-?\d+(?:\.\d+)?/g;
      const xs: number[] = [];
      let match: RegExpExecArray | null;
      let isX = true;
      while ((match = nums.exec(d)) !== null) {
        if (isX) xs.push(Number(match[0]));
        isX = !isX;
      }
      const labels = Array.from(
        root.querySelectorAll("svg .x-axis .tick text"),
      ).map((t) => t.textContent ?? "");
      return { path: d, xs, labels, width: root.clientWidth };
    });

  const before = await geometry();
  expect(before.xs.length).toBeGreaterThanOrEqual(2);

  // MOCK (WS): an overall health event is an accepted refresh trigger for the
  // chart. The refreshed payload carries a NEW bucket THREE HOURS AHEAD of the
  // browser clock (the "server clock runs ahead" case).
  chartFixture = {
    buckets: [
      bucket(-2 * 3600_000, 10),
      bucket(-3600_000, 12),
      bucket(3 * 3600_000, 14),
    ],
    downtime_intervals: [],
    unknown_intervals: [],
    latency_available: true,
  };
  live.send("monitor.health", {
    monitor_id: monitor.id,
    projection_version: "1",
    as_of: new Date().toISOString(),
    status: "down",
  });

  await expect
    .poll(async () => (await geometry()).path, { timeout: 10_000 })
    .not.toBe(before.path);
  expect(chartCalls).toBeGreaterThanOrEqual(2);

  const after = await geometry();

  // Sanity: the x axis renders tick labels at all.
  expect(after.labels.length).toBeGreaterThan(0);

  // The fresh future bucket stayed INSIDE the domain: its x coordinate is
  // within the plot bounds (a frozen window end would scale it past the right
  // edge and clip it).
  expect(after.xs.length).toBe(3);
  expect(Math.max(...after.xs)).toBeLessThan(after.width);

  // The window end advanced with the accepted payload: the existing points
  // slid left by ~3h over the 24h axis (a frozen end keeps them pinned).
  // (Tick LABEL strings are not usable here: d3 nice ticks snap to 6h
  // boundaries, so a 3h shift can format to the exact same labels.)
  expect(after.xs[0]).toBeLessThan(before.xs[0] - 20);
});

function chartWithBuckets(count: number) {
  return {
    buckets: Array.from({ length: count }, (_, i) => ({
      time: new Date(Date.now() - (count - i) * 60_000).toISOString(),
      min: i + 1,
      avg: i + 1,
      max: i + 1,
    })),
    downtime_intervals: [],
  };
}

test("metrics and one local chart render while history and conditions are pending (#266)", async ({
  page,
}, testInfo) => {
  await loginViaUI(page);
  const token = await authToken(page);
  const monitor = await createHttpMonitorViaApi(
    page,
    token,
    uniqueName("progressive"),
  );

  // No live monitor snapshot on the detail page. REST must be sufficient.
  await page.route("**/api/auth/ws-session", (route) =>
    route.fulfill({ status: 503 }),
  );
  const base = `**/api/monitors/${monitor.id}`;
  const held = Promise.withResolvers<void>();
  await page.route(`${base}/heartbeats?*important=true*`, async (route) => {
    await held.promise;
    await route.fulfill({ json: [] });
  });
  await page.route(
    `**/api/monitor-conditions?monitor_id=${monitor.id}`,
    async (route) => {
      await held.promise;
      await route.fulfill({ json: [] });
    },
  );
  await page.route(`${base}/stats`, (route) =>
    route.fulfill({ json: { uptime_24h: 97.31 } }),
  );
  let charts = 0;
  await page.route(`${base}/heartbeats/chart?*`, (route) => {
    charts++;
    return route.fulfill({ json: chartWithBuckets(2) });
  });
  const started = Date.now();
  try {
    await page.goto(`${BASE_URL}/monitors/${monitor.id}`, {
      waitUntil: "domcontentloaded",
    });
    await expect(page.getByText("97.31%")).toBeVisible({ timeout: 3_000 });
    await expect(page.getByTestId("response-chart")).toBeVisible({
      timeout: 3_000,
    });
    expect(charts).toBe(1);
    await testInfo.attach("first-chart", {
      body: JSON.stringify({
        milliseconds: Date.now() - started,
        chartRequests: charts,
      }),
      contentType: "application/json",
    });
  } finally {
    held.resolve();
  }
});

test("filters, chart ranges and time zones keep the scroll position", async ({
  page,
}) => {
  await loginViaUI(page);
  const token = await authToken(page);
  const name = uniqueName("scroll-place");
  const monitor = await createHttpMonitorViaApi(page, token, name);
  await page.setViewportSize({ width: 390, height: 500 });
  const main = page.locator("#main-content");
  const top = () => main.evaluate((e) => e.scrollTop);

  await page.goto(`${BASE_URL}/dashboard`);
  const search = page.getByLabel("Search monitors by name or URL");
  await expect(search).toBeVisible();
  await main.evaluate((e) => (e.scrollTop = e.scrollHeight));
  await expect.poll(top).toBeGreaterThan(0);
  // A real key press brings the field back into view, which hides a jump.
  await search.evaluate((e: HTMLInputElement) => {
    e.value = "scroll";
    e.dispatchEvent(new Event("input", { bubbles: true }));
  });
  await expect(page).toHaveURL(/[?&]q=scroll(&|$)/);
  await page.waitForTimeout(300);
  expect(await top(), "dashboard filter").toBeGreaterThan(0);

  await page.goto(`${BASE_URL}/monitors/${monitor.id}`);
  const zone = page.getByLabel("Display timezone");
  await zone.scrollIntoViewIfNeeded();
  await expect.poll(top).toBeGreaterThan(0);
  await zone.selectOption("utc");
  await expect(page).toHaveURL(/[?&]tz=utc(&|$)/);
  await page.waitForTimeout(300);
  expect(await top(), "chart time zone").toBeGreaterThan(0);

  // Another page still opens at its top.
  await page.getByRole("button", { name: "Toggle menu" }).click();
  await page
    .locator("aside")
    .getByRole("link", { name: "Monitors", exact: true })
    .click();
  await expect(page).toHaveURL(/\/monitors$/);
  await expect.poll(top).toBe(0);
});

test("the alerts page loads a new alert by itself", async ({ page }) => {
  await loginViaUI(page);
  const token = await authToken(page);
  const name = uniqueName("live-alert");
  const monitor = await createHttpMonitorViaApi(page, token, name);
  const live = mockLiveSocket(page, () => [liveMonitorRow(monitor, "up")]);
  let firing = false;
  let calls = 0;
  await page.route(/\/api\/alerts\?/, (route) => {
    calls += 1;
    const at = new Date().toISOString();
    return route.fulfill({
      json: firing
        ? [
            {
              id: 1,
              monitor_id: monitor.id,
              status: "firing",
              message: "connection refused",
              fired_at: at,
              created_at: at,
              updated_at: at,
            },
          ]
        : [],
    });
  });
  await page.goto(`${BASE_URL}/alerts`);
  await expect(page.getByText("No alerts", { exact: true })).toBeVisible();
  // Let the reload after the first snapshot pass, so it can't hide the fault.
  await page.waitForTimeout(1500);
  const before = calls;

  // The hub sends both events for one change. The second one, and later
  // checks, once cancelled the reload that the first had planned.
  firing = true;
  live.send("heartbeat", {
    monitor_id: monitor.id,
    status: "down",
    time: new Date().toISOString(),
    ping: 0,
    msg: "connection refused",
  });
  live.send("status.change", { monitor_id: monitor.id, status: "down" });
  for (let i = 1; i <= 4; i++) {
    await page.waitForTimeout(400);
    live.send("heartbeat", {
      monitor_id: monitor.id,
      status: "down",
      time: new Date(Date.now() + i).toISOString(),
      ping: 0,
      msg: "connection refused",
    });
  }
  await expect(page.getByTestId("alert-row")).toContainText(name);
  expect(calls).toBe(before + 1);
});

test("a late chart response cannot replace a new range or monitor (#266)", async ({
  page,
}) => {
  await loginViaUI(page);
  const token = await authToken(page);
  const monitor = await createHttpMonitorViaApi(
    page,
    token,
    uniqueName("range-race"),
  );
  const held = Promise.withResolvers<void>();
  const requested = Promise.withResolvers<void>();
  // Cloning uses SvelteKit navigation between two instances of the same route.
  let cloned = 0;
  await page.route("**/api/monitors/*/heartbeats/chart?*", async (route) => {
    const url = new URL(route.request().url());
    const id = Number(url.pathname.split("/")[3]);
    const hours = url.searchParams.get("hours");
    if (id === monitor.id && hours === "1") {
      requested.resolve();
      await held.promise;
    }
    if (id !== monitor.id) cloned = id;
    const count = id !== monitor.id ? 4 : hours === "1" ? 2 : 3;
    await route.fulfill({ json: chartWithBuckets(count) });
  });
  await page.goto(`${BASE_URL}/monitors/${monitor.id}`);
  await expect(
    page.getByText("3 intervals · 24h", { exact: true }),
  ).toBeVisible();
  await page.getByLabel("Chart time range").click();
  await page.getByRole("option", { name: "1h", exact: true }).click();
  await requested.promise;
  try {
    await page.getByLabel("Chart time range").click();
    await page.getByRole("option", { name: "1w", exact: true }).click();
    await expect(
      page.getByText("3 intervals · 1w", { exact: true }),
    ).toBeVisible();
    await page.getByRole("button", { name: "Clone", exact: true }).click();
    await page
      .getByRole("alertdialog")
      .getByRole("button", { name: "Clone", exact: true })
      .click();
    await expect(page.getByText(/^4 intervals ·/)).toBeVisible();
    expect(cloned).toBeGreaterThan(0);
  } finally {
    const stale = page.waitForResponse(
      (response) =>
        response
          .url()
          .includes(`/monitors/${monitor.id}/heartbeats/chart?hours=1`) &&
        new URL(response.url()).searchParams.get("hours") === "1",
    );
    held.resolve();
    await (await stale).finished();
  }
  await page.evaluate(
    () =>
      new Promise<void>((resolve) =>
        requestAnimationFrame(() => requestAnimationFrame(() => resolve())),
      ),
  );
  await expect(
    page.getByText("4 intervals · 1w", { exact: true }),
  ).toBeVisible();
});

test("live chart updates coalesce while an aggregate snapshot is pending (#266)", async ({
  page,
}) => {
  let detail: MonitorView | undefined;
  const live = mockLiveSocket(page, () =>
    detail ? [liveMonitorRow(detail, "down")] : [],
  );
  await loginViaUI(page);
  const monitor = await createHttpMonitorViaApi(
    page,
    await authToken(page),
    uniqueName("burst"),
  );
  detail = monitor;
  const hold = Promise.withResolvers<void>();
  let requests = 0;
  await page.route(
    `**/api/monitors/${monitor.id}/heartbeats/chart?*`,
    async (route) => {
      const n = ++requests;
      if (n === 2) await hold.promise;
      await route.fulfill({ json: chartWithBuckets(n + 1) });
    },
  );
  await page.goto(`${BASE_URL}/monitors/${monitor.id}`);
  const points = page.getByTestId("response-chart").locator("circle");
  await expect(points).toHaveCount(2);
  await page.clock.install();
  const health = (revision: number) =>
    live.send("monitor.health", {
      monitor_id: monitor.id,
      projection_version: String(revision),
      as_of: new Date().toISOString(),
      status: revision % 2 ? "up" : "down",
    });
  health(1);
  await expect(page.getByTestId("monitor-status-pill")).toContainText(
    "Operational",
  );
  await page.clock.fastForward(2100);
  await expect.poll(() => requests).toBe(2);
  try {
    for (const revision of [2, 3, 4]) health(revision);
    await expect(page.getByTestId("monitor-status-pill")).toContainText("Down");
    await page.clock.fastForward(2100);
    expect(requests).toBe(2);
  } finally {
    hold.resolve();
  }
  await expect(
    page.getByText("4 intervals · 24h", { exact: true }),
  ).toBeVisible();
  expect(requests).toBe(3);
});

test("late local observations refresh aggregates without rolling back current health (#266)", async ({
  page,
}) => {
  let detail: MonitorView | undefined;
  const live = mockLiveSocket(page, () =>
    detail ? [liveMonitorRow(detail, "up")] : [],
  );
  await loginViaUI(page);
  const monitor = await createHttpMonitorViaApi(
    page,
    await authToken(page),
    uniqueName("late-local"),
  );
  detail = monitor;
  let charts = 0;
  await page.route(
    `**/api/monitors/${monitor.id}/heartbeats/chart?*`,
    (route) => {
      charts++;
      return route.fulfill({ json: chartWithBuckets(2) });
    },
  );
  await page.goto(`${BASE_URL}/monitors/${monitor.id}`);
  await expect(page.getByTestId("response-chart")).toBeVisible();
  const current = page
    .getByText("Response (Current)", { exact: true })
    .locator("..");
  const at = new Date(Date.now() + 10_000).toISOString();
  const send = (time: string, status: string, ping: number) =>
    live.send("heartbeat", { monitor_id: monitor.id, time, status, ping });
  send(at, "up", 10);
  await expect(current).toContainText("10ms");
  await expect.poll(() => charts).toBe(2);
  send(new Date(Date.parse(at) - 60_000).toISOString(), "down", 900);
  await expect.poll(() => charts).toBe(3);
  await expect(page.getByTestId("monitor-status-pill")).toContainText(
    "Operational",
  );
  await expect(current).toContainText("10ms");
  send(at, "down", 42);
  await expect(page.getByTestId("monitor-status-pill")).toContainText("Down");
  await expect(current).toContainText("42ms");
});

test.describe("absolute chart windows (#264)", () => {
  test.use({ timezoneId: "America/New_York" });

  test("keyboard selection, DST, frozen live updates and shared source survive navigation", async ({
    page,
  }) => {
    await loginViaUI(page);
    const monitor = await createHttpMonitorViaApi(
      page,
      await authToken(page),
      uniqueName("absolute-range"),
    );
    const live = mockLiveSocket(page, () => [liveMonitorRow(monitor, "up")]);
    const base = `**/api/monitors/${monitor.id}`;
    await page.route(base + "/probes", (route) =>
      route.fulfill({
        json: {
          assignments: [
            { probe_id: "east", name: "East" },
            { probe_id: "west", name: "West" },
          ],
        },
      }),
    );
    const requested: URL[] = [];
    const heldWest = Promise.withResolvers<void>();
    const requestedWest = Promise.withResolvers<void>();
    await page.route(base + "/**/chart?*", async (route) => {
      const url = new URL(route.request().url());
      requested.push(url);
      if (url.pathname.includes("/probes/west/")) {
        requestedWest.resolve();
        await heldWest.promise;
      }
      const value = url.pathname.includes("/probes/east/") ? 44 : 20;
      const time = "2025-03-09T17:00:00.000Z";
      return route.fulfill({
        json: {
          buckets: [{ time, min: value, avg: value, max: value }],
          downtime_intervals: [],
          unknown_intervals: [],
          coverage: { first_at: time, last_at: time },
        },
      });
    });
    await page.goto(`${BASE_URL}/monitors/${monitor.id}`);
    const selector = page.getByLabel("Chart time range");
    await selector.focus();
    await page.keyboard.press("Enter");
    await page.keyboard.press("End");
    await page.keyboard.press("Enter");
    const from = page.getByLabel("From", { exact: true });
    const to = page.getByLabel("To (exclusive)", { exact: true });
    await from.fill("2025-03-09T02:30");
    await to.fill("2025-03-10T00:00");
    await page.getByRole("button", { name: "Apply range" }).focus();
    await page.keyboard.press("Enter");
    await expect(
      page.getByRole("alert").filter({ hasText: "skipped or repeated" }),
    ).toBeVisible();
    await from.fill("2025-03-09T00:00");
    await page.getByRole("button", { name: "Apply range" }).click();
    const expectedFrom = "2025-03-09T05:00:00.000Z",
      expectedTo = "2025-03-10T04:00:00.000Z";
    await expect(page.getByTestId("chart-coverage")).toContainText(
      "Selected range: 20–20 ms",
    );
    await expect
      .poll(() => requested.at(-1)?.searchParams.get("from"))
      .toBe(expectedFrom);
    expect(requested.at(-1)?.searchParams.get("to")).toBe(expectedTo);
    expect(requested.at(-1)?.searchParams.has("hours")).toBe(false);
    expect(new URL(page.url()).searchParams.get("source")).toBe("all");
    const before = requested.length;
    live.send("monitor.health", {
      monitor_id: monitor.id,
      overall_status: "up",
    });
    await page.waitForTimeout(2300); // Longer than the live chart's 2s debounce.
    expect(requested).toHaveLength(before);

    await page.getByLabel("Display timezone").selectOption("utc");
    await page.getByRole("button", { name: "Apply range" }).click();
    await expect(page.getByTestId("chart-coverage")).toContainText(
      "17:00:00 UTC",
    );
    expect(requested).toHaveLength(before); // Changing display zone does not refetch data.
    const region = page.getByLabel("Region", { exact: true });
    await region.click();
    await page.getByRole("option", { name: "West", exact: true }).click();
    await requestedWest.promise;
    try {
      await region.click();
      await page.getByRole("option", { name: "East", exact: true }).click();
      await expect(page.getByTestId("chart-coverage")).toContainText(
        "44–44 ms",
      );
    } finally {
      const stale = page.waitForResponse((r) =>
        r.url().includes("/probes/west/heartbeats/chart?"),
      );
      heldWest.resolve();
      await (await stale).finished();
    }
    await expect(page.getByTestId("chart-coverage")).toContainText("44–44 ms");
    await expect(page.getByTestId("chart-coverage")).toContainText(
      "Part of the selected interval has no retained history.",
    );
    const shared = new URL(page.url());
    expect(shared.searchParams.get("source")).toBe("east");
    expect(shared.searchParams.get("from")).toBe(expectedFrom);
    expect(shared.searchParams.get("tz")).toBe("utc");
    await page.reload();
    await expect(page.getByTestId("chart-coverage")).toContainText("44–44 ms");
    await selector.click();
    await page.getByRole("option", { name: "1h", exact: true }).click();
    await expect(page.getByTestId("chart-coverage")).toHaveCount(0);
    await page.goBack();
    await expect(page.getByTestId("chart-coverage")).toContainText("44–44 ms");
    expect(page.url()).toBe(shared.href);
    await page.goForward();
    await expect(page.getByTestId("chart-coverage")).toHaveCount(0);
    expect(new URL(page.url()).searchParams.get("hours")).toBe("1");
  });

  test("real empty history, invalid shared links and repeated-hour timezone changes", async ({
    page,
  }) => {
    await loginViaUI(page);
    const monitor = await createHttpMonitorViaApi(
      page,
      await authToken(page),
      uniqueName("historical-empty"),
    );
    const url = new URL(`${BASE_URL}/monitors/${monitor.id}`);
    const from = "2025-11-02T06:30:00.000Z";
    const to = "2025-11-03T00:00:00.000Z";
    url.searchParams.set("from", from);
    url.searchParams.set("to", to);
    await page.goto(url.href);
    await expect(page.getByTestId("chart-coverage")).toHaveText(
      "No retained history is available in this interval.",
    );
    await page.getByLabel("Display timezone").selectOption("utc");
    await page.getByRole("button", { name: "Apply range" }).click();
    await expect
      .poll(() => new URL(page.url()).searchParams.get("tz"))
      .toBe("utc");
    expect(new URL(page.url()).searchParams.get("from")).toBe(from);
    expect(new URL(page.url()).searchParams.get("to")).toBe(to);
    url.searchParams.set("to", from);
    await page.goto(url.href);
    await expect(
      page.getByText("This link has an invalid time range.", { exact: false }),
    ).toBeVisible();
    await expect(page.getByTestId("chart-coverage")).toHaveCount(0);
  });
});
