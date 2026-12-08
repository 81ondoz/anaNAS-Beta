// SPDX-License-Identifier: AGPL-3.0-only

import { expect, test } from "@playwright/test";

import { expectAccessible, freshCode, PASSWORD, saveSecret, SETUP_TOKEN, signIn, USER, closeApp, openApp } from "./helpers";

// The tests run in order against one backend: the first creates the administrator the others sign in with.
test.describe.configure({ mode: "serial" });

test("first run creates the administrator", async ({ page }) => {
  await page.goto("/");
  await expect(page.getByRole("heading", { name: "Welcome to anaNAS" })).toBeVisible();
  await expectAccessible(page);

  // A wrong setup token is refused with an explanation next to the field.
  await page.getByLabel("Setup token").fill("not-the-token-of-this-server");
  await page.getByLabel("User name").fill(USER);
  await page.getByLabel("Password", { exact: true }).fill(PASSWORD);
  await page.getByLabel("Repeat the password").fill(PASSWORD);
  await page.getByRole("button", { name: "Next" }).click();
  await expect(page.getByText("This is not the setup token of this installation.")).toBeVisible();

  await page.getByLabel("Setup token").fill(SETUP_TOKEN);
  await page.getByRole("button", { name: "Next" }).click();
  await expect(page.getByRole("img", { name: "QR code for the authenticator app" })).toBeVisible();
  const secret = (await page.locator("code").first().innerText()).trim();
  saveSecret(secret);
  expect(secret).toMatch(/^[A-Z2-7]{16,}$/);
  await expectAccessible(page);

  await page.getByLabel("Verification code").fill(await freshCode());
  const codes = page.getByRole("list", { name: "Recovery codes" }).getByRole("listitem");
  await expect(codes).toHaveCount(10);

  // The codes must be acknowledged before leaving the only screen that shows them.
  const finish = page.getByRole("button", { name: "Go to sign in" });
  await expect(finish).toBeDisabled();
  await page.getByLabel("I have saved the recovery codes").check();
  await finish.click();
  await expect(page.getByRole("heading", { name: "Sign in to anaNAS" })).toBeVisible();
  await expectAccessible(page);
});

test("a wrong password is refused without saying what was wrong", async ({ page }) => {
  await page.goto("/");
  await page.getByLabel("User name").fill(USER);
  await page.getByLabel("Password", { exact: true }).fill("not the password");
  await page.getByLabel("Verification code").fill("000000");
  await expect(page.getByText("Wrong user name, password or code.")).toBeVisible();
  await page.screenshot({ path: "e2e/results/login.png" });
  await expect(page.locator("[data-app]")).toHaveCount(0);
});

test("sign in, see live data and work with tabs", async ({ page }) => {
  await signIn(page);
  const overview = page.locator("[data-app=overview]");

  // Real data from the (simulated) host: the pool, the disks, and a live metric sample.
  await expect(overview.getByText("tank", { exact: true }).first()).toBeVisible();
  await expect(overview.getByText("nvme0n1")).toBeVisible();
  await expect(overview.getByText("Everything is working")).toBeVisible();
  await expect(overview.getByRole("img", { name: "CPU" })).toBeVisible({ timeout: 15_000 });
  // The status bar: the state of the NAS and the live figures of the host.
  const bar = page.getByRole("contentinfo", { name: "Status of the NAS" });
  await expect(bar.getByText("All systems normal")).toBeVisible();
  await expect(bar.getByRole("img", { name: "CPU in the last minutes" })).toBeVisible();
  await expectAccessible(page);

  // A second app opens in a tab of its own; the first stays drawn behind it with its state.
  const storage = await openApp(page, "Storage", "storage");
  await expect(overview).toBeHidden();
  const sections = storage.getByRole("navigation", { name: "Storage sections" });
  await sections.getByRole("button", { name: "Disks" }).click();
  const tabs = page.getByRole("navigation", { name: "Open apps" });
  await tabs.getByRole("button", { name: "Overview", exact: true }).click();
  await expect(overview).toBeVisible();
  await tabs.getByRole("button", { name: "Storage", exact: true }).click();
  await expect(sections.getByRole("button", { name: "Disks" })).toHaveAttribute("aria-current", "page");
  await expect(page).toHaveURL(/#\/storage$/);

  // The open tabs are remembered: they are in the user's preferences after a reload.
  await page.waitForResponse((r) => r.url().endsWith("/me/preferences") && r.request().method() === "PUT");
  await page.reload();
  await expect(storage).toBeVisible();
  await expect(tabs.getByRole("button", { name: "Overview", exact: true })).toBeVisible();

  // A link to an app opens it.
  await page.goto("/#/snapshots");
  await expect(page.locator("[data-app=snapshots]")).toBeVisible();

  // Ctrl+K opens the search, which opens apps by keyboard.
  await closeApp(page, overview);
  await page.keyboard.press("Control+k");
  await page.getByPlaceholder("Search apps and commands…").fill("overv");
  await page.keyboard.press("Enter");
  await expect(overview).toBeVisible();

  // The search also runs the actions the apps list in the registry: the app opens on the dialog of the action.
  await page.keyboard.press("Control+k");
  await page.getByPlaceholder("Search apps and commands…").fill("new share");
  await page.keyboard.press("Enter");
  const share = page.getByRole("dialog", { name: "New share" });
  await expect(share).toBeVisible();
  await share.getByRole("button", { name: "Cancel" }).click();
  await closeApp(page, page.locator("[data-app=shares]"));
  await closeApp(page, storage);
  await closeApp(page, page.locator("[data-app=snapshots]"));
});

test("metrics are asked for only while the page is visible, by one subscription", async ({ page }) => {
  const sent: { type: string; topics?: string[] }[] = [];
  const history: string[] = [];
  page.on("websocket", (ws) => ws.on("framesent", (f) => sent.push(JSON.parse(String(f.payload)))));
  page.on("request", (r) => {
    if (r.url().includes("/metrics/")) history.push(r.url());
  });
  const count = (type: string) => sent.filter((m) => m.type === type && m.topics?.includes("metrics")).length;
  const visibility = (state: string) =>
    page.evaluate((v) => {
      Object.defineProperty(document, "visibilityState", { value: v, configurable: true });
      document.dispatchEvent(new Event("visibilitychange"));
    }, state);

  await signIn(page);
  const overview = page.locator("[data-app=overview]");
  await expect(overview.getByRole("img", { name: "CPU" })).toBeVisible({ timeout: 15_000 });
  // The status bar and every chart of Overview share one subscription.
  expect(count("subscribe")).toBe(1);
  // Jobs and events are always on, in a message of their own.
  expect(sent.some((m) => m.type === "subscribe" && m.topics?.join() === "jobs,events")).toBe(true);

  // Overview closed: the status bar still shows the figures, so nothing changes.
  await closeApp(page, overview);
  await page.waitForTimeout(2500);
  expect(count("unsubscribe")).toBe(0);

  // A hidden page stops asking and asks nothing more; a visible one asks again.
  await visibility("hidden");
  await expect.poll(() => count("unsubscribe"), { timeout: 10_000 }).toBe(1);
  const asked = history.length;
  await page.waitForTimeout(3000);
  expect(history.length).toBe(asked);
  expect(count("subscribe")).toBe(1);
  await visibility("visible");
  await expect.poll(() => count("subscribe")).toBe(2);
  await expect(page.getByRole("contentinfo", { name: "Status of the NAS" }).getByRole("img", { name: "CPU in the last minutes" })).toBeVisible();
  await page.getByRole("navigation", { name: "Apps", exact: true }).getByRole("button", { name: "Overview" }).click();
  await expect(overview).toBeVisible();
});

test("a job shows its progress and its end", async ({ page }) => {
  await signIn(page);
  await page.getByRole("button", { name: "Jobs" }).click();
  await page.getByRole("button", { name: "Run a test job" }).first().click();
  await expect(page.getByRole("progressbar", { name: "Test job" }).first()).toBeVisible();
  await expect(page.getByText("Job completed", { exact: true })).toBeVisible({ timeout: 30_000 });
});

test("works on a phone and on a large screen", async ({ page }) => {
  await signIn(page);
  for (const size of [{ width: 375, height: 812 }, { width: 1920, height: 1080 }]) {
    await page.setViewportSize(size);
    await expect(page.locator("[data-app=overview]").getByText("tank", { exact: true }).first()).toBeVisible();
    const overflow = await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth);
    expect(overflow, `horizontal overflow at ${size.width}px`).toBeLessThanOrEqual(0);
    await page.screenshot({ path: `e2e/results/workspace-${size.width}.png` });
  }
  // On a phone the app is the page: the navigation folds into the menu.
  await page.setViewportSize({ width: 375, height: 812 });
  expect((await page.locator("[data-app=overview]").boundingBox())!.width).toBe(375);
  await expectAccessible(page);

  await page.getByRole("button", { name: "User menu" }).click();
  await page.getByRole("menuitem", { name: "Sign out" }).click();
  await expect(page.getByRole("heading", { name: "Sign in to anaNAS" })).toBeVisible();
});
