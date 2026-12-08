// SPDX-License-Identifier: AGPL-3.0-only

import { expect, test } from "@playwright/test";

import { expectAccessible, openApp, signIn, closeApp } from "./helpers";

// Runs after app.spec.ts (file order), which creates the administrator. The simulated host has the datasets
// tank/nas and tank/backups and always reports one SMB session (alice on Docs).
test.describe.configure({ mode: "serial" });

const PASSWORD = "a password for alice";

test("Shares: an SMB share, who may use it, and the dataset it protects", async ({ page }) => {
  await signIn(page);

  // A share is given to NAS users: make one first.
  const users = await openApp(page, "Users & Groups", "users");
  await users.getByRole("button", { name: "New user" }).first().click();
  const newUser = page.getByRole("dialog", { name: "New user" });
  await newUser.getByLabel("User name").fill("alice");
  await newUser.getByLabel("Password", { exact: true }).fill(PASSWORD);
  await newUser.getByLabel("Repeat the password").fill(PASSWORD);
  await newUser.getByRole("button", { name: "Next" }).click();
  await newUser.getByRole("button", { name: "Create user" }).click();
  await expect(users.getByRole("row", { name: /alice/ })).toBeVisible();
  await closeApp(page, users);

  const win = await openApp(page, "Shares", "shares");
  await expect(win.getByText("No share yet")).toBeVisible();
  await expectAccessible(page);

  await win.getByRole("button", { name: "New share" }).click();
  const dialog = page.getByRole("dialog", { name: "New share" });
  const next = dialog.getByRole("button", { name: "Next" });
  // Guided: a name that cannot be used keeps the dialog on its step and says why.
  await dialog.getByLabel("Share name").fill("1bad");
  await next.click();
  await expect(dialog.getByText("Start with a letter; use up to 28 letters, digits, dash and underscore.")).toBeVisible();
  await dialog.getByLabel("Share name").fill("Docs");
  await dialog.getByRole("combobox", { name: "Dataset" }).click();
  // The pool itself is not offered: a share needs a dataset of its own.
  await expect(page.getByRole("option", { name: "tank", exact: true })).toHaveCount(0);
  await page.getByRole("option", { name: "tank/nas", exact: true }).click();
  await next.click();
  await dialog.getByRole("radiogroup", { name: "Access of alice" }).getByRole("radio", { name: "Read & write" }).click();
  await next.click();
  // The recycle bin and previous versions are the suggested options: they start on.
  await expect(dialog.getByRole("switch", { name: "Recycle bin" })).toBeChecked();
  await dialog.getByRole("switch", { name: "Time Machine destination" }).click();
  await dialog.getByRole("button", { name: "Show advanced options" }).click();
  await dialog.getByRole("textbox", { name: "Description" }).fill("Family documents");
  await dialog.getByRole("textbox", { name: "Largest backup size" }).fill("500");
  await expectAccessible(page);
  await dialog.getByRole("button", { name: "Create share" }).click();
  await expect(dialog).toHaveCount(0);

  const row = win.getByRole("row", { name: /Docs/ });
  await expect(row).toContainText("tank/nas");
  await expect(row).toContainText("1 read & write · 0 read only");
  await expect(row).toContainText("Recycle bin");
  await expect(row).toContainText("Time Machine");

  // Editing shows what was saved; the dataset can no longer be changed.
  await win.getByRole("button", { name: "Actions for Docs" }).click();
  await page.getByRole("menuitem", { name: "Edit…" }).click();
  const edit = page.getByRole("dialog", { name: "Edit share" });
  await expect(edit.getByText("tank/nas", { exact: true })).toBeVisible();
  await expect(edit.getByRole("radiogroup", { name: "Access of alice" }).getByRole("radio", { name: "Read & write" })).toBeChecked();
  await edit.getByRole("button", { name: "Next" }).click();
  await edit.getByRole("button", { name: "Show advanced options" }).click();
  await expect(edit.getByRole("textbox", { name: "Largest backup size" })).toHaveValue("500");
  await edit.getByRole("switch", { name: "Hidden" }).click();
  await edit.getByRole("button", { name: "Save" }).click();
  await expect(row).toContainText("Hidden");

  // The dataset of a share cannot be destroyed: the dialog names the share and offers no way through.
  const storage = await openApp(page, "Storage", "storage");
  await storage.getByRole("navigation", { name: "Storage sections" }).getByRole("button", { name: "Datasets" }).click();
  await storage.getByRole("button", { name: "Actions for tank/nas", exact: true }).click();
  await page.getByRole("menuitem", { name: "Destroy…" }).click();
  const destroy = page.getByRole("dialog", { name: "Destroy dataset" });
  await expect(destroy.getByRole("list", { name: "Shares and exports that use it" })).toContainText("SMB share Docs");
  await expect(destroy.getByRole("button", { name: "Destroy dataset" })).toBeDisabled();
  await expectAccessible(page);
  await destroy.getByRole("button", { name: "Cancel" }).click();
  await closeApp(page, storage);

  // Deleting the share asks for its name.
  await win.getByRole("button", { name: "Actions for Docs" }).click();
  await page.getByRole("menuitem", { name: "Delete…" }).click();
  const del = page.getByRole("dialog", { name: "Delete share" });
  await expect(del.getByRole("button", { name: "Delete share" })).toBeDisabled();
  await del.getByLabel("Type Docs to confirm").fill("Docs");
  await del.getByRole("button", { name: "Delete share" }).click();
  await expect(win.getByText("No share yet")).toBeVisible();
});

test("Shares: NFS exports and SMB sessions", async ({ page }) => {
  await signIn(page);
  const win = await openApp(page, "Shares", "shares");
  const sections = win.getByRole("navigation", { name: "Shares sections" });

  await sections.getByRole("button", { name: "NFS exports" }).click();
  await win.getByRole("button", { name: "New export" }).click();
  const dialog = page.getByRole("dialog", { name: "New NFS export" });
  const save = dialog.getByRole("button", { name: "Save export" });
  await dialog.getByRole("combobox", { name: "Dataset" }).click();
  await page.getByRole("option", { name: "tank/backups", exact: true }).click();
  await dialog.getByLabel("Address of client 1").fill("not-an-address");
  await save.click();
  await expect(dialog.getByText("Type an IP address or a network in the form 192.168.1.0/24.")).toBeVisible();
  await dialog.getByLabel("Address of client 1").fill("192.168.1.0/24");
  await dialog.getByRole("button", { name: "Add a client" }).click();
  await dialog.getByLabel("Address of client 2").fill("192.168.1.50");
  await dialog.getByRole("radiogroup", { name: "Access of client 2" }).getByRole("radio", { name: "Read only" }).click();
  await expectAccessible(page);
  await save.click();
  await expect(dialog).toHaveCount(0);
  const row = win.getByRole("row", { name: /tank\/backups/ });
  await expect(row).toContainText("192.168.1.0/24");
  await expect(row).toContainText("192.168.1.50");
  await expectAccessible(page);

  await win.getByRole("button", { name: "Actions for tank/backups" }).click();
  await page.getByRole("menuitem", { name: "Delete…" }).click();
  await page.getByRole("dialog", { name: "Delete NFS export" }).getByRole("button", { name: "Delete export" }).click();
  await expect(win.getByText("No export yet")).toBeVisible();

  // The open session, and the way to end it.
  await sections.getByRole("button", { name: "Sessions" }).click();
  const session = win.getByRole("row", { name: /alice/ });
  await expect(session).toContainText("Docs");
  await expect(session).toContainText("192.168.10.50");
  await expectAccessible(page);
  await session.getByRole("button", { name: "Disconnect alice" }).click();
  const confirm = page.getByRole("dialog", { name: "Disconnect this session?" });
  await confirm.getByRole("button", { name: "Disconnect" }).click();
  await expect(page.getByText("Session closed", { exact: true })).toBeVisible();

  // The same session is on Overview.
  const widget = page.locator("[data-app=overview]").locator("section").filter({ hasText: "Connected SMB users" });
  await expect(widget).toContainText("alice");
  await expect(widget).toContainText("Docs");

  await page.setViewportSize({ width: 375, height: 812 });
  await expect(win.getByRole("row", { name: /alice/ })).toBeVisible();
  const overflow = await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth);
  expect(overflow).toBeLessThanOrEqual(0);
  await expectAccessible(page);
});
