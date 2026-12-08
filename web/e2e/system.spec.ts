// SPDX-License-Identifier: AGPL-3.0-only

import { expect, test, type Page } from "@playwright/test";

import { expectAccessible, freshCode, openApp, signIn, closeApp } from "./helpers";

// against the development server's simulated host: two temperature sensors, the pools the earlier files left,
// one NVMe and one spinning disk (sda), no drift, the NUT and hdparm operations answered. Runs after sync.spec.ts
// (file order), which leaves the two-way task Shared.
test.describe.configure({ mode: "serial" });

async function toast(page: Page, title: string) {
  await expect(page.getByText(title, { exact: true }).first()).toBeVisible();
}

/** The fresh confirmation appears only when the last one is too old. */
async function confirmIfAsked(page: Page) {
  const confirm = page.getByRole("dialog", { name: "Confirm it is you" });
  if (await confirm.isVisible({ timeout: 2000 }).catch(() => false)) await confirm.getByLabel("Code").fill(await freshCode());
}

test("Overview: sensors and the protection to-do list", async ({ page }) => {
  await signIn(page);
  const dash = page.locator("[data-app=overview]");
  const sensors = dash.locator("section").filter({ has: page.getByRole("heading", { name: "Sensors" }) });
  await expect(sensors).toContainText("Package id 0");
  await expect(sensors).toContainText("48 °C");
  const protection = dash.locator("section").filter({ has: page.getByRole("heading", { name: "Protection" }) });
  await expect(protection.getByRole("meter")).toBeVisible();
  // storage.spec.ts gave solo a mirror: a done item is not a link.
  await expect(protection.getByRole("button", { name: /^Redundancy of solo/ })).toBeDisabled();
  // An open to-do opens the app where it is done: Docs (tank/nas) is shared without a snapshot schedule.
  await protection.getByRole("button", { name: /^Snapshots of tank\/nas/ }).focus();
  await page.keyboard.press("Enter");
  const snapshots = page.locator("[data-app=snapshots]");
  await expect(snapshots).toBeVisible();
  await expectAccessible(page);
  // Tabs are kept in the preferences: close what this file opens.
  await closeApp(page, snapshots);
});

test("Notifications: a channel with a failing test, a rule for everything, the centre", async ({ page }) => {
  await signIn(page);
  const win = await openApp(page, "Notifications", "notifications");
  await expect(win.getByText("No channel yet")).toBeVisible();
  await expectAccessible(page);

  // Guided: kind and name, then the address. Nothing listens on port 9, so the test fails with the reason.
  await win.getByRole("button", { name: "Add channel" }).first().click();
  const form = page.getByRole("dialog", { name: "Add a notification channel" });
  // The mode is kept per user and an earlier file may have left it on advanced.
  await form.getByRole("radio", { name: "Guided" }).click();
  await form.getByRole("combobox", { name: "Kind" }).click();
  await page.getByRole("option", { name: "Webhook" }).click();
  await form.getByLabel("Name").fill("Home hook");
  await form.getByRole("button", { name: "Next" }).click();
  await form.getByLabel("Address").fill("ftp://example.com");
  await form.getByRole("button", { name: "Add channel" }).click();
  await expect(form.getByText(/Write an address that starts with http/)).toBeVisible();
  await form.getByLabel("Address").fill("http://127.0.0.1:9/hook");
  await expectAccessible(page);
  await form.getByRole("button", { name: "Add channel" }).click();
  await toast(page, "Channel saved");
  const row = win.locator("[data-channel=home-hook]");
  await expect(row).toContainText("Webhook");
  await row.getByRole("button", { name: "Send a test" }).click();
  await toast(page, "The test notification did not go out");
  await expect(page.getByText(/connection refused/).first()).toBeVisible();

  // A rule for every event from information up, sent to the hook.
  await win.getByRole("button", { name: "Rules" }).click();
  await expect(win.locator("[data-rule=pool-degraded]")).toContainText("A pool is degraded");
  await win.getByRole("button", { name: "Add rule" }).click();
  const rule = page.getByRole("dialog", { name: "Add a notification rule" });
  await rule.getByLabel("Events").fill("storage pool");
  await rule.getByRole("button", { name: "Add rule" }).click();
  await expect(rule.getByText("Write an event type, a prefix ending with a dot, or *.")).toBeVisible();
  await rule.getByLabel("Events").fill("*");
  await rule.getByRole("combobox", { name: "Severity" }).click();
  await page.getByRole("option", { name: "Information" }).click();
  await rule.getByRole("switch", { name: "Send to Home hook" }).click();
  await expectAccessible(page);
  await rule.getByRole("button", { name: "Add rule" }).click();
  await toast(page, "Rule saved");
  const all = win.locator("[data-rule=all]");
  await expect(all).toContainText("Information or worse");
  await expect(all).toContainText("Home hook");
  // A default rule switched off and on again.
  const sw = win.getByRole("switch", { name: "Rule storage.scrub.errors on" });
  await sw.click();
  await expect(sw).not.toBeChecked();
  await sw.click();
  await expect(sw).toBeChecked();
  await expectAccessible(page);
  await closeApp(page, win);
});

test("System: UPS, spindown, SMART history, schedule, updates, drift, support bundle, restore", async ({ page }) => {
  await signIn(page);
  const win = await openApp(page, "System", "system");
  await expect(win.getByText("No UPS", { exact: true })).toBeVisible();
  await expectAccessible(page);

  // The UPS: the simulation driver, the shutdown mark in advanced mode.
  await win.getByRole("button", { name: "Set up the UPS" }).click();
  let form = page.getByRole("dialog", { name: "Set up the UPS" });
  await form.getByRole("combobox", { name: "Connection" }).click();
  await page.getByRole("option", { name: "Connected to this host" }).click();
  await form.getByRole("combobox", { name: "Driver" }).click();
  await page.getByRole("option", { name: "Simulation (for tests)" }).click();
  await form.getByRole("radio", { name: "Advanced" }).click();
  await form.getByRole("textbox", { name: "Shut down at" }).fill("5");
  await form.getByRole("button", { name: "Save" }).click();
  await expect(form.getByText("A percentage from 10 to 90.")).toBeVisible();
  await form.getByRole("textbox", { name: "Shut down at" }).fill("25");
  await expectAccessible(page);
  // Back to guided (the mode is kept per user, and later files expect it): the advanced value stays.
  await form.getByRole("radio", { name: "Guided" }).click();
  await expect(form.getByText("1 advanced option changed")).toBeVisible();
  await form.getByRole("button", { name: "Save" }).click();
  await toast(page, "Saved");
  await expect(win.getByText("Simulation (for tests)")).toBeVisible();
  await expect(win.getByText("25 %", { exact: true })).toBeVisible();

  // Disks: the spinning disk gets a spindown; the NVMe one cannot.
  await win.getByRole("button", { name: "Disks" }).click();
  const sda = win.locator("[data-disk=sda]");
  await expect(win.locator("[data-disk=nvme0n1]")).toContainText("Does not spin");
  await sda.getByRole("button", { name: "Spindown" }).click();
  form = page.getByRole("dialog", { name: "Spindown of sda" });
  await form.getByRole("combobox", { name: "Spindown" }).click();
  await page.getByRole("option", { name: /After 20/ }).click();
  await form.getByRole("button", { name: "Save" }).click();
  await toast(page, "Saved");
  await expect(sda).toContainText("After 20");
  await sda.getByRole("button", { name: "SMART history" }).click();
  const history = page.getByRole("dialog", { name: "SMART history of sda" });
  await expect(history.getByText(/No sample yet|Power-on hours/).first()).toBeVisible();
  await expectAccessible(page);
  await history.getByRole("button", { name: "Close", exact: true }).click();

  // Maintenance: the scrub every 14 days, the retention kept.
  await win.getByRole("button", { name: "Maintenance" }).click();
  await expect(win.getByText("Every 30 days")).toBeVisible();
  await win.getByRole("button", { name: "Change the schedule" }).click();
  form = page.getByRole("dialog", { name: "Change the schedule" });
  await form.getByLabel("Scrub", { exact: true }).fill("14");
  await form.getByRole("button", { name: "Next" }).click();
  await expect(form.getByLabel("Pool full warning at")).toHaveValue("80");
  await form.getByRole("button", { name: "Save" }).click();
  await toast(page, "Saved");
  await expect(win.getByText("Every 14 days")).toBeVisible();
  await expect(win.getByText("180 days")).toBeVisible();

  // Updates: off until a release address is set.
  await win.getByRole("button", { name: "Updates" }).click();
  await expect(win.getByText("The update notice is off: no release address is set.")).toBeVisible();
  await win.getByRole("button", { name: "Release address" }).click();
  form = page.getByRole("dialog", { name: "Release address" });
  await form.getByLabel("Release address").fill("http://example.com/latest.json");
  await form.getByRole("button", { name: "Save" }).click();
  await expect(form.getByText("Write an address that starts with https://.")).toBeVisible();
  await form.getByRole("button", { name: "Cancel" }).click();

  // Configuration: the check, then the one Re-apply.
  await win.getByRole("button", { name: "Configuration" }).click();
  await win.getByRole("button", { name: "Check now" }).click();
  await expect(win.getByText("The host files are as anaNAS wrote them.")).toBeVisible();
  await win.getByRole("button", { name: "Re-apply" }).click();
  const reapply = page.getByRole("dialog", {
    name: "Re-apply the host configuration",
  });
  await expectAccessible(page);
  await reapply.getByRole("button", { name: "Re-apply" }).click();
  await toast(page, "Configuration re-applied");

  // Support: a tar.gz download.
  await win.getByRole("button", { name: "Support" }).click();
  const download = page.waitForEvent("download");
  await win.getByRole("button", { name: "Download support bundle" }).click();
  await confirmIfAsked(page);
  expect((await download).suggestedFilename()).toMatch(/\.tar\.gz$/);
  await toast(page, "Support bundle downloaded");

  // Restore: the commands, with the newest backup sync.spec.ts wrote.
  await win.getByRole("button", { name: "Restore" }).click();
  await expect(win.getByText(/ananas-api restore -force host:/)).toBeVisible();
  await expect(win.getByText("pct exec <vmid> -- systemctl stop ananas-api")).toBeVisible();
  await expectAccessible(page);

  // About: the licence, the source and the non-affiliation sentence; the notices in a dialog.
  await win.getByRole("button", { name: "About" }).click();
  await expect(win.getByText("AGPL-3.0-only")).toBeVisible();
  await expect(win.getByRole("link", { name: /github\.com\/81ondoz\/ananas/ })).toBeVisible();
  await expect(win.getByText(/not affiliated with, endorsed by or sponsored by Proxmox Server Solutions GmbH/)).toBeVisible();
  await win.getByRole("button", { name: "Third-party notices" }).click();
  const notices = page.getByRole("dialog", { name: "Third-party notices" });
  await expect(notices.getByText(/THIRD-PARTY NOTICES/)).toBeVisible();
  await expect(notices.getByText(/Source offer/)).toBeVisible();
  await expectAccessible(page);
  await page.keyboard.press("Escape");

  // The rule for everything turned these changes into unread items of the centre.
  const bell = page.getByRole("button", { name: /Notifications: \d+ unread/ });
  await expect(bell).toBeVisible({ timeout: 10_000 });
  await bell.click();
  const centre = page.getByRole("list", { name: "Notifications" });
  await expect(centre.getByText(/admin changed the UPS setting/).first()).toBeVisible();
  await expectAccessible(page);
  await page.getByRole("button", { name: "Mark all read" }).click();
  await expect(bell).toHaveCount(0);
  await page.keyboard.press("Escape");
  await closeApp(page, win);
});

test("Logs: the interface audit with filters, export, a host log", async ({ page }) => {
  await signIn(page);
  const win = await openApp(page, "Logs", "logs");
  await expect(win.getByRole("table").getByText("system.ups.saved").first()).toBeVisible();
  await win.getByLabel("Type", { exact: true }).fill("system.spindown");
  await expect(win.getByRole("table").getByText("system.spindown.saved").first()).toBeVisible();
  await expect(win.getByRole("table").getByText("system.ups.saved")).toHaveCount(0);
  await expectAccessible(page);
  const csv = page.waitForEvent("download");
  await win.getByRole("button", { name: "CSV" }).click();
  expect((await csv).suggestedFilename()).toMatch(/\.csv$/);
  await win.getByLabel("Type", { exact: true }).fill("");
  await win.getByRole("combobox", { name: "Log", exact: true }).click();
  await page.getByRole("option", { name: "Kernel" }).click();
  await expect(win.getByRole("table")).toContainText("smbd started");
  await expect(win.getByLabel("User", { exact: true })).toHaveCount(0);
  await expectAccessible(page);
  await closeApp(page, win);
});

test("Cloud: the preview of a two-way task offers the resync", async ({ page }) => {
  await signIn(page);
  const win = await openApp(page, "Cloud", "cloudsync");
  await win
    .getByRole("row", { name: /Shared/ })
    .getByRole("button", { name: "Preview" })
    .click();
  const region = page.getByRole("dialog", { name: "Preview" }).getByRole("region", { name: "Shared" });
  await expect(region.getByRole("button", { name: "Run now" })).toBeVisible({
    timeout: 30_000,
  });
  await region.getByRole("combobox", { name: "Or preview a resync" }).click();
  await page.getByRole("option", { name: "The cloud wins" }).click();
  await region.getByRole("button", { name: "Preview the resync" }).click();
  await expect(region.getByRole("heading")).toContainText("resync, The cloud wins");
  await expect(region.getByRole("button", { name: "Resync now" })).toBeVisible({
    timeout: 30_000,
  });
  await expectAccessible(page);
});
