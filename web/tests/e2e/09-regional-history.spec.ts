import { expect, test } from "@playwright/test";
import {
  API_BASE,
  BASE_URL,
  authToken,
  createHttpMonitorViaApi,
  loginViaUI,
  uniqueName,
} from "./helpers.js";

// Registration identity: the operator-supplied key is a human label; the
// canonical probe id is assigned by the hub and returned in the 201 view.
const PROBE_KEY = "vm-sg";

/**
 * M5 regional history/latency-selection UI.
 *
 * Overall health has no response time of its own (section 7.2), so the overall
 * view draws each region's measured latency on one chart, never a pooled value,
 * and the region picker narrows it to one region.
 */
test("multi-probe monitor draws one response-time line per region and narrows to one region", async ({
  page,
}) => {
  await loginViaUI(page);
  const token = await authToken(page);
  const monitor = await createHttpMonitorViaApi(
    page,
    token,
    uniqueName("regional-ui"),
  );

  const probeRes = await page.request.post(`${API_BASE}/api/probes`, {
    headers: { Authorization: `Bearer ${token}` },
    data: {
      key: PROBE_KEY,
      name: "Singapore",
      location: "SG",
      endpoint: "sg.example:8443",
      tls_fingerprint: "a".repeat(64),
    },
  });
  expect(probeRes.ok(), await probeRes.text()).toBe(true);
  const probe = (await probeRes.json()) as { id: string };
  expect(probe.id).toBeTruthy();

  const putRes = await page.request.put(
    `${API_BASE}/api/monitors/${monitor.id}/probes`,
    {
      headers: { Authorization: `Bearer ${token}` },
      data: {
        expected_revision: "1",
        probe_ids: ["local", probe.id],
        health_policy: "any_down",
        alert_delivery: "regional",
      },
    },
  );
  expect(putRes.ok(), await putRes.text()).toBe(true);

  // Fixed latency, so the lines and averages are known.
  await page.route("**/heartbeats/chart?*", async (route) => {
    const region = /\/probes\/([^/]+)\/heartbeats/.exec(route.request().url());
    if (!region) return route.fallback();
    const avg = region[1] === "local" ? 40 : 120;
    const width = 15 * 60_000;
    const last = Math.floor(Date.now() / width) * width;
    const response = await route.fetch();
    await route.fulfill({
      response,
      json: {
        ...(await response.json()),
        buckets: Array.from({ length: 40 }, (_, i) => ({
          time: new Date(last - (39 - i) * width).toISOString(),
          avg,
          min: avg,
          max: avg,
          count: 15,
        })),
      },
    });
  });

  await page.goto(`${BASE_URL}/monitors/${monitor.id}`);

  // Both regions are on one chart, each with its own average.
  const legend = page.getByTestId("region-legend");
  await expect(legend).toContainText("Local avg. 40 ms", { timeout: 15_000 });
  await expect(legend).toContainText("Singapore avg. 120 ms");
  await expect(page.getByTestId("region-line")).toHaveCount(2);
  await expect(page.getByTestId("latency-unavailable-hint")).toHaveCount(0);

  // The tooltip reads both regions at the same time.
  await page.getByTestId("region-hover").hover();
  const tooltip = page.getByTestId("region-tooltip");
  await expect(tooltip).toContainText("40 ms");
  await expect(tooltip).toContainText("120 ms");

  // Latency selection: the region picker offers overall plus each member.
  const picker = page.getByLabel("Region", { exact: true });
  await expect(picker).toBeVisible();
  await picker.click();
  await expect(
    page.getByRole("option", { name: "All regions (overall)" }),
  ).toBeVisible();
  await page.keyboard.press("Escape");

  // One region: its own chart, without the other region's line.
  await picker.click();
  await page.getByRole("option", { name: "Singapore" }).click();
  await expect(legend).toHaveCount(0, { timeout: 15_000 });
  await expect(page.getByTestId("region-line")).toHaveCount(0);

  // Switching back restores both.
  await picker.click();
  await page.getByRole("option", { name: "All regions (overall)" }).click();
  await expect(page.getByTestId("region-line")).toHaveCount(2, {
    timeout: 15_000,
  });

  // A slow region never holds back the others; once it fails, it says so.
  const slow = Promise.withResolvers<void>();
  await page.route("**/probes/local/heartbeats/chart?*", async (route) => {
    await slow.promise;
    await route.fulfill({ status: 500, json: { message: "boom" } });
  });
  await page.reload();
  await expect(legend).toContainText("Singapore avg. 120 ms", {
    timeout: 15_000,
  });
  await expect(legend).toContainText("Local Loading");
  slow.resolve();
  await expect(legend).toContainText("Local couldn't load");
  await expect(page.getByTestId("region-line")).toHaveCount(1);
});
