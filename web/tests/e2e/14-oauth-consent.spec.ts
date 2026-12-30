import { expect, test, type Page, type Request } from "@playwright/test";
import {
  ADMIN_PASSWORD,
  ADMIN_USERNAME,
  BASE_URL,
  loginViaUI,
} from "./helpers";

// The consent endpoints are mounted only in test routers until the whole
// OAuth runtime ships, so the real server must report them as not enabled.
// The decision flows below stub only those two endpoints and the client
// callback; sign-in, session and account lookup use the real backend.

const CALLBACK = "http://127.0.0.1:8001/callback";
const review = (overrides: Record<string, unknown> = {}) => ({
  review_id: "R".repeat(43),
  user_id: 1,
  client_id: "desktop",
  client_name: "Desktop Client",
  redirect_uri: CALLBACK,
  resource: "https://phoenix.example/api/mcp",
  scope: "mcp:read",
  expires_in: 540,
  ...overrides,
});

async function signedInUserId(page: Page): Promise<number> {
  const token = await page.evaluate(() => localStorage.getItem("phoenix_jwt"));
  const res = await page.request.get(`${BASE_URL}/api/auth/me`, {
    headers: { Authorization: `Bearer ${token}` },
  });
  return (await res.json()).user.id;
}

async function stubConsent(
  page: Page,
  body: unknown,
  decision: (req: Request) => { status: number; body?: unknown },
) {
  const decisions: string[] = [];
  await page.route("**/api/auth/mcp-consent/review", (route) =>
    route.fulfill({
      status: 200,
      contentType: "application/json",
      body: JSON.stringify(body),
    }),
  );
  await page.route("**/api/auth/mcp-consent/decision", (route) => {
    decisions.push(route.request().postData() ?? "");
    const { status, body } = decision(route.request());
    return route.fulfill({
      status,
      contentType: "application/json",
      body: body === undefined ? "" : JSON.stringify(body),
    });
  });
  await page.route(`${CALLBACK}**`, (route) =>
    route.fulfill({
      status: 200,
      contentType: "text/html",
      body: "<h1>Callback reached</h1>",
    }),
  );
  return decisions;
}

const heading = (page: Page) => page.getByRole("heading", { level: 1 });

test("sign-in continues only to the fixed consent page, where connections stay disabled", async ({
  page,
}) => {
  await page.goto(`${BASE_URL}/oauth/consent`);
  await page.waitForURL("**/login?continue=oauth-consent");
  await expect(
    page.getByRole("heading", { name: "Sign in to continue" }),
  ).toBeVisible();

  await page.locator("#login-username").fill(ADMIN_USERNAME);
  await page.locator("#login-password").fill(ADMIN_PASSWORD);
  await page.getByRole("button", { name: "Sign in", exact: true }).click();
  await page.waitForURL("**/oauth/consent");
  await expect(heading(page)).toHaveText(
    "Application connections aren't enabled",
  );
  await expect(page.getByRole("button", { name: "Allow" })).toHaveCount(0);

  // An ordinary sign-in in the same tab still lands on the dashboard.
  await page.evaluate(() => localStorage.removeItem("phoenix_jwt"));
  await loginViaUI(page);
  await expect(page).toHaveURL(/\/dashboard$/);
});

test("allowing sends one exact decision and returns to the registered callback", async ({
  page,
}) => {
  await loginViaUI(page);
  const uid = await signedInUserId(page);
  const callback = `${CALLBACK}?code=c0de&iss=https%3A%2F%2Fphoenix.example&state=opaque`;
  const decisions = await stubConsent(page, review({ user_id: uid }), () => ({
    status: 200,
    body: { redirect_uri: callback },
  }));

  await page.goto(`${BASE_URL}/oauth/consent`);
  await expect(heading(page)).toHaveText(
    "Desktop Client wants to connect to Phoenix",
  );
  await expect(page.getByText(`Signed in as ${ADMIN_USERNAME}`)).toBeVisible();
  await expect(page.getByText(CALLBACK, { exact: true })).toBeVisible();
  await expect(
    page.getByText("https://phoenix.example/api/mcp", { exact: true }),
  ).toBeVisible();
  await expect(
    page.getByText("Use your administrator privileges"),
  ).toBeVisible();
  await expect(
    page.getByText(/This request expires in \d:\d\d\./),
  ).toBeVisible();
  await page.screenshot({
    path: "test-results/oauth-consent-desktop.png",
    fullPage: true,
  });

  await Promise.all([
    page.waitForURL(callback),
    page.getByRole("button", { name: "Allow" }).click(),
  ]);
  await expect(
    page.getByRole("heading", { name: "Callback reached" }),
  ).toBeVisible();
  expect(decisions).toEqual([
    `{"review_id":"${"R".repeat(43)}","decision":"allow"}`,
  ]);
});

test("an administrator chooses what the app may do, starting from read only", async ({
  page,
}) => {
  await loginViaUI(page);
  const callback = `${CALLBACK}?code=c0de&iss=https%3A%2F%2Fphoenix.example&state=opaque`;
  const decisions = await stubConsent(
    page,
    review({
      user_id: await signedInUserId(page),
      options: ["regional:read", "mcp"],
    }),
    () => ({ status: 200, body: { redirect_uri: callback } }),
  );

  await page.goto(`${BASE_URL}/oauth/consent`);
  const regional = page.getByRole("checkbox", {
    name: "Read regional health and incidents",
  });
  const write = page.getByRole("checkbox", { name: "Make changes" });
  await expect(regional).not.toBeChecked();
  await expect(write).not.toBeChecked();
  await expect(page.getByText("mcp:read", { exact: true })).toBeVisible();
  await expect(
    page.getByText("Change monitors, settings or any other data"),
  ).toBeVisible();

  await page.getByText("Make changes", { exact: true }).click();
  await regional.focus();
  await page.keyboard.press("Space");
  await expect(
    page.getByText("mcp:read regional:read mcp", { exact: true }),
  ).toBeVisible();
  await expect(page.getByText("Change anything else, such as")).toBeVisible();
  await page.screenshot({
    path: "test-results/oauth-consent-choices.png",
    fullPage: true,
  });
  await page.setViewportSize({ width: 390, height: 844 });
  await page.screenshot({
    path: "test-results/oauth-consent-choices-mobile.png",
    fullPage: true,
  });
  await regional.uncheck();

  await Promise.all([
    page.waitForURL(callback),
    page.getByRole("button", { name: "Allow" }).click(),
  ]);
  expect(decisions).toEqual([
    `{"review_id":"${"R".repeat(43)}","decision":"allow","scope":"mcp:read mcp"}`,
  ]);
});

test("an unclear answer is final and never sent again", async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 844 });
  await loginViaUI(page);
  const decisions = await stubConsent(
    page,
    review({ user_id: await signedInUserId(page) }),
    () => ({ status: 503 }),
  );

  await page.goto(`${BASE_URL}/oauth/consent`);
  await expect(page.getByRole("button", { name: "Deny" })).toBeEnabled();
  await page.screenshot({
    path: "test-results/oauth-consent-mobile.png",
    fullPage: true,
  });
  await page.getByRole("button", { name: "Deny" }).dblclick();

  await expect(heading(page)).toHaveText("We couldn't confirm your decision");
  await expect(page.getByRole("alert")).toContainText(
    "return to Desktop Client and start the connection again",
  );
  for (const name of [
    "Allow",
    "Deny",
    "Check again",
    "Review again",
    "Try again",
  ]) {
    await expect(page.getByRole("button", { name })).toHaveCount(0);
  }
  await page.waitForTimeout(1500);
  expect(decisions).toHaveLength(1);
});

test("an expired request or a changed account cannot be decided", async ({
  page,
}) => {
  await loginViaUI(page);
  const uid = await signedInUserId(page);
  const decisions = await stubConsent(
    page,
    review({ user_id: uid, expires_in: 2 }),
    () => ({ status: 200 }),
  );

  await page.goto(`${BASE_URL}/oauth/consent`);
  await expect(page.getByRole("button", { name: "Allow" })).toBeVisible();
  await expect(heading(page)).toHaveText("This request expired", {
    timeout: 5_000,
  });
  await expect(page.getByRole("button", { name: "Allow" })).toHaveCount(0);

  await page.unroute("**/api/auth/mcp-consent/review");
  await page.route("**/api/auth/mcp-consent/review", (route) =>
    route.fulfill({
      status: 200,
      contentType: "application/json",
      body: JSON.stringify(review({ user_id: uid })),
    }),
  );
  await page.reload();
  await expect(page.getByRole("button", { name: "Allow" })).toBeEnabled();
  // Another tab signed in as someone else: this tab's review no longer applies.
  await page.evaluate(() =>
    localStorage.setItem("phoenix_jwt", "another-session"),
  );
  await page.getByRole("button", { name: "Allow" }).click();
  await expect(heading(page)).toHaveText("Your account changed in another tab");
  expect(decisions).toHaveLength(0);
});
