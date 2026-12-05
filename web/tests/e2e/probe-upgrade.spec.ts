import { expect, test } from "@playwright/test";
import { BASE_URL, loginViaUI } from "./helpers";

const probe = "6f2d978a-26ab-4bae-a125-a1ad324dd9cf";
test("managed upgrade needs restart confirmation; lost POST acknowledgement resumes by GET", async ({
  page,
}) => {
  await loginViaUI(page);
  const base = `**/api/probes/${probe}`;
  await page.route(base, (route) =>
    route.fulfill({
      json: {
        id: probe,
        key: "edge",
        name: "Edge",
        location: "Lab",
        revision: 1,
        enabled: true,
        kind: "remote",
        enrollment_state: "active",
        connection_status: "online",
        execution_status: "ready",
        capabilities: [],
        diagnostics: { config: {} },
      },
    }),
  );
  await page.route(`${base}/check-files`, (route) =>
    route.fulfill({
      json: {
        operation_id: probe,
        install_version: "1.0.0",
        staged_version: "1.1.0",
        architecture: "amd64",
        staged_architecture: "amd64",
        helper: "verified",
        runtime: "verified",
        marker: "verified",
        unit: "verified",
      },
    }),
  );
  let posted = 0,
    observed = 0,
    id = "";
  await page.route(`${base}/upgrade`, (route) => {
    posted++;
    const input = route.request().postDataJSON();
    expect(Object.keys(input).sort()).toEqual([
      "private_key",
      "target_version",
      "upgrade_id",
    ]);
    expect(input.target_version).toBe("1.1.0");
    id = input.upgrade_id;
    return route.abort();
  });
  await page.route(`${base}/upgrades/*`, (route) => {
    expect(route.request().method()).toBe("GET");
    expect(route.request().url().endsWith(id)).toBe(true);
    observed++;
    return route.fulfill({
      json: {
        probe_id: probe,
        upgrade_id: id,
        previous_version: "1.0.0",
        target_version: "1.1.0",
        status: "rolled_back",
      },
    });
  });
  await page.goto(`${BASE_URL}/probes/${probe}`);
  await page.getByRole("button", { name: "Check remote install" }).click();
  await page
    .getByLabel("Deployment private key", { exact: true })
    .fill("fixture input");
  await page.getByRole("button", { name: "Check files", exact: true }).click();
  const submit = page.getByRole("button", {
    name: "Restart into 1.1.0",
    exact: true,
  });
  await expect(submit).toBeDisabled();
  await page
    .getByLabel("Deployment private key (used once, never stored)")
    .fill("fixture input");
  await expect(submit).toBeDisabled();
  await page
    .getByRole("checkbox", { name: /I understand the probe service restarts/ })
    .check();
  await submit.click();
  await expect(
    page.getByText(/The request failed before a receipt arrived/),
  ).toBeVisible();
  await page.reload();
  await page.getByRole("button", { name: "Check remote install" }).click();
  await page.getByLabel("Look up an upgrade by operation ID").fill(id);
  await page.getByRole("button", { name: "Read stored status" }).click();
  await expect(
    page.getByText(/Rolled back: the restart did not complete/),
  ).toBeVisible();
  expect(posted).toBe(1);
  expect(observed).toBe(1);
});
