// SPDX-License-Identifier: AGPL-3.0-only

import { expect, test } from "@playwright/test";

import { expectAccessible, openApp, signIn } from "./helpers";

// Runs after app.spec.ts (file order), which creates the administrator. The simulated host starts with the pools
// "tank" (mirror) and "solo" (single disk), three free disks and one partitioned disk.
test.describe.configure({ mode: "serial" });

test("Storage: pools, mirror attach and pool creation", async ({ page }) => {
  await signIn(page);
  const win = await openApp(page, "Storage", "storage");

  await expect(win.getByRole("region", { name: "tank" })).toBeVisible();
  const solo = win.getByRole("region", { name: "solo" });
  await expect(solo.getByText("This pool has no spare copy")).toBeVisible();
  await expectAccessible(page);

  // Attach a mirror disk to the single-disk pool: the card follows the resilver until the pool is a mirror.
  await solo.getByRole("button", { name: "Add a mirror disk" }).click();
  const attach = page.getByRole("dialog", { name: "Add a mirror disk to solo" });
  await attach.getByText("ata-FREE1").click();
  await attach.getByRole("button", { name: "Next" }).click();
  await attach.getByRole("button", { name: "Add disk" }).click();
  await expect(attach).toHaveCount(0);
  await expect(solo.getByText("This pool has no spare copy")).toHaveCount(0, { timeout: 30_000 });
  await expect(solo.getByText("ata-FREE1")).toBeVisible();

  // Create a mirror pool from the two disks left; the partitioned disk cannot be chosen.
  await win.getByRole("button", { name: "Create pool" }).click();
  const create = page.getByRole("dialog", { name: "Create pool" });
  await expect(create.getByRole("listitem").filter({ hasText: "/dev/sdi" })).toContainText("Has partitions");
  await expect(create.getByRole("checkbox")).toHaveCount(2);
  // Guided: the disks first; Next is refused until one is picked.
  await create.getByRole("button", { name: "Next" }).click();
  await expect(create.getByText("Pick at least one disk.")).toBeVisible();
  for (const box of await create.getByRole("checkbox").all()) await box.check();
  await create.getByRole("button", { name: "Next" }).click();
  // The name is checked when the pool is created: a name in use is refused before the server sees it.
  await create.getByLabel("Pool name").fill("tank");
  await create.getByRole("button", { name: "Create pool" }).click();
  await expect(create.getByText("A pool with this name already exists.")).toBeVisible();
  await create.getByLabel("Pool name").fill("vault");
  await create.getByRole("radio", { name: /^Mirror/ }).check();
  await expect(create.getByText("survives 1 disk failure").first()).toBeVisible();
  await expectAccessible(page);
  await create.getByRole("button", { name: "Create pool" }).click();
  await expect(win.getByRole("region", { name: "vault" })).toBeVisible();

  await page.setViewportSize({ width: 375, height: 812 });
  await expect(win.getByRole("region", { name: "vault" })).toBeVisible();
  await expectAccessible(page);
});

test("Storage: create and destroy a dataset", async ({ page }) => {
  await signIn(page);
  const win = await openApp(page, "Storage", "storage");
  await win.getByRole("navigation", { name: "Storage sections" }).getByRole("button", { name: "Datasets" }).click();

  await win.getByRole("button", { name: "New dataset" }).click();
  const dialog = page.getByRole("dialog", { name: "New dataset" });
  await dialog.getByLabel("Name", { exact: true }).fill("e2e");
  await dialog.getByRole("button", { name: "Next" }).click();
  await expect(dialog.getByLabel("Quota")).toBeVisible();
  await dialog.getByRole("button", { name: "Create dataset" }).click();
  await expect(dialog).toHaveCount(0);
  const name = (await win.getByRole("row", { name: /\/e2e\b/ }).getByRole("button", { name: /^Actions for / }).getAttribute("aria-label"))!.replace("Actions for ", "");
  await expectAccessible(page);

  // Destroying asks for the exact name: the button stays disabled until it is typed.
  await win.getByRole("button", { name: `Actions for ${name}` }).click();
  await page.getByRole("menuitem", { name: "Destroy…" }).click();
  const destroy = page.getByRole("dialog", { name: "Destroy dataset" });
  const confirm = destroy.getByRole("button", { name: "Destroy dataset" });
  await expect(confirm).toBeDisabled();
  await destroy.getByLabel(`Type ${name} to confirm`).fill(name.slice(0, -1));
  await expect(confirm).toBeDisabled();
  await destroy.getByLabel(`Type ${name} to confirm`).fill(name);
  await expectAccessible(page);
  await confirm.click();
  await expect(win.getByRole("button", { name: `Actions for ${name}` })).toHaveCount(0);
});

test("Snapshots: take, roll back with a preview, and schedule", async ({ page }) => {
  await signIn(page);
  const win = await openApp(page, "Snapshots", "snapshots");

  // Pick tank/nas, which has three snapshots.
  await win.getByRole("combobox", { name: "Dataset" }).click();
  await page.getByRole("option", { name: "tank/nas", exact: true }).click();
  await expect(win.getByRole("button", { name: "Actions for tank/nas@before-upgrade" })).toBeVisible();
  await expectAccessible(page);

  await win.getByRole("button", { name: "Take snapshot" }).click();
  const take = page.getByRole("dialog", { name: "Take a snapshot" });
  await take.getByRole("textbox", { name: "Name" }).fill("e2e-now");
  await take.getByRole("button", { name: "Take snapshot" }).click();
  await expect(win.getByRole("button", { name: "Actions for tank/nas@e2e-now" })).toBeVisible();

  // Rolling back to the oldest snapshot names every newer snapshot it destroys.
  await win.getByRole("button", { name: "Actions for tank/nas@before-upgrade" }).click();
  await page.getByRole("menuitem", { name: "Roll back…" }).click();
  const rollback = page.getByRole("dialog", { name: "Roll back tank/nas" });
  const doomed = rollback.getByRole("list", { name: "Snapshots that will be destroyed" });
  await expect(doomed.getByRole("listitem")).toHaveCount(3);
  await expect(doomed).toContainText("e2e-now");
  await expect(rollback.getByRole("button", { name: "Clone instead" })).toBeVisible();
  await expectAccessible(page);
  await rollback.getByLabel("Type tank/nas@before-upgrade to confirm").fill("tank/nas@before-upgrade");
  await rollback.getByRole("button", { name: "Roll back", exact: true }).click();
  await expect(win.getByRole("button", { name: "Actions for tank/nas@e2e-now" })).toHaveCount(0);

  // A schedule for a dataset.
  await win.getByRole("navigation", { name: "Snapshots sections" }).getByRole("button", { name: "Schedules" }).click();
  await win.getByRole("button", { name: "Add schedule" }).first().click();
  const policy = page.getByRole("dialog", { name: "Add schedule" });
  await policy.getByRole("combobox", { name: "Dataset" }).click();
  await page.getByRole("option", { name: "tank/backups", exact: true }).click();
  await policy.getByRole("button", { name: "Next" }).click();
  await policy.getByRole("textbox", { name: "Daily" }).fill("7");
  await expectAccessible(page);
  await policy.getByRole("button", { name: "Save schedule" }).click();
  await expect(win.getByRole("switch", { name: "Schedule of tank/backups" })).toBeChecked();

  await page.setViewportSize({ width: 375, height: 812 });
  await expect(win.getByRole("switch", { name: "Schedule of tank/backups" })).toBeVisible();
  await expectAccessible(page);
});
