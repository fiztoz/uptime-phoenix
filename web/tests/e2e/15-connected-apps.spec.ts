import { expect, test, type Page } from "@playwright/test";
import { BASE_URL, loginViaUI } from "./helpers";

// Connected Applications is mounted only in test routers until the OAuth
// runtime ships, so the real server answers 404 and the settings page must not
// offer the section at all. The other cases stub only the two endpoints;
// sign-in, settings and the confirm dialog are real.

const LIST = "**/api/auth/connected-applications";
const app = (id: number, overrides: Record<string, unknown> = {}) => ({
  grant_id: String(id),
  client_id: "desktop",
  client_name: "Desktop Client",
  effective_scope: "mcp:read",
  issued_at: "2026-12-01T08:00:00Z",
  expires_at: "2026-12-31T08:00:00Z",
  last_used_at: null,
  ...overrides,
});

function section(page: Page) {
  return page.getByTestId("connected-apps-section");
}

function row(page: Page, id: number) {
  return page.locator(
    `[data-testid="connected-app-row"][data-grant-id="${id}"]`,
  );
}

async function confirmDisconnect(page: Page) {
  const dialog = page.getByRole("alertdialog");
  await expect(dialog).toContainText("It loses access right away.");
  await dialog.getByRole("button", { name: "Disconnect", exact: true }).click();
}

test("the settings page leaves connected apps out while the backend is disabled", async ({
  page,
}) => {
  await loginViaUI(page);
  const probe = page.waitForResponse(
    (r) => new URL(r.url()).pathname === "/api/auth/connected-applications",
  );
  await page.goto(`${BASE_URL}/settings`);
  expect((await probe).status()).toBe(404);
  await expect(page.getByRole("heading", { name: "Profile" })).toBeVisible();
  await expect(section(page)).toHaveCount(0);
  await expect(
    page
      .getByRole("navigation", { name: "Settings sections" })
      .getByRole("link", { name: "Connected apps" }),
  ).toHaveCount(0);
});

test("connections page by exact cursor and each one disconnects on its own", async ({
  page,
}) => {
  await loginViaUI(page);
  const lists: string[] = [];
  const deletes: string[] = [];
  await page.route(`${LIST}*`, (route) => {
    const url = new URL(route.request().url());
    lists.push(url.search);
    const first = Array.from({ length: 50 }, (_, i) =>
      app(200 - i, {
        last_used_at: i === 0 ? "2026-12-18T10:00:00Z" : null,
        effective_scope: i === 1 ? "mcp:read regional:read mcp" : "mcp:read",
      }),
    );
    const body =
      url.search === ""
        ? { applications: first, next_before_id: "151" }
        : {
            applications: [
              app(40),
              app(12, {
                client_id: "retired-tool",
                client_name: null,
                effective_scope: null,
              }),
            ],
          };
    return route.fulfill({
      status: 200,
      contentType: "application/json",
      body: JSON.stringify(body),
    });
  });
  await page.route(`${LIST}/*`, (route) => {
    deletes.push(
      `${route.request().method()} ${new URL(route.request().url()).pathname}`,
    );
    return route.fulfill({ status: 204 });
  });

  await page.goto(`${BASE_URL}/settings`);
  await expect(section(page)).toBeVisible();
  await expect(
    page
      .getByRole("navigation", { name: "Settings sections" })
      .getByRole("link", { name: "Connected apps" }),
  ).toBeVisible();
  await expect(page.getByTestId("connected-app-row")).toHaveCount(50);
  await expect(row(page, 200)).toContainText("Read only");
  await expect(row(page, 199)).toContainText(
    "Read · Regional health and incidents · Make changes",
  );

  await section(page).getByRole("button", { name: "Show more" }).click();
  await expect(page.getByTestId("connected-app-row")).toHaveCount(52);
  expect(lists).toEqual(["", "?before_id=151"]);
  await expect(
    section(page).getByRole("button", { name: "Show more" }),
  ).toHaveCount(0);

  // A registration that changed is labelled, keeps its ID visible, and still disconnects.
  const retired = row(page, 12);
  await expect(retired).toContainText("retired-tool");
  await expect(retired).toContainText("No longer configured");
  await retired.screenshot({
    path: "test-results/connected-apps-retired-row.png",
  });
  await row(page, 200).screenshot({
    path: "test-results/connected-apps-desktop.png",
  });

  // Cancelling sends nothing.
  await retired
    .getByRole("button", { name: "Disconnect retired-tool" })
    .click();
  await page
    .getByRole("alertdialog")
    .getByRole("button", { name: "Cancel" })
    .click();
  expect(deletes).toEqual([]);

  await retired
    .getByRole("button", { name: "Disconnect retired-tool" })
    .click();
  await confirmDisconnect(page);
  await expect(retired).toHaveCount(0);
  await expect(page.getByText("retired-tool disconnected")).toBeVisible();
  expect(deletes).toEqual(["DELETE /api/auth/connected-applications/12"]);
  // Same client, separate connection: untouched.
  await expect(row(page, 40)).toBeVisible();
});

test("an unclear disconnect keeps the row and is never resent automatically", async ({
  page,
}) => {
  await page.setViewportSize({ width: 390, height: 844 });
  await loginViaUI(page);
  const deletes: number[] = [];
  await page.route(`${LIST}*`, (route) =>
    route.fulfill({
      status: 200,
      contentType: "application/json",
      body: JSON.stringify({ applications: [app(7)] }),
    }),
  );
  await page.route(`${LIST}/*`, (route) => {
    deletes.push(Date.now());
    // The first answer is lost; the manual retry finds the grant already gone.
    return route.fulfill({ status: deletes.length === 1 ? 503 : 404 });
  });

  await page.goto(`${BASE_URL}/settings#connected-apps`);
  await expect(row(page, 7)).toBeVisible();
  await section(page).screenshot({
    path: "test-results/connected-apps-mobile.png",
  });

  await row(page, 7)
    .getByRole("button", { name: "Disconnect Desktop Client" })
    .click();
  await confirmDisconnect(page);
  await expect(
    page.getByText("We couldn't confirm the disconnect."),
  ).toBeVisible();
  await expect(row(page, 7)).toBeVisible();
  await page.waitForTimeout(1500);
  expect(deletes).toHaveLength(1);

  await row(page, 7)
    .getByRole("button", { name: "Disconnect Desktop Client" })
    .click();
  await confirmDisconnect(page);
  await expect(row(page, 7)).toHaveCount(0);
  await expect(
    page.getByText("Desktop Client was already disconnected"),
  ).toBeVisible();
  expect(deletes).toHaveLength(2);
  await expect(
    page.getByText("No apps are connected to your account."),
  ).toBeVisible();
});

test("connecting an app shows its command and then the new connection", async ({
  page,
}) => {
  await loginViaUI(page);
  const address = "https://phoenix.example/api/mcp";
  const claude = "https://claude.ai/oauth/claude-code-client-metadata";
  await page.route("**/.well-known/oauth-authorization-server", (route) =>
    route.fulfill({
      json: {
        issuer: "https://phoenix.example",
        client_id_metadata_document_supported: true,
      },
    }),
  );
  let applications = [app(7)];
  await page.route(`${LIST}*`, (route) =>
    route.fulfill({ json: { applications } }),
  );
  await page.setViewportSize({ width: 390, height: 844 });
  await page.goto(`${BASE_URL}/settings#connected-apps`);
  await page.getByTestId("connect-app-toggle").click();

  // Every command fits the card, with its Copy button, on a phone.
  const panel = page.getByTestId("connect-app");
  const command = page.getByTestId("connect-app-command");
  const copy = panel.getByRole("button");
  for (const name of ["Codex", "Pi", "Hermes", "Antigravity", "Claude Code"]) {
    await panel.getByText(name, { exact: true }).click();
    await expect(command).toContainText(address);
    // Focusing the hidden radio once scrolled the whole page away.
    await expect(panel.getByText(name, { exact: true })).toBeInViewport();
    const card = (await panel.boundingBox())!;
    for (const part of [command, copy]) {
      const box = (await part.boundingBox())!;
      expect(box.x).toBeGreaterThanOrEqual(card.x);
      expect(box.x + box.width).toBeLessThanOrEqual(card.x + card.width);
    }
  }

  // A connection that was already there is not mistaken for the new one.
  await copy.click();
  await expect(page.getByTestId("connect-app-waiting")).toBeVisible();
  applications = [
    app(8, { client_id: claude, client_name: "Claude Code" }),
    app(7),
  ];
  await expect(page.getByTestId("connect-app-done")).toHaveText(
    "Claude Code is connected",
  );
  await expect(row(page, 8)).toBeVisible();
  await expect(row(page, 7)).toBeVisible();
});

test("the section links keep the menu in place", async ({ page }) => {
  await loginViaUI(page);
  await page.route(`${LIST}*`, (route) =>
    route.fulfill({
      json: {
        applications: [app(7)],
      },
    }),
  );
  await page.goto(`${BASE_URL}/settings`);
  await expect(row(page, 7)).toBeVisible();

  // A never-used app has a label only for screen readers. Such labels once
  // stretched the page frame, so jumping to a section scrolled the menu away.
  const frame = page.locator(".app-glow");
  const links = page
    .getByRole("navigation", { name: "Settings sections" })
    .getByRole("link");
  const names = await links.allInnerTexts();
  expect(names).toContain("Connected apps");
  for (const name of names) {
    await links.filter({ hasText: name }).first().click();
    expect(
      await frame.evaluate((e) => [
        e.scrollTop,
        e.scrollHeight - e.clientHeight,
      ]),
      name,
    ).toEqual([0, 0]);
  }
});
