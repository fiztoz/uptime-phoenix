import { expect, test } from "@playwright/test";
import { BASE_URL, loginViaUI } from "./helpers";

const pins = {
  helper: {
    version: "8.7.6",
    architecture: "arm64",
    sha256: "a".repeat(64),
    size: 7001,
  },
  runtime: {
    version: "8.7.6",
    architecture: "arm64",
    sha256: "b".repeat(64),
    size: 8002,
  },
};
const fingerprint = `SHA256:${"A".repeat(43)}`;
const op = "7b0d6c4e-2a53-4f7b-9d3e-5c1a8e4f6b20";

function receipt(status: string, id: string, probeID?: string) {
  return {
    operation_id: id,
    status,
    failed_phase: null,
    error: null,
    probe_id: probeID ?? null,
  };
}

test("probe setup uses hub-staged pins and waits for install and enrollment", async ({
  page,
}) => {
  await loginViaUI(page);
  const calls: string[] = [];
  let id = "";
  await page.route("**/api/probe-setup/profile", (route) =>
    route.fulfill({ json: pins }),
  );
  await page.route("**/api/probe-host-bootstraps", async (route) => {
    calls.push("prepare");
    expect(route.request().postDataJSON()).toMatchObject({
      ssh_address: "probe.example.invalid:22",
      host_key_fingerprint: fingerprint,
      helper_version: pins.helper.version,
      helper_architecture: pins.helper.architecture,
      helper_sha256: pins.helper.sha256,
      helper_size: pins.helper.size,
    });
    await route.fulfill({ json: { status: "verified" } });
  });
  await page.route(/\/api\/probe-installs(?:\/.*)?$/, async (route) => {
    const path = new URL(route.request().url()).pathname;
    const method = route.request().method();
    if (path === "/api/probe-installs" && method === "POST") {
      calls.push("install");
      const body = route.request().postDataJSON();
      id = body.operation_id;
      expect(id).toMatch(/^[a-f0-9-]{36}$/);
      expect(body).toMatchObject({
        mode: "systemd",
        listen_port: 9443,
        ssh_user: "root",
        host_key_fingerprint: fingerprint,
        binary_version: pins.runtime.version,
        binary_architecture: pins.runtime.architecture,
        binary_sha256: pins.runtime.sha256,
        binary_size: pins.runtime.size,
      });
      await route.fulfill({ status: 202, json: receipt("queued", id) });
    } else if (path === `/api/probe-installs/${id}` && method === "GET") {
      calls.push("observe install");
      await route.fulfill({
        json: { ...receipt("resources_ready", id), listen_port: 9443 },
      });
    } else if (
      path === `/api/probe-installs/${id}/activate` &&
      method === "POST"
    ) {
      calls.push("activate");
      expect(route.request().postDataJSON()).toMatchObject({
        probe_key: "edge-01",
        name: "Edge East",
        location: "East",
        listen_port: 9443,
      });
      await route.fulfill({ status: 202, json: receipt("queued", id) });
    } else if (
      path === `/api/probe-installs/${id}/activation` &&
      method === "GET"
    ) {
      calls.push("observe activation");
      await route.fulfill({ json: receipt("active", id, op) });
    } else {
      await route.abort();
      throw new Error(`Unexpected setup request: ${method} ${path}`);
    }
  });

  await page.goto(`${BASE_URL}/probes`);
  await page.getByRole("button", { name: "Set up probe", exact: true }).click();
  const wizard = page.getByRole("region", { name: "Set up probe" });
  await expect(
    wizard.getByText(
      "Hub-staged artifacts: helper 8.7.6, runtime 8.7.6 (Linux arm64).",
    ),
  ).toBeVisible();
  await expect(wizard.getByLabel("Helper SHA-256")).toHaveCount(0);
  await expect(wizard.getByLabel("Helper version")).toHaveCount(0);
  await wizard
    .getByLabel("Host", { exact: true })
    .fill("probe.example.invalid");
  await wizard
    .getByLabel("SSH password", { exact: true })
    .fill("mock-input-only");
  await wizard.getByLabel("Host key fingerprint").fill(fingerprint);
  await wizard.getByLabel("Deployment private key").fill("mock-input-only");
  await wizard
    .getByRole("button", { name: "Prepare host", exact: true })
    .click();
  await expect(
    wizard.getByText("Host prepared and the restricted key verified."),
  ).toBeVisible();
  await expect(wizard.getByLabel("SSH password", { exact: true })).toHaveCount(
    0,
  );
  await expect(wizard.getByLabel("Deployment private key")).toHaveValue("");
  await wizard.getByLabel("Deployment private key").fill("mock-input-only");
  await wizard.getByLabel("Probe listen port").fill("9443");
  await wizard
    .getByRole("button", { name: "Install runtime", exact: true })
    .click();
  await wizard.getByLabel("Unique probe key").fill("edge-01");
  await wizard.getByLabel("Display name").fill("Edge East");
  await wizard.getByLabel("Location").fill("East");
  await expect(wizard.getByLabel("Deployment private key")).toHaveValue("");
  await wizard.getByLabel("Deployment private key").fill("mock-input-only");
  await wizard
    .getByRole("button", { name: "Activate and enroll", exact: true })
    .click();
  await expect(wizard.getByText("Probe is active and enrolled.")).toBeVisible();
  expect(calls).toEqual([
    "prepare",
    "install",
    "observe install",
    "activate",
    "observe activation",
  ]);
});

test("resuming a ready install uses its stored port, without redispatching install", async ({
  page,
}) => {
  await loginViaUI(page);
  const methods: string[] = [];
  await page.route("**/api/probe-setup/profile", (route) =>
    route.fulfill({ json: pins }),
  );
  await page.route(/\/api\/probe-installs(?:\/.*)?$/, async (route) => {
    const path = new URL(route.request().url()).pathname;
    methods.push(route.request().method());
    if (path.endsWith("/activation")) {
      await route.fulfill({
        status: 404,
        json: { code: "activation_not_found" },
      });
    } else if (path.endsWith("/activate")) {
      expect(route.request().postDataJSON().listen_port).toBe(10443);
      await route.fulfill({ json: receipt("active", op) });
    } else {
      await route.fulfill({
        json: { ...receipt("resources_ready", op), listen_port: 10443 },
      });
    }
  });
  await page.goto(`${BASE_URL}/probes`);
  await page.getByRole("button", { name: "Set up probe", exact: true }).click();
  const wizard = page.getByRole("region", { name: "Set up probe" });
  await wizard.getByRole("button", { name: "Resume an install" }).click();
  await wizard.getByLabel("Install operation ID").fill(op);
  await wizard.getByRole("button", { name: "Check status" }).click();
  await expect(wizard.getByText(/TCP port 10443/)).toBeVisible();
  expect(methods).toEqual(["GET", "GET"]);
  await wizard.getByLabel("Unique probe key").fill("edge-01");
  await wizard.getByLabel("Display name").fill("East");
  await wizard.getByLabel("Location").fill("East");
  await wizard.getByLabel("Deployment private key").fill("mock-input-only");
  await wizard
    .getByRole("button", { name: "Activate and enroll", exact: true })
    .click();
  await expect(wizard.getByText("Probe is active and enrolled.")).toBeVisible();
  expect(methods).toEqual(["GET", "GET", "POST"]);
});

test("an install can be resumed without a profile or repeat SSH submission", async ({
  page,
}) => {
  await loginViaUI(page);
  await page.route("**/api/probe-setup/profile", (route) =>
    route.fulfill({
      status: 503,
      json: { code: "probe_setup_profile_unavailable" },
    }),
  );
  const requests: string[] = [];
  await page.route(/\/api\/probe-installs(?:\/.*)?$/, (route) => {
    requests.push(route.request().method());
    const active = new URL(route.request().url()).pathname.endsWith(
      "/activation",
    );
    return route.fulfill({
      json: receipt(active ? "active" : "resources_ready", op),
    });
  });
  await page.goto(`${BASE_URL}/probes`);
  await page.getByRole("button", { name: "Set up probe", exact: true }).click();
  const wizard = page.getByRole("region", { name: "Set up probe" });
  await expect(wizard.getByRole("alert")).toContainText(
    "no staged setup profile",
  );
  await expect(
    wizard.getByRole("button", { name: "Prepare host", exact: true }),
  ).toHaveCount(0);
  await wizard.getByRole("button", { name: "Resume an install" }).click();
  const operation = wizard.getByLabel("Install operation ID");
  await operation.fill(op);
  expect(
    await operation.evaluate((el: HTMLInputElement) => el.validity.valid),
  ).toBe(true);
  await wizard.getByRole("button", { name: "Check status" }).click();
  await expect(wizard.getByText("Probe is active and enrolled.")).toBeVisible();
  expect(requests).toEqual(["GET", "GET"]);
});

test("failed enrollment receipt checks remote files without repeating activation", async ({
  page,
}) => {
  await loginViaUI(page);
  const methods: string[] = [];
  let unreachable = false;
  await page.route("**/api/probe-setup/profile", (route) =>
    route.fulfill({ json: pins }),
  );
  await page.route(/\/api\/probe-installs(?:\/.*)?$/, (route) => {
    const path = new URL(route.request().url()).pathname;
    methods.push(route.request().method());
    if (path === `/api/probe-installs/${op}/check-files`) {
      expect(Object.keys(route.request().postDataJSON())).toEqual([
        "private_key",
      ]);
      return unreachable
        ? route.fulfill({ status: 502, json: { code: "could_not_check" } })
        : route.fulfill({
            json: {
              operation_id: op,
              install_version: "8.6.0",
              staged_version: "8.7.6",
              staged_architecture: "arm64",
              architecture: "arm64",
              helper: "verified",
              runtime: "verified",
              marker: "missing",
              unit: "mismatch",
            },
          });
    }
    if (path.endsWith("/activation"))
      return route.fulfill({
        json: { ...receipt("failed", op), failed_phase: "enrollment" },
      });
    return route.fulfill({
      json: { ...receipt("resources_ready", op), mode: "systemd" },
    });
  });
  await page.goto(`${BASE_URL}/probes`);
  await page.getByRole("button", { name: "Set up probe", exact: true }).click();
  const wizard = page.getByRole("region", { name: "Set up probe" });
  await wizard.getByRole("button", { name: "Resume an install" }).click();
  await wizard.getByLabel("Install operation ID").fill(op);
  await wizard.getByRole("button", { name: "Check status" }).click();
  await wizard.getByRole("button", { name: "Check remote install" }).click();
  const form = wizard
    .locator("form")
    .filter({
      has: page.getByRole("button", { name: "Check files", exact: true }),
    });
  for (const failed of [false, true]) {
    unreachable = failed;
    await form.getByRole("textbox").fill("test input only");
    await form
      .getByRole("button", { name: "Check files", exact: true })
      .click();
    await expect(form.getByRole("textbox")).toHaveValue("");
    if (failed) {
      await expect(wizard.getByText(/Could not check\./)).toBeVisible();
      await expect(wizard.getByText("Missing", { exact: true })).toHaveCount(0);
    } else {
      await expect(wizard.getByText("Missing", { exact: true })).toBeVisible();
      await expect(
        wizard.getByText("Does not match", { exact: true }),
      ).toBeVisible();
    }
  }
  expect(methods).toEqual(["GET", "GET", "POST", "POST"]);
});
