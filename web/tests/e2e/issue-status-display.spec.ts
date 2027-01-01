/**
 * Browser regressions for what the web app shows about a status or a session:
 * maintenance, pause and resume, folders, an unanswered session check, a
 * refused two-factor code, and the public status page (refresh, errors, custom
 * CSS and tags).
 *
 * Each test names what it mocks. Everything else is the real app under test.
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

async function post<T>(page: Page, path: string, data: unknown): Promise<T> {
  const token = await authToken(page);
  const response = await page.request.post(`${API_BASE}/api${path}`, {
    headers: { Authorization: `Bearer ${token}` },
    data,
  });
  expect(response.ok(), await response.text()).toBe(true);
  return ((await response.text()) ? await response.json() : undefined) as T;
}

/** Replaces the hub's live frames, so that only the test changes a status. */
function mockLiveSocket(page: Page, rows: () => unknown[]) {
  let socket: WebSocketRoute | undefined;
  void page.routeWebSocket(/\/ws(?:\?|$)/, (ws) => {
    socket = ws;
    ws.send(JSON.stringify({ type: "monitor.list", payload: rows() }));
  });
  return (type: string, payload: unknown) => {
    expect(socket, "the page should be connected").toBeDefined();
    socket?.send(JSON.stringify({ type, payload }));
  };
}

function liveRow(monitor: MonitorView, status: string, groupId: number) {
  return {
    id: monitor.id,
    name: monitor.name,
    type: monitor.type,
    status,
    active: status !== "paused",
    group_id: groupId,
    config: {},
    created_at: new Date().toISOString(),
    updated_at: new Date().toISOString(),
  };
}

/** A folder with one monitor in it for every name, in the real hub. */
async function folderWith(page: Page, names: string[]) {
  const token = await authToken(page);
  const group = await post<{ id: number; name: string }>(
    page,
    "/monitor-groups",
    { name: uniqueName("Folder"), condition: "worst_of_children" },
  );
  const monitors: MonitorView[] = [];
  for (const name of names) {
    const monitor = await createHttpMonitorViaApi(
      page,
      token,
      uniqueName(name),
    );
    const moved = await page.request.put(
      `${API_BASE}/api/monitors/${monitor.id}`,
      {
        headers: { Authorization: `Bearer ${token}` },
        data: { group_id: group.id },
      },
    );
    expect(moved.ok(), await moved.text()).toBe(true);
    monitors.push(monitor);
  }
  return { group, monitors };
}

const tableRow = (page: Page, name: string) =>
  page.locator("table tbody tr").filter({ hasText: name });

test("a monitor in a maintenance window shows Maintenance and is in its filter", async ({
  page,
}) => {
  await loginViaUI(page);
  const monitor = await createHttpMonitorViaApi(
    page,
    await authToken(page),
    uniqueName("In maintenance"),
  );
  await post(page, "/maintenance", {
    title: uniqueName("Window"),
    strategy: "single",
    active: true,
    start_date: new Date(Date.now() - 60_000).toISOString(),
    end_date: new Date(Date.now() + 3_600_000).toISOString(),
    monitor_ids: [monitor.id],
  });

  await page.goto(`${BASE_URL}/monitors`);
  const row = tableRow(page, monitor.name);
  // The next check, at most 10 seconds away, records the window.
  await expect(row).toContainText("Maintenance", { timeout: 40_000 });

  await page.getByRole("button", { name: "Filter by statuses" }).click();
  await page.getByRole("option", { name: /^Maintenance/ }).click();
  await page.keyboard.press("Escape");
  await expect(row).toBeVisible();
});

test("the pause and resume messages name what was done", async ({ page }) => {
  await loginViaUI(page);
  const monitor = await createHttpMonitorViaApi(
    page,
    await authToken(page),
    uniqueName("Pause me"),
  );
  await page.goto(`${BASE_URL}/monitors/${monitor.id}`);
  const toggle = page.getByTestId("monitor-toolbar-pause");

  await expect(toggle).toHaveText(/Pause/);
  await toggle.click();
  await expect(page.getByText("Monitor paused", { exact: true })).toBeVisible();
  await expect(toggle).toHaveText(/Resume/);
  await toggle.click();
  await expect(
    page.getByText("Monitor resumed", { exact: true }),
  ).toBeVisible();
});

// MOCKED: the live frames.
test("a folder follows its monitors after a pause", async ({ page }) => {
  let rows: unknown[] = [];
  const push = mockLiveSocket(page, () => rows);
  await loginViaUI(page);
  const { group, monitors } = await folderWith(page, ["Broken", "Healthy"]);
  const [broken, healthy] = monitors;
  rows = [liveRow(broken, "up", group.id), liveRow(healthy, "up", group.id)];
  await page.goto(`${BASE_URL}/monitors`);
  const folder = tableRow(page, group.name);
  await expect(folder).toContainText("Operational", { timeout: 15_000 });

  const time = new Date().toISOString();
  push("heartbeat", { monitor_id: broken.id, status: "down", time, ping: 0 });
  await expect(folder).toContainText("Down");
  push("monitor.update", liveRow(broken, "paused", group.id));
  await expect(tableRow(page, broken.name)).toContainText("Paused");
  await expect(folder).toContainText("Operational");
});

// MOCKED: the live frames, so that no check can correct the status.
test("deleting a folder keeps the status of its monitors", async ({ page }) => {
  let rows: unknown[] = [];
  mockLiveSocket(page, () => rows);
  await loginViaUI(page);
  const { group, monitors } = await folderWith(page, ["Kept"]);
  rows = [liveRow(monitors[0], "up", group.id)];
  await page.goto(`${BASE_URL}/monitors`);
  const row = tableRow(page, monitors[0].name);
  await expect(row).toContainText("Operational", { timeout: 15_000 });

  await tableRow(page, group.name)
    .getByRole("button", { name: "Delete group" })
    .click();
  await page
    .getByRole("button", { name: "Delete folder", exact: true })
    .click();
  await expect(tableRow(page, group.name)).toHaveCount(0);
  // The monitor leaves the folder with the row that the page reads afterwards.
  await expect
    .poll(() =>
      page.evaluate(
        (id) =>
          (
            window as Window & {
              __phoenixRealtime?: {
                monitors: { id: number; group_id?: number | null }[];
              };
            }
          ).__phoenixRealtime?.monitors.find((row) => row.id === id)
            ?.group_id ?? null,
        monitors[0].id,
      ),
    )
    .toBeNull();
  await expect(row).toContainText("Operational");
  await expect(row).not.toContainText("Pending");
});

// MOCKED: the session check, which fails like a proxy whose hub restarts.
test("reloading while the hub restarts keeps the session", async ({ page }) => {
  await loginViaUI(page);
  const token = await authToken(page);
  let restarting = true;
  let refused = 0;
  await page.route("**/api/auth/me", (route) => {
    if (!restarting) return route.fallback();
    refused += 1;
    return refused === 1
      ? route.abort("connectionrefused")
      : route.fulfill({ status: 503, body: "Service Unavailable" });
  });

  await page.reload();
  await expect(page.getByText("The server is not answering.")).toBeVisible();
  await expect.poll(() => refused).toBeGreaterThan(1);
  expect(await authToken(page)).toBe(token);

  restarting = false;
  await expect(page.getByRole("link", { name: "Dashboard" })).toBeVisible({
    timeout: 20_000,
  });
  expect(new URL(page.url()).pathname).toBe("/dashboard");
});

// MOCKED: the two-factor setup, so that the shared admin never gets one.
test("a wrong two-factor code shows its error, an ended session signs out", async ({
  page,
}) => {
  let sessionEnded = false;
  const json = (status: number, body: unknown) => ({
    status,
    contentType: "application/json",
    body: JSON.stringify(body),
  });
  await page.route("**/api/auth/factor-management/authorize", (route) =>
    route.fulfill(json(200, { ticket: "ticket" })),
  );
  await page.route("**/api/auth/setup-2fa", (route) =>
    route.fulfill(json(200, { secret: "JBSWY3DPEHPK3PXP", qr_image: "" })),
  );
  await page.route("**/api/auth/enable-2fa", (route) =>
    route.fulfill(
      sessionEnded
        ? json(401, { error: "invalid or expired token" })
        : json(401, {
            error: "invalid TOTP token",
            code: "credential_rejected",
          }),
    ),
  );
  await loginViaUI(page);
  await page.goto(`${BASE_URL}/settings`);
  const security = page.locator("#security");
  await security.locator("#factor-password-security").fill("any password");
  await security.getByRole("button", { name: /2FA/ }).click();
  await security.locator("#otp2fa").fill("000000");
  await security.getByRole("button", { name: "Enable 2FA" }).click();

  await expect(page.getByText("invalid TOTP token")).toBeVisible();
  await expect(security.locator("#otp2fa")).toBeVisible();
  expect(new URL(page.url()).pathname).toBe("/settings");

  sessionEnded = true;
  await security.getByRole("button", { name: "Enable 2FA" }).click();
  await page.waitForURL("**/login", { timeout: 15_000 });
});

function publicPage(monitorName: string, hasAccess = false) {
  return {
    status_page: {
      id: 1,
      title: "Example status",
      slug: "example",
      theme: "light",
      published: true,
      has_access: hasAccess,
      dashboard_style: "full",
      created_at: "2027-01-01T00:00:00Z",
      updated_at: "2027-01-01T00:00:00Z",
    },
    subscriptions_available: false,
    monitors: monitorName
      ? [
          {
            id: 1,
            name: monitorName,
            type: "http",
            status: "up",
            uptime_data: [],
            uptime_history: { monthly: [], quarterly: [] },
            chart: null,
          },
        ]
      : [],
    incidents: [],
  };
}

// MOCKED: the public endpoint and the clock of the page.
test("an open status page refreshes and keeps its data when that fails", async ({
  page,
}) => {
  let answer: { status: number; body: unknown } = {
    status: 200,
    body: publicPage("First answer"),
  };
  let requests = 0;
  await page.route("**/api/status/example", (route) => {
    requests += 1;
    return route.fulfill({
      status: answer.status,
      contentType: "application/json",
      body: JSON.stringify(answer.body),
    });
  });
  await page.clock.install();
  await page.goto(`${BASE_URL}/status/example`);
  await expect(page.getByText("First answer")).toBeVisible();
  expect(requests).toBe(1);

  answer = { status: 200, body: publicPage("Second answer") };
  await page.clock.runFor(70_000);
  await expect(page.getByText("Second answer")).toBeVisible();

  answer = { status: 503, body: { error: "starting" } };
  await page.clock.runFor(70_000);
  await expect(page.getByTestId("status-page-stale")).toBeVisible();
  await expect(page.getByText("Second answer")).toBeVisible();

  answer = { status: 200, body: publicPage("Third answer") };
  await page.clock.runFor(70_000);
  await expect(page.getByText("Third answer")).toBeVisible();
  await expect(page.getByTestId("status-page-stale")).toHaveCount(0);
});

// MOCKED: the public endpoints and the clock of the page.
test("a protected status page sends its code again only every five minutes", async ({
  page,
}) => {
  let unlocks = 0;
  await page.route("**/api/status/example", (route) =>
    route.fulfill({ json: publicPage("", true) }),
  );
  await page.route("**/api/status/example/verify-access", (route) => {
    unlocks += 1;
    return route.fulfill({ json: publicPage(`Unlocked ${unlocks}`, true) });
  });
  await page.clock.install();
  await page.goto(`${BASE_URL}/status/example`);
  await page.getByPlaceholder("Enter access code").fill("correct horse");
  await page.getByRole("button", { name: "View Status" }).click();
  await expect(page.getByText("Unlocked 1")).toBeVisible();

  await page.clock.runFor(4 * 60_000);
  expect(unlocks).toBe(1);
  await page.clock.runFor(70_000);
  await expect(page.getByText("Unlocked 2")).toBeVisible();
});

// MOCKED: the answers of the public endpoint for one page.
test("a server error is not reported as a missing status page", async ({
  page,
}) => {
  let down = true;
  await page.route("**/api/status/example", (route) =>
    down
      ? route.fulfill({ status: 502, body: "Bad Gateway" })
      : route.fulfill({ json: publicPage("Back again") }),
  );
  for (const path of ["/status/example", "/status/example/history"]) {
    down = true;
    await page.goto(`${BASE_URL}${path}`);
    await expect(page.getByText(/could not be loaded/)).toBeVisible();
    await expect(page.getByText(/not found or unpublished/)).toHaveCount(0);
    down = false;
    await page.getByRole("button", { name: "Try again" }).click();
    await expect(
      page.getByRole("heading", { name: "Example status" }),
    ).toBeVisible();
  }

  // The real hub has no such page.
  await page.goto(`${BASE_URL}/status/${uniqueName("none").toLowerCase()}`);
  await expect(
    page.getByText("Status page not found or unpublished."),
  ).toBeVisible();
});

test("a public status page applies its custom CSS and shows the tags it asks for", async ({
  browser,
  page,
}) => {
  await loginViaUI(page);
  const monitor = await createHttpMonitorViaApi(
    page,
    await authToken(page),
    uniqueName("Tagged"),
  );
  const tag = await post<{ id: number }>(page, "/tags", {
    name: uniqueName("region"),
    color: "#3366ff",
  });
  await post(page, `/monitors/${monitor.id}/tags`, {
    tag_id: tag.id,
    value: "singapore",
  });
  const publish = async (showTags: boolean) => {
    const slug = uniqueName("styled").toLowerCase();
    const created = await post<{ id: number }>(page, "/status-pages", {
      title: uniqueName("Styled"),
      slug,
      show_tags: showTags,
      custom_css: ".status-page h1 { letter-spacing: 7px }",
    });
    await post(page, `/status-pages/${created.id}/monitors`, {
      monitor_id: monitor.id,
    });
    return slug;
  };
  const withTags = await publish(true);
  const withoutTags = await publish(false);

  const anonymous = await browser.newContext();
  try {
    const visitor = await anonymous.newPage();
    await visitor.goto(`${BASE_URL}/status/${withTags}`);
    await expect(visitor.getByText(monitor.name)).toBeVisible();
    await expect(visitor.getByTestId("public-tags")).toContainText("singapore");
    await expect(visitor.locator("h1")).toHaveCSS("letter-spacing", "7px");

    await visitor.goto(`${BASE_URL}/status/${withoutTags}`);
    await expect(visitor.getByText(monitor.name)).toBeVisible();
    await expect(visitor.getByText("singapore")).toHaveCount(0);
  } finally {
    await anonymous.close();
  }
});
