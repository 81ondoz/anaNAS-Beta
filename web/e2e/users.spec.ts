// SPDX-License-Identifier: AGPL-3.0-only

import { expect, test } from "@playwright/test";

import { expectAccessible, openApp, signIn, USER } from "./helpers";

// Runs after shares.spec.ts (file order), which leaves the NAS user alice.
test.describe.configure({ mode: "serial" });

const PASSWORD = "a password for bob";

test("Users & Groups: a user and a group, from creation to deletion", async ({ page }) => {
  await signIn(page);
  const win = await openApp(page, "Users & Groups", "users");
  const sections = win.getByRole("navigation", { name: "Users & Groups sections" });

  // The administrator is listed and cannot be disabled; the Files app (st-files.spec.ts) gave it a NAS account.
  const adminRow = win.getByRole("row", { name: new RegExp(`^${USER}\\b`) });
  await expect(adminRow).toContainText("Administrator");
  await expect(adminRow.getByRole("switch")).toHaveCount(0);
  await expect(win.getByText("Administrators are not managed here")).toBeVisible();
  await expectAccessible(page);

  // Names are checked before the server sees them: the ending of a share group, a name already used.
  await win.getByRole("button", { name: "New user" }).click();
  const dialog = page.getByRole("dialog", { name: "New user" });
  const next = dialog.getByRole("button", { name: "Next" });
  await dialog.getByLabel("Password", { exact: true }).fill(PASSWORD);
  await dialog.getByLabel("Repeat the password").fill(PASSWORD);
  await dialog.getByLabel("User name").fill("team-rw");
  await next.click();
  await expect(dialog.getByText("Names ending in -rw or -ro are kept for the groups of the shares.")).toBeVisible();
  await dialog.getByLabel("User name").fill("alice");
  await expect(dialog.getByText("This name is already taken.")).toBeVisible();
  await dialog.getByLabel("User name").fill("bob");
  await expectAccessible(page);
  await next.click();
  await dialog.getByRole("button", { name: "Create user" }).click();
  await expect(dialog).toHaveCount(0);
  const bob = win.getByRole("row", { name: /^bob\b/ });
  await expect(bob).toBeVisible();

  // A group, then bob in it.
  await sections.getByRole("button", { name: "Groups" }).click();
  await win.getByRole("button", { name: "New group" }).click();
  const group = page.getByRole("dialog", { name: "New group" });
  await group.getByLabel("Group name").fill("family-ro");
  await group.getByRole("button", { name: "Create group" }).click();
  await expect(group.getByText("Names ending in -rw or -ro are kept for the groups of the shares.")).toBeVisible();
  await group.getByLabel("Group name").fill("family");
  await group.getByRole("button", { name: "Create group" }).click();
  await expect(win.getByRole("row", { name: /^family\b/ })).toContainText("No members");

  await sections.getByRole("button", { name: "Users" }).click();
  await win.getByRole("button", { name: "Actions for bob" }).click();
  await page.getByRole("menuitem", { name: "Groups…" }).click();
  const groups = page.getByRole("dialog", { name: "Groups of the user" });
  await groups.getByRole("checkbox", { name: "family" }).check();
  await expectAccessible(page);
  await groups.getByRole("button", { name: "Save groups" }).click();
  await expect(bob).toContainText("family");

  // Disable, enable, new password.
  const enabled = win.getByRole("switch", { name: "Account of bob enabled" });
  await enabled.click();
  await expect(enabled).not.toBeChecked();
  await enabled.click();
  await expect(enabled).toBeChecked();
  await win.getByRole("button", { name: "Actions for bob" }).click();
  await page.getByRole("menuitem", { name: "Set password…" }).click();
  const password = page.getByRole("dialog", { name: "Set a new password" });
  await password.getByLabel("Password", { exact: true }).fill("short");
  await password.getByRole("button", { name: "Set password" }).click();
  await expect(password.getByText("Use at least 10 characters.")).toBeVisible();
  await password.getByLabel("Password", { exact: true }).fill(`${PASSWORD} 2`);
  await password.getByLabel("Repeat the password").fill(`${PASSWORD} 2`);
  await password.getByRole("button", { name: "Set password" }).click();
  await expect(page.getByText("Password changed", { exact: true })).toBeVisible();

  // The group lists its member; deleting it asks for the name and leaves the user.
  await sections.getByRole("button", { name: "Groups" }).click();
  await expect(win.getByRole("row", { name: /^family\b/ })).toContainText("bob");
  await win.getByRole("button", { name: "Delete group family" }).click();
  const delGroup = page.getByRole("dialog", { name: "Delete group" });
  await delGroup.getByLabel("Type family to confirm").fill("family");
  await delGroup.getByRole("button", { name: "Delete group" }).click();
  await expect(win.getByText("No group yet")).toBeVisible();

  await sections.getByRole("button", { name: "Users" }).click();
  await expect(bob).not.toContainText("family");
  await win.getByRole("button", { name: "Actions for bob" }).click();
  await page.getByRole("menuitem", { name: "Delete…" }).click();
  const delUser = page.getByRole("dialog", { name: "Delete user" });
  await expect(delUser.getByRole("button", { name: "Delete user" })).toBeDisabled();
  await delUser.getByLabel("Type bob to confirm").fill("bob");
  await delUser.getByRole("button", { name: "Delete user" }).click();
  await expect(bob).toHaveCount(0);

  await page.setViewportSize({ width: 375, height: 812 });
  await expect(win.getByRole("row", { name: /^alice\b/ })).toBeVisible();
  await expectAccessible(page);
});
