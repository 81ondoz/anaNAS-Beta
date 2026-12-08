// SPDX-License-Identifier: AGPL-3.0-only

import { expect, test, type Locator, type Page } from "@playwright/test";

import { expectAccessible, freshCode, openApp, signIn } from "./helpers";

// The Backup app against the development server's simulated devices (server/internal/api/devios_test.go):
// "Demo iPhone" is paired and its backups succeed after about 4 s; "Demo iPad" asks to be paired, trusts the host
// about 3 s after the request and its backups fail with ErrorCode 105; the NAS pools are tank and solo. The
// encryption password wrong-password is refused with device_refused; a restore of the Demo iPhone succeeds after
// about 4 s (with wrong-password it fails with last_reason password), one of the Demo iPad fails with find_my.
// It runs last (the z- prefix: files run in name order against one backend): it makes backup datasets on tank and solo
// and runs device jobs, and the specs before it were written for a backend without them.
test.describe.configure({ mode: "serial" });

// Only printable ASCII, and no quote or backslash, so it appears verbatim in any JSON it could leak into.
const SECRET = "Harbour lights 7~ascii!";

/** The fresh confirmation appears only when the last one is too old. */
async function confirmIfAsked(page: Page) {
  const confirm = page.getByRole("dialog", { name: "Confirm it is you" });
  if (await confirm.isVisible({ timeout: 2000 }).catch(() => false)) await confirm.getByLabel("Code").fill(await freshCode());
}

const card = (win: Locator, name: string) => win.locator("[data-device]", { hasText: name });

/**
 * Everything the page said or kept that could hold a password: console lines, WebSocket frames and the bodies
 * of every API answer, recorded from the start of a test. The request that carries the password is the only place
 * it may be.
 */
function recorder(page: Page) {
  const seen: { where: string; text: string }[] = [];
  page.on("console", (m) => seen.push({ where: `console ${m.type()}`, text: m.text() }));
  page.on("pageerror", (e) => seen.push({ where: "page error", text: String(e) }));
  page.on("websocket", (ws) => {
    ws.on("framereceived", (f) => seen.push({ where: "websocket in", text: String(f.payload) }));
    ws.on("framesent", (f) => seen.push({ where: "websocket out", text: String(f.payload) }));
  });
  page.on("request", (r) => {
    seen.push({ where: `url ${r.method()}`, text: r.url() });
    const body = r.postData() ?? "";
    // The one request that is meant to carry it.
    if (!/\/backup\/ios\/devices\/[^/]+\/(encryption|restore)$/.test(new URL(r.url()).pathname)) seen.push({ where: `request ${r.url()}`, text: body });
  });
  page.on("response", async (r) => {
    if (!r.url().includes("/api/")) return;
    const text = await r.text().catch(() => "");
    seen.push({ where: `response ${r.url()}`, text });
  });
  return seen;
}

/**
 * The password is nowhere the page keeps things: not in the address, the storage, the cookies, the document (its
 * text, its attributes or an input value), the console, the socket, an answer of the API, nor anywhere in the
 * memory of the page once the dialog that took it is closed (a heap snapshot after a garbage collection: so not in
 * the query cache or a toast either).
 */
async function expectForgotten(page: Page, seen: { where: string; text: string }[], secret: string) {
  expect(page.url()).not.toContain(secret);
  expect(page.url()).not.toContain(encodeURIComponent(secret));
  const kept = await page.evaluate(() => {
    const store = (s: Storage) => Array.from({ length: s.length }, (_, i) => `${s.key(i)}=${s.getItem(s.key(i)!)}`).join("\n");
    const inputs = Array.from(document.querySelectorAll("input, textarea")).map((e) => (e as HTMLInputElement).value);
    return { local: store(localStorage), session: store(sessionStorage), cookie: document.cookie, html: document.documentElement.outerHTML, inputs: inputs.join("\n"), title: document.title };
  });
  for (const [where, text] of Object.entries(kept)) expect(text, `the password is in ${where}`).not.toContain(secret);
  // Let late answers and frames arrive before reading what was recorded.
  await page.waitForTimeout(500);
  expect(seen.filter((s) => s.text.includes(secret) || s.text.includes(encodeURIComponent(secret))).map((s) => s.where)).toEqual([]);

  const cdp = await page.context().newCDPSession(page);
  const chunks: string[] = [];
  cdp.on("HeapProfiler.addHeapSnapshotChunk", (e) => chunks.push(e.chunk));
  await cdp.send("HeapProfiler.enable");
  for (let i = 0; i < 3; i++) await cdp.send("HeapProfiler.collectGarbage");
  await cdp.send("HeapProfiler.takeHeapSnapshot", { reportProgress: false });
  await cdp.detach();
  expect(chunks.join("").includes(secret), "the password is still in the memory of the page").toBe(false);
}

/** Opens the menu of a device card and picks an item. */
async function menu(page: Page, win: Locator, name: string, item: string) {
  await win.getByRole("button", { name: `Actions for ${name}` }).click();
  await page.getByRole("menuitem", { name: item }).click();
}

/** Sets the pool of a device that has none yet, from the button of its card. */
async function choosePool(page: Page, device: Locator, name: string, pool: string) {
  await device.getByRole("button", { name: "Choose where to back up" }).click();
  const form = page.getByRole("dialog", { name: `Backup settings of ${name}` });
  await expectAccessible(page);
  await form.getByRole("combobox", { name: "NAS pool" }).click();
  await page.getByRole("option", { name: pool, exact: true }).click();
  await form.getByLabel("Versions kept").fill("x");
  await form.getByRole("button", { name: "Save" }).click();
  await expect(form.getByText("Use a whole number from 0 to 1000.")).toBeVisible();
  await form.getByLabel("Versions kept").fill("5");
  await form.getByRole("button", { name: "Save" }).click();
  await expect(form).toBeHidden();
  await expect(device).toContainText(pool);
}

test("Backup: device cards, the guided pairing, settings, backups with their progress, a failed backup, versions", async ({ page }) => {
  await signIn(page);
  const win = await openApp(page, "Backup", "backup");
  const iphone = card(win, "Demo iPhone");
  const ipad = card(win, "Demo iPad");
  await expect(iphone).toContainText("Plugged in");
  await expect(iphone).toContainText("Paired");
  await expect(ipad).toContainText("Not paired");
  await expect(win.getByText(/libimobiledevice .+ on the host/)).toBeVisible();
  await expectAccessible(page);

  // The Demo iPhone: where it backs up, then a backup followed to its end; the first makes the first version.
  await choosePool(page, iphone, "Demo iPhone", "tank");
  await iphone.getByRole("button", { name: "Back up now" }).click();
  await expect(iphone.getByRole("progressbar", { name: "Backing up" })).toBeVisible();
  await expectAccessible(page);
  await expect(iphone).toContainText("Backed up", { timeout: 30_000 });
  await iphone.getByRole("button", { name: "Versions" }).click();
  const versions = win.locator("[data-versions]");
  await expect(versions.locator("[data-version]")).toHaveCount(1);
  await expect(versions).toContainText("Newest");

  // A full backup from the menu: a second version, shown newest first.
  await menu(page, win, "Demo iPhone", "Full backup");
  await expect(iphone.getByRole("progressbar", { name: "Backing up" })).toBeVisible();
  await expect(iphone).toContainText("Backed up", { timeout: 30_000 });
  await expect(versions.locator("[data-version]")).toHaveCount(2);
  const names = await versions.locator("[data-version]").evaluateAll((rows) => rows.map((r) => r.getAttribute("data-version")!));
  expect([...names].sort().reverse()).toEqual(names);
  await expect(iphone).toContainText("2");

  // Its log is the job's.
  await menu(page, win, "Demo iPhone", "Log");
  const log = page.getByRole("dialog", { name: "iPhone backup" });
  await expect(log.getByText("Completed")).toBeVisible();
  await expectAccessible(page);
  await log.getByRole("button", { name: "Close" }).first().click();

  // Once the dataset exists the pool is fixed: the settings show where the backups are.
  await menu(page, win, "Demo iPhone", "Backup settings");
  let form = page.getByRole("dialog", { name: "Backup settings of Demo iPhone" });
  await expect(form.getByText("Backups are kept in")).toBeVisible();
  await expect(form.getByText(/^tank\/backup\/ios\//)).toBeVisible();
  await expect(form.getByRole("combobox", { name: "NAS pool" })).toHaveCount(0);
  await expect(form.getByLabel("Versions kept")).toHaveValue("5");
  await form.getByRole("button", { name: "Cancel" }).click();

  // The Demo iPad: the guided pairing, step by step, until the device trusts the host.
  await ipad.getByRole("button", { name: "Pair" }).click();
  const pair = page.getByRole("dialog", { name: "Pair Demo iPad" });
  await expect(pair.getByText("Tap Trust and enter the device passcode", { exact: false })).toBeVisible();
  await expectAccessible(page);
  await pair.getByRole("button", { name: "Ask the device" }).click();
  await expect(pair.getByText("Waiting for the device").first()).toBeVisible();
  await expectAccessible(page);
  await expect(pair.getByText("Demo iPad trusts this NAS now", { exact: false })).toBeVisible({ timeout: 20_000 });
  await pair.getByRole("button", { name: "Done" }).click();
  await expect(ipad).toContainText("Paired");

  // Its backup fails: the card keeps the error line of the job log.
  await choosePool(page, ipad, "Demo iPad", "solo");
  await ipad.getByRole("button", { name: "Back up now" }).click();
  await expect(ipad.getByText("The last backup failed")).toBeVisible({ timeout: 30_000 });
  await expect(ipad.locator("[data-error-line]")).toContainText("ErrorCode 105");
  await expect(ipad).toContainText("Backup failed");
  await expectAccessible(page);
});

test("Backup: the encryption dialog checks the rule as typed and never keeps the password", async ({ page }) => {
  const seen = recorder(page);
  await signIn(page);
  const win = await openApp(page, "Backup", "backup");
  const iphone = card(win, "Demo iPhone");
  await expect(iphone).toContainText("Encryption unknown");

  await menu(page, win, "Demo iPhone", "Encryption");
  const dialog = page.getByRole("dialog", { name: "Encryption of the backups of Demo iPhone" });
  const field = dialog.getByLabel("Backup password", { exact: true });
  const repeat = dialog.getByLabel("Repeat the password");
  await expect(field).toHaveAttribute("type", "password");
  await expect(field).toHaveAttribute("autocomplete", "new-password");
  await expect(repeat).toHaveAttribute("autocomplete", "new-password");
  await expectAccessible(page);

  // The rule of the backend, said by kind of character and never with the value.
  const refused: [string, string][] = [
    ["Pässword", "an accented or non-Latin letter"],
    ["pass\tword", "a tab or a line break"],
    ["pass🔒word", "an emoji"],
    ["pass word", "another character outside plain ASCII"],
  ];
  for (const [value, kind] of refused) {
    await field.fill(value);
    const alert = dialog.getByRole("alert").filter({ hasText: "Only letters A–Z" });
    await expect(alert).toContainText(kind);
    await expect(alert).not.toContainText(value);
  }
  await field.fill("a".repeat(256));
  await expect(dialog.getByText("Use at most 255 characters.")).toBeVisible();
  await field.fill("a".repeat(255));
  await expect(dialog.getByText("Use at most 255 characters.")).toHaveCount(0);
  await repeat.fill("b");
  await expect(dialog.getByText("The two passwords are different.")).toBeVisible();
  await expectAccessible(page);

  // The device refuses wrong-password: the reason is shown, and the fields are empty again.
  await field.fill("wrong-password");
  await repeat.fill("wrong-password");
  await dialog.getByRole("button", { name: "Turn on encryption" }).click();
  await confirmIfAsked(page);
  await expect(dialog.getByText("The device did not change", { exact: false })).toBeVisible({ timeout: 20_000 });
  await expect(field).toHaveValue("");
  await expect(repeat).toHaveValue("");

  // The real one.
  await field.fill(SECRET);
  await repeat.fill(SECRET);
  await dialog.getByRole("button", { name: "Turn on encryption" }).click();
  await confirmIfAsked(page);
  await expect(dialog).toBeHidden({ timeout: 20_000 });
  await expect(page.getByText("Backup encryption is on", { exact: true }).first()).toBeVisible();
  await expect(iphone).toContainText("Encrypted");

  // Closing without sending forgets what was typed too.
  await menu(page, win, "Demo iPhone", "Encryption");
  const again = page.getByRole("dialog", { name: "Encryption of the backups of Demo iPhone" });
  await expect(again.getByLabel("Current backup password")).toHaveAttribute("autocomplete", "current-password");
  await again.getByLabel("Current backup password").fill(`${SECRET}x`);
  await again.getByRole("button", { name: "Cancel" }).click();
  await expect(again).toBeHidden();

  await expectForgotten(page, seen, SECRET);
  await expectForgotten(page, seen, `${SECRET}x`);
});

test("Backup: the guided restore, a wrong backup password, then the right one", async ({ page }) => {
  const seen = recorder(page);
  await signIn(page);
  const win = await openApp(page, "Backup", "backup");
  const iphone = card(win, "Demo iPhone");
  await iphone.getByRole("button", { name: "Versions" }).click();
  const newest = win.locator("[data-versions] [data-version]").first();
  const version = (await newest.getAttribute("data-version"))!;
  await newest.getByRole("button", { name: /^Restore the version of/ }).click();

  const wizard = page.getByRole("dialog", { name: "Restore Demo iPhone" });
  // The version: the one picked in the table, newest first.
  await expect(wizard.getByRole("radio").first()).toBeChecked();
  await expect(wizard.getByRole("radio")).toHaveCount(2);
  await expectAccessible(page);
  await wizard.getByRole("button", { name: "Next" }).click();

  // What is replaced, and what to do on the device first.
  await expect(wizard.getByText("Everything on Demo iPhone is replaced")).toBeVisible();
  await expect(wizard.getByText("Turn off Find My")).toBeVisible();
  await expect(wizard.getByText("Unlock it", { exact: true })).toBeVisible();
  await expect(wizard.getByText("Keep it plugged in")).toBeVisible();
  await expectAccessible(page);
  await wizard.getByRole("button", { name: "Next" }).click();

  // The options with their defaults, and the password of an encrypted backup.
  await expect(wizard.getByRole("switch", { name: /Restore the settings/ })).not.toBeChecked();
  await expect(wizard.getByRole("switch", { name: /Restore system files/ })).not.toBeChecked();
  await expect(wizard.getByRole("switch", { name: /Remove what is not in the backup/ })).not.toBeChecked();
  await expect(wizard.getByRole("switch", { name: /Do not reinstall the apps/ })).not.toBeChecked();
  await expect(wizard.getByRole("switch", { name: /Restart the device at the end/ })).toBeChecked();
  const password = wizard.getByLabel("Backup password", { exact: true });
  await expect(password).toHaveAttribute("type", "password");
  await expect(password).toHaveAttribute("autocomplete", "current-password");
  await wizard.getByRole("button", { name: "Next" }).click();
  await expect(wizard.getByText("Enter the backup password.")).toBeVisible();
  await password.fill("Pässword");
  await expect(wizard.getByRole("alert").filter({ hasText: "Only letters A–Z" })).toContainText("an accented or non-Latin letter");
  await password.fill("wrong-password");
  await wizard.getByRole("switch", { name: /Restore the settings/ }).click();
  await expectAccessible(page);
  await wizard.getByRole("button", { name: "Next" }).click();

  // The name typed, exactly.
  const start = wizard.getByRole("button", { name: "Restore the device" });
  await expect(wizard.getByText("Restore the settings")).toBeVisible();
  await expect(start).toBeDisabled();
  await wizard.getByLabel("Type Demo iPhone to confirm").fill("demo iphone");
  await expect(start).toBeDisabled();
  await wizard.getByLabel("Type Demo iPhone to confirm").fill("Demo iPhone");
  await expectAccessible(page);
  await start.click();
  await confirmIfAsked(page);

  // The device says the password is wrong: what to do, and back to the options with an empty field.
  await expect(wizard.getByText("The backup password is wrong or missing")).toBeVisible({ timeout: 30_000 });
  await expectAccessible(page);
  await wizard.getByRole("button", { name: "Try again" }).click();
  await expect(password).toHaveValue("");
  await password.fill(SECRET);
  await wizard.getByRole("button", { name: "Next" }).click();
  await wizard.getByLabel("Type Demo iPhone to confirm").fill("Demo iPhone");
  await wizard.getByRole("button", { name: "Restore the device" }).click();
  await confirmIfAsked(page);
  await expect(wizard.getByText("Restoring Demo iPhone").first()).toBeVisible();
  await expect(wizard.getByText("The device is restored")).toBeVisible({ timeout: 30_000 });
  await wizard.getByRole("button", { name: "Close" }).last().click();
  await expect(wizard).toBeHidden();
  await expect(iphone).toContainText("Restored");
  expect(version).toMatch(/^ananas-ios-\d{8}T\d{6}Z$/);

  await expectForgotten(page, seen, SECRET);
});

test("Backup: a device without a version has nothing to restore; a restore refused by Find My says what to do", async ({ page }) => {
  await signIn(page);
  const win = await openApp(page, "Backup", "backup");
  const ipad = card(win, "Demo iPad");

  // Its backups always fail in the simulation: the wizard says there is nothing to restore.
  await menu(page, win, "Demo iPad", "Restore…");
  let wizard = page.getByRole("dialog", { name: "Restore Demo iPad" });
  await expect(wizard.getByText("This device has no backup to restore yet.")).toBeVisible();
  await expectAccessible(page);
  await wizard.getByRole("button", { name: "Cancel" }).click();
  await expect(wizard).toBeHidden();

  // A version made by hand on its dataset (a snapshot with the name of a version), through the API.
  const made = await page.evaluate(async () => {
    const session = (await (await fetch("/api/v1/auth/session")).json()) as { csrf_token: string };
    const list = (await (await fetch("/api/v1/backup/ios/devices")).json()) as { devices: { name: string; dataset: string }[] };
    const dataset = list.devices.find((d) => d.name === "Demo iPad")!.dataset;
    const res = await fetch("/api/v1/snapshots", {
      method: "POST",
      headers: { "Content-Type": "application/json", "X-CSRF-Token": session.csrf_token },
      body: JSON.stringify({ dataset, name: "ananas-ios-20261123T090000Z" }),
    });
    return res.status;
  });
  expect(made).toBeLessThan(300);

  await menu(page, win, "Demo iPad", "Restore…");
  wizard = page.getByRole("dialog", { name: "Restore Demo iPad" });
  await expect(wizard.getByRole("radio")).toHaveCount(1);
  await wizard.getByRole("button", { name: "Next" }).click();
  await wizard.getByRole("button", { name: "Next" }).click();
  // Its backups were never encrypted from here: the password is asked only when the user says so.
  await expect(wizard.getByLabel("Backup password", { exact: true })).toHaveCount(0);
  await wizard.getByRole("checkbox", { name: /This backup is encrypted/ }).click();
  await expect(wizard.getByLabel("Backup password", { exact: true })).toBeVisible();
  await expectAccessible(page);
  await wizard.getByRole("checkbox", { name: /This backup is encrypted/ }).click();
  await wizard.getByRole("button", { name: "Next" }).click();
  await expect(wizard.getByText("Without a backup password")).toBeVisible();
  await wizard.getByLabel("Type Demo iPad to confirm").fill("Demo iPad");
  await wizard.getByRole("button", { name: "Restore the device" }).click();
  await confirmIfAsked(page);
  await expect(wizard.getByText("Find My is on")).toBeVisible({ timeout: 30_000 });
  await expect(wizard.getByText("Turn off Find My on the device", { exact: false })).toBeVisible();
  await expectAccessible(page);
  await wizard.getByRole("button", { name: "Close" }).last().click();
  await expect(wizard).toBeHidden();

  // The card keeps the reason with what to do, and offers to try again.
  await expect(ipad.getByText("Find My is on")).toBeVisible();
  await expect(ipad).toContainText("Restore failed");
  await ipad.getByRole("button", { name: "Try again" }).click();
  const retry = page.getByRole("dialog", { name: "Restore Demo iPad" });
  await expect(retry.getByRole("radio")).toHaveCount(1);
  await retry.getByRole("button", { name: "Cancel" }).click();
  await expect(retry).toBeHidden();
});
