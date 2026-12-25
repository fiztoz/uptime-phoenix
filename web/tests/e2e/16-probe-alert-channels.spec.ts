import { expect, test, type APIResponse, type Page } from "@playwright/test";
import {
  API_BASE,
  BASE_URL,
  authToken,
  loginViaUI,
  uniqueName,
} from "./helpers";

type Headers = Record<string, string>;

async function created<T>(response: APIResponse): Promise<T> {
  expect(response.ok(), await response.text()).toBe(true);
  return (await response.json()) as T;
}

/** Channels are never sent to here: the spec is about choosing them. */
async function createChannel(
  page: Page,
  headers: Headers,
  name: string,
  active = true,
): Promise<number> {
  const channel = await created<{ id: number }>(
    await page.request.post(`${API_BASE}/api/notifications`, {
      headers,
      data: {
        name,
        type: "webhook",
        active,
        config: { url: "http://127.0.0.1:3101/notify" },
      },
    }),
  );
  return channel.id;
}

async function createProbe(
  page: Page,
  headers: Headers,
  name: string,
): Promise<string> {
  const probe = await created<{ id: string }>(
    await page.request.post(`${API_BASE}/api/probes`, {
      headers,
      data: {
        probe_id: crypto.randomUUID(),
        key: uniqueName("alerts"),
        name,
        location: "SG",
        endpoint: "127.0.0.1:1",
        tls_fingerprint: "c".repeat(64),
      },
    }),
  );
  return probe.id;
}

async function savedList(page: Page, headers: Headers, probeId: string) {
  return created<{
    revision: string;
    channels: { notification_id: number; include_target: boolean }[];
  }>(
    await page.request.get(`${API_BASE}/api/probes/${probeId}/alert-channels`, {
      headers,
    }),
  );
}

test("admin sets, keeps through a conflict, and clears a probe's own alert channels", async ({
  page,
}) => {
  await loginViaUI(page);
  const headers = { Authorization: `Bearer ${await authToken(page)}` };
  const opsName = uniqueName("Ops");
  const lineName = uniqueName("SG team");
  const mutedName = uniqueName("Muted");
  const ops = await createChannel(page, headers, opsName);
  const line = await createChannel(page, headers, lineName);
  await createChannel(page, headers, mutedName, false);
  const probeName = uniqueName("Alert region");
  const probeId = await createProbe(page, headers, probeName);

  await page.goto(`${BASE_URL}/probes/${probeId}`);
  const section = page.getByRole("region", {
    name: "Alert channels",
    exact: true,
  });
  const state = section.getByTestId("probe-alert-channels-state");
  const save = section.getByRole("button", {
    name: "Save alert channels",
    exact: true,
  });
  const tick = (name: string) =>
    section.getByRole("checkbox", { name, exact: true });
  const target = (name: string) =>
    section.getByRole("checkbox", {
      name: `Include target: ${name}`,
      exact: true,
    });

  // No list: the page says what happens today and offers nothing to save.
  await expect(state).toContainText("No list is saved.");
  await expect(save).toBeDisabled();

  // Only disabled channels would silence the probe, so the page says so.
  await expect(tick(mutedName)).toHaveAccessibleDescription(
    "Webhook · Disabled",
  );
  await tick(mutedName).check();
  await expect(section).toContainText("Every ticked channel is disabled.");
  await tick(mutedName).uncheck();
  await expect(section).not.toContainText("Every ticked channel is disabled.");

  await tick(lineName).check();
  await target(lineName).uncheck();
  await save.click();
  await expect(section.getByRole("status")).toContainText(
    "Until the probe has this change, its alerts can still go to the previous channels.",
  );
  await expect(state).toContainText("A list is saved.");
  const first = await savedList(page, headers, probeId);
  expect(first.channels).toEqual([
    { notification_id: line, include_target: false },
  ]);
  await section.screenshot({ path: "/tmp/probe-alert-channels-desktop.png" });

  // The channel's page names the probe, so nobody deletes it unaware.
  await page.goto(`${BASE_URL}/notifications/${line}`);
  await expect(page.getByTestId("notification-assigned-probe")).toContainText(
    probeName,
  );

  await page.goto(`${BASE_URL}/probes/${probeId}`);
  await expect(tick(lineName)).toBeChecked();
  await expect(target(lineName)).not.toBeChecked();

  // Another admin saves first. This page must not overwrite that change.
  await created(
    await page.request.put(`${API_BASE}/api/probes/${probeId}/alert-channels`, {
      headers,
      data: {
        expected_revision: first.revision,
        channels: [{ notification_id: ops }],
      },
    }),
  );
  await tick(lineName).uncheck();
  await expect(section.getByRole("status")).toContainText(
    "Saving clears the list",
  );
  await save.click();
  await expect(section.getByRole("alert")).toContainText(
    "Someone else changed this list",
  );
  await expect(save).toBeDisabled();
  await expect(tick(lineName)).not.toBeChecked();
  expect((await savedList(page, headers, probeId)).channels).toEqual([
    { notification_id: ops, include_target: true },
  ]);
  await section
    .getByRole("button", { name: "Load latest list", exact: true })
    .click();
  await expect(section.getByRole("alert")).toHaveCount(0);
  await expect(tick(opsName)).toBeChecked();
  await expect(tick(lineName)).not.toBeChecked();

  // Clearing is an explicit empty list, back to each monitor's channels.
  await section
    .getByRole("button", { name: "Untick all", exact: true })
    .click();
  await save.click();
  await expect(state).toContainText("No list is saved.");
  expect((await savedList(page, headers, probeId)).channels).toEqual([]);

  // The API refuses a paused probe, so the page locks the list instead.
  await page.getByRole("button", { name: "Pause probe", exact: true }).click();
  await expect(section).toContainText("This probe is paused.");
  await expect(tick(opsName)).toBeDisabled();
  await page.getByRole("button", { name: "Resume probe", exact: true }).click();
  await expect(tick(opsName)).toBeEnabled();

  await page.setViewportSize({ width: 390, height: 844 });
  await tick(opsName).check();
  await section.screenshot({ path: "/tmp/probe-alert-channels-mobile.png" });
  expect(
    await page.evaluate(
      () => document.documentElement.scrollWidth <= window.innerWidth,
    ),
  ).toBe(true);
});

test("a probe paused during a save locks the list and keeps the choice", async ({
  page,
}) => {
  await loginViaUI(page);
  const headers = { Authorization: `Bearer ${await authToken(page)}` };
  const name = uniqueName("Ops");
  await createChannel(page, headers, name);
  const probeId = await createProbe(
    page,
    headers,
    uniqueName("Paused alert region"),
  );
  // Without live events, only the refused save can tell the page.
  await page.routeWebSocket(/\/ws(\?|$)/, () => {});
  await page.goto(`${BASE_URL}/probes/${probeId}`);
  const section = page.getByRole("region", {
    name: "Alert channels",
    exact: true,
  });
  const tick = section.getByRole("checkbox", { name, exact: true });
  const save = section.getByRole("button", {
    name: "Save alert channels",
    exact: true,
  });
  const refresh = page.getByRole("button", { name: "Refresh", exact: true });
  const paused = section.getByText("This probe is paused.");

  // Another admin pauses the probe while this save is on its way.
  let release = () => {};
  const held = new Promise<void>((resolve) => {
    release = resolve;
  });
  await page.route("**/alert-channels", async (route) => {
    if (route.request().method() === "PUT") await held;
    await route.continue();
  });
  await tick.check();
  await save.click();
  // A refresh now would load the list from before this save.
  await expect(refresh).toBeDisabled();
  const probe = await created<{
    name: string;
    location: string;
    revision: string;
  }>(await page.request.get(`${API_BASE}/api/probes/${probeId}`, { headers }));
  await created(
    await page.request.patch(`${API_BASE}/api/probes/${probeId}`, {
      headers,
      data: {
        name: probe.name,
        location: probe.location,
        enabled: false,
        revision: probe.revision,
      },
    }),
  );
  release();

  await expect(refresh).toBeEnabled();
  await expect(paused).toHaveCount(1);
  await expect(tick).toBeDisabled();
  await expect(tick).toBeChecked();
  await page.getByRole("button", { name: "Resume probe", exact: true }).click();
  await expect(paused).toHaveCount(0);
  await save.click();
  await expect(section.getByTestId("probe-alert-channels-state")).toContainText(
    "A list is saved.",
  );
});

test("a save refused for a pause that is already over says so", async ({
  page,
}) => {
  await loginViaUI(page);
  const headers = { Authorization: `Bearer ${await authToken(page)}` };
  const name = uniqueName("Ops");
  await createChannel(page, headers, name);
  const probeId = await createProbe(
    page,
    headers,
    uniqueName("Resumed alert region"),
  );
  // The probe was paused when the save arrived, but reloading it finds it
  // running again, so the paused note cannot explain the refusal.
  let refuse = true;
  await page.route("**/alert-channels", (route) =>
    refuse && route.request().method() === "PUT"
      ? route.fulfill({
          status: 409,
          json: { error: "the probe is disabled", code: "probe_disabled" },
        })
      : route.continue(),
  );
  await page.goto(`${BASE_URL}/probes/${probeId}`);
  const section = page.getByRole("region", {
    name: "Alert channels",
    exact: true,
  });
  const tick = section.getByRole("checkbox", { name, exact: true });
  const save = section.getByRole("button", {
    name: "Save alert channels",
    exact: true,
  });

  await tick.check();
  await save.click();
  await expect(section.getByRole("alert")).toContainText(
    "Could not save the alert channels.",
  );
  await expect(tick).toBeChecked();
  expect((await savedList(page, headers, probeId)).channels).toEqual([]);

  refuse = false;
  await save.click();
  await expect(section.getByTestId("probe-alert-channels-state")).toContainText(
    "A list is saved.",
  );
  await expect(section.getByRole("alert")).toHaveCount(0);
});

test("the Local probe and a user who is not an admin get no channel list", async ({
  page,
}) => {
  await loginViaUI(page);
  const headers = { Authorization: `Bearer ${await authToken(page)}` };
  const probeId = await createProbe(
    page,
    headers,
    uniqueName("Hidden alert region"),
  );
  const requests: string[] = [];
  page.on("request", (request) => {
    if (request.url().endsWith("/alert-channels")) requests.push(request.url());
  });
  await page.goto(`${BASE_URL}/probes/local`);
  await expect(
    page.getByRole("region", { name: "Alert channels", exact: true }),
  ).toContainText("Only a remote probe can have its own list.");

  const username = uniqueName("alerts-reader");
  await created(
    await page.request.post(`${API_BASE}/api/users`, {
      headers,
      data: { username, password: "ReaderPassword123!", is_admin: false },
    }),
  );
  await page.evaluate(() => localStorage.removeItem("phoenix_jwt"));
  await loginViaUI(page, username, "ReaderPassword123!");
  await page.goto(`${BASE_URL}/probes/${probeId}`);
  await expect(
    page.getByText("Probe management requires an administrator."),
  ).toBeVisible();
  await expect(
    page.getByRole("region", { name: "Alert channels", exact: true }),
  ).toHaveCount(0);
  expect(requests).toEqual([]);
});
