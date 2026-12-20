import { expect, test } from "@playwright/test";
import {
  API_BASE,
  BASE_URL,
  authToken,
  loginViaUI,
  uniqueName,
} from "./helpers";

test("an admin grants personal key access, reviews its owner and revokes the key", async ({
  browser,
  page,
}) => {
  await loginViaUI(page);
  const headers = { Authorization: `Bearer ${await authToken(page)}` };
  const username = uniqueName("key-owner");
  const password = "KeyOwnerPass123!";
  const create = await page.request.post(`${API_BASE}/api/users`, {
    headers,
    data: { username, password, active: true },
  });
  expect(create.ok()).toBe(true);
  const { user } = await create.json();
  const grantURL = `${API_BASE}/api/users/${user.id}/extension-access`;
  const retired = { extension_id: "retired-before-access-test", level: "read" };
  const seed = await page.request.put(grantURL, {
    headers,
    data: { grants: [retired] },
  });
  expect(seed.ok()).toBe(true);

  const own = await browser.newContext();
  try {
    await page.goto(`${BASE_URL}/settings#users`);
    const userRow = page.getByTestId("user-row").filter({ hasText: username });
    await userRow.getByTestId("user-access-btn").click();
    const editor = userRow.getByTestId("user-permission-editor");
    await editor
      .getByRole("switch", { name: `Can create API keys for ${username}` })
      .click();
    await expect(page.getByText("Capabilities saved")).toBeVisible();
    const extensions = editor.getByTestId("extension-access");
    await expect(
      extensions.getByText("Not deployed", { exact: false }),
    ).toBeVisible();
    await extensions
      .locator('select[data-extension-id="*"]')
      .selectOption("view");
    await extensions
      .getByRole("button", { name: "Save extension access" })
      .click();
    await expect(page.getByText("Extension access saved")).toBeVisible();
    const stored = await (await page.request.get(grantURL, { headers })).json();
    expect(
      stored.grants.map(({ extension_id, level }: typeof retired) => ({
        extension_id,
        level,
      })),
    ).toEqual(
      expect.arrayContaining([retired, { extension_id: "*", level: "view" }]),
    );
    const viewer = await own.newPage();
    await loginViaUI(viewer, username, password);
    await viewer.goto(`${BASE_URL}/settings#api-keys`);
    const keys = viewer.getByTestId("api-keys-section");
    await expect(
      keys.getByRole("heading", { name: "My API keys" }),
    ).toBeVisible();
    await expect(
      keys.getByRole("checkbox", { name: "write", exact: true }),
    ).toHaveCount(0);
    await expect(
      keys.getByRole("checkbox", { name: "metrics", exact: true }),
    ).toHaveCount(0);
    await expect(keys.getByRole("checkbox", { name: /^ext:/ })).toHaveCount(0);
    await expect(keys.getByTestId("api-keys-empty")).toBeVisible();
    const keyName = uniqueName("personal-key");
    await keys.locator("#key-name").fill(keyName);
    await keys.getByTestId("api-key-create-btn").click();
    await expect(
      viewer.getByText(/Choose a future expiry within .* days/).last(),
    ).toBeVisible();
    await expect(keys.getByText("Copy your new API key now")).toHaveCount(0);
    await keys.locator("#key-expires").click();
    const tomorrow = await viewer.evaluate(() => {
      const date = new Date();
      date.setDate(date.getDate() + 1);
      return date.toLocaleDateString();
    });
    const day = viewer.getByRole("button", { name: tomorrow, exact: true });
    if ((await day.count()) === 0)
      await viewer.getByRole("button", { name: "Next month" }).click();
    await day.click();
    await viewer.getByRole("button", { name: "Done", exact: true }).click();
    await keys.getByTestId("api-key-create-btn").click();
    await expect(keys.getByText("Copy your new API key now")).toBeVisible();
    const key = await keys.locator("code").innerText();
    const read = () =>
      viewer.request.get(`${API_BASE}/api/monitors`, {
        headers: { "X-API-Key": key },
      });
    expect((await read()).ok()).toBe(true);
    await expect(
      keys.getByTestId("api-key-row").filter({ hasText: keyName }),
    ).toBeVisible();
    await page.reload();
    const adminKey = page
      .getByTestId("api-key-row")
      .filter({ hasText: keyName });
    await expect(adminKey.getByTestId("api-key-owner")).toContainText(username);
    await expect(
      adminKey.getByTestId("api-key-expiry").locator("time"),
    ).toBeVisible();
    // The accepted read above is the key's recorded last use.
    await expect(
      adminKey.getByTestId("api-key-last-used").locator("time"),
    ).toBeVisible();
    await adminKey.getByRole("button", { name: "Revoke" }).click();
    await page.getByRole("button", { name: "Revoke key", exact: true }).click();
    await expect(adminKey).toHaveCount(0);
    expect((await read()).status()).toBe(401);
  } finally {
    await own.close();
    await page.request.delete(`${API_BASE}/api/users/${user.id}`, { headers });
  }
});
