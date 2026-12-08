// SPDX-License-Identifier: AGPL-3.0-only

import { expect, test, type Page, type Route } from "@playwright/test";

import { expectAccessible, freshCode, openApp, signIn, closeApp } from "./helpers";

// the setup assistant, the disk wipe, the adoption of a host (invariant 11), the fresh confirmation of the
// and the guided and advanced forms of the screens. Runs last (file
// order): the disk wipe changes the simulated disks. The assistant's and the adoption's states are faked in the
// browser (their backend is proven by server/internal/api tests); the wipe and the forms use the development server.
test.describe.configure({ mode: "serial" });

type Assistant = {
  dismissed: boolean;
  steps: { pool: boolean; share: boolean; user: boolean; protection: boolean };
  roots: string[];
  system: { root_fs: "zfs" | "lvm" | "other"; root_dataset: string | null };
  disks: { free: number; wipeable: number };
  refusal: "no_storage" | null;
  adoption_needed: boolean;
};

const fresh = (): Assistant => ({
  dismissed: false,
  steps: { pool: false, share: false, user: false, protection: false },
  roots: [],
  system: { root_fs: "lvm", root_dataset: null },
  disks: { free: 1, wipeable: 1 },
  refusal: null,
  adoption_needed: false,
});

const json = (route: Route, body: unknown, status = 200) => route.fulfill({ status, contentType: "application/json", body: JSON.stringify(body) });

const TIB = 2 ** 40;
const part = (dev: string, type: string, fstype: string | null, label: string | null, mountpoints: string[] = []) => ({ dev, type, size_bytes: TIB, fstype, label, mountpoints });
type Disk = Record<string, unknown> & { id: string; free: boolean };

/**
 * The disks of a host just installed, as zfs.disk.list reports them since contract 1.11: one empty disk, one with an
 * old pool and an ext4 partition, the system disk and a disk passed to a guest. Paths no simulated Proxmox disk uses.
 */
function hostDisks(): Disk[] {
  const disk = (n: string, dev: string, extra: Record<string, unknown>): Disk => ({
    id: `scsi-0QEMU_QEMU_HARDDISK_drive-${n}`,
    dev,
    size_bytes: 2 * TIB,
    model: "QEMU HARDDISK",
    serial: `drive-${n}`,
    free: false,
    reason: null,
    contents: [],
    guests: [],
    wipe_blocker: null,
    ...extra,
  });
  return [
    disk("scsi3", "/dev/sdw", { free: true }),
    disk("scsi4", "/dev/sdx", { reason: "partitioned", contents: [part("/dev/sdx1", "part", "zfs_member", "oldpool"), part("/dev/sdx2", "part", "ext4", "photos")] }),
    disk("scsi0", "/dev/sdy", { reason: "system", wipe_blocker: "system", contents: [part("/dev/sdy3", "part", "LVM2_member", null), part("/dev/mapper/pve-root", "lvm", "ext4", null, ["/"])] }),
    disk("scsi5", "/dev/sdz", { reason: "guest", wipe_blocker: "guest", guests: [105] }),
  ];
}

/** GET /storage/free-disks and POST /storage/disks/{id}/wipe on `disks`; a wiped disk becomes free. */
async function fakeDisks(page: Page, disks: Disk[]) {
  const wiped: { id: string; confirm: string }[] = [];
  await page.route("**/api/v1/storage/free-disks", (route) => json(route, { disks }));
  await page.route("**/api/v1/storage/disks/*/wipe", async (route) => {
    const id = decodeURIComponent(new URL(route.request().url()).pathname.split("/").at(-2)!);
    const { confirm } = route.request().postDataJSON() as { confirm: string };
    wiped.push({ id, confirm });
    const d = disks.find((x) => x.id === id);
    if (!d || d.wipe_blocker) return json(route, { error: { code: "disk_in_use", message: "in use" } }, 409);
    if (confirm !== d.serial) return json(route, { error: { code: "confirm_mismatch", message: "mismatch" } }, 409);
    Object.assign(d, { free: true, reason: null, contents: [] });
    await json(route, { id, cleared: ["/dev/sdx1", "/dev/sdx2", "/dev/sdx"] });
  });
  return wiped;
}

/** GET and PUT /setup/assistant from `state`; every PUT is recorded. */
async function fakeAssistant(page: Page, state: Assistant) {
  const puts: boolean[] = [];
  await page.route("**/api/v1/setup/assistant", async (route) => {
    if (route.request().method() === "PUT") {
      const { dismissed } = route.request().postDataJSON() as { dismissed: boolean };
      puts.push(dismissed);
      state.dismissed = dismissed;
    }
    await json(route, state);
  });
  return puts;
}

test("Setup assistant: the pool step with free and wipeable disks, then closed and reopened from System", async ({ page }) => {
  const state = fresh();
  const puts = await fakeAssistant(page, state);
  await fakeDisks(page, hostDisks());
  await signIn(page, { assistant: true });

  const panel = page.getByRole("complementary", { name: "Set up your NAS" });
  await expect(panel).toBeVisible();
  await expect(panel.getByText("0 of 4 steps done")).toBeVisible();
  // The pool step is open: it lists what a pool can use, a free disk and one with old data.
  await expect(panel.getByText("Free disks: 1. Disks with old data that can be wiped: 1.")).toBeVisible();
  const disks = panel.getByRole("list", { name: "Disks a pool can use" });
  await expect(disks.getByRole("listitem")).toHaveCount(2);
  await expect(disks.getByRole("listitem").filter({ hasText: "/dev/sdw" })).toContainText("Free");
  await expect(disks.getByRole("button", { name: "Wipe /dev/sdx" })).toBeVisible();
  await expectAccessible(page);

  // The pool wizard is drawn from here, the same dialog as in the Storage app.
  await panel.getByRole("button", { name: "Create a pool" }).click();
  const wizard = page.getByRole("dialog", { name: "Create pool" });
  await expect(wizard.getByRole("checkbox")).toHaveCount(1);
  await wizard.getByRole("button", { name: "Cancel" }).click();

  // Every other step links into its app.
  await panel.getByRole("button", { name: /First NAS user/ }).click();
  await panel.getByRole("button", { name: "Create a user" }).click();
  await expect(page.getByRole("dialog", { name: "New user" })).toBeVisible();
  await page.getByRole("dialog", { name: "New user" }).getByRole("button", { name: "Cancel" }).click();
  await closeApp(page, page.locator("[data-app=users]"));

  // Folded away, it leaves a line with the progress; shown again, it is where it was.
  await panel.getByRole("button", { name: "Fold the setup assistant away" }).click();
  await expect(page.getByText("Setup assistant: 0 of 4 steps done")).toBeVisible();
  await page.getByRole("button", { name: "Show", exact: true }).click();

  // Closed for every administrator: the PUT, then the panel is gone; System → Setup brings it back.
  await panel.getByRole("button", { name: "Close the setup assistant" }).click();
  await expect(panel).toHaveCount(0);
  expect(puts).toEqual([true]);
  const system = await openApp(page, "System", "system");
  await system.getByRole("navigation", { name: "System sections" }).getByRole("button", { name: "Setup" }).click();
  await expectAccessible(page);
  await system.getByRole("button", { name: "Show the setup assistant" }).click();
  await expect(panel).toBeVisible();
  expect(puts).toEqual([true, false]);

  await page.setViewportSize({ width: 375, height: 812 });
  await expect(panel).toBeVisible();
  await expectAccessible(page);
});

test("Setup assistant: the refusal on one LVM disk, and rpool/nas made by the installer", async ({ page }) => {
  const state = { ...fresh(), disks: { free: 0, wipeable: 0 }, refusal: "no_storage" as const };
  await fakeAssistant(page, state);
  await signIn(page, { assistant: true });
  const panel = page.getByRole("complementary", { name: "Set up your NAS" });
  const refusal = panel.getByRole("alert").filter({ hasText: "There is no disk for the NAS" });
  await expect(refusal).toContainText("Proxmox VE is installed on LVM on the only disk of this machine");
  await expect(refusal).toContainText("Add a disk to this machine");
  await expect(refusal).toContainText("reinstall Proxmox VE choosing ZFS");
  await expect(panel.getByRole("button", { name: "Create a pool" })).toHaveCount(0);
  await expectAccessible(page);

  // A host with Proxmox on ZFS: the installer made rpool/nas, so the pool step is done and the share step is next.
  Object.assign(state, { refusal: null, roots: ["rpool/nas"], system: { root_fs: "zfs", root_dataset: "rpool/ROOT/pve-1" }, steps: { ...state.steps, pool: true } });
  await page.reload();
  await expect(panel.getByText("1 of 4 steps done")).toBeVisible();
  await expect(panel.getByRole("button", { name: /Storage for the NAS/ })).toContainText("Done");
  await expect(panel.getByRole("button", { name: /First shared folder/ })).toContainText("Next");
  await panel.getByRole("button", { name: /Storage for the NAS/ }).click();
  await expect(panel.getByText("anaNAS keeps its data in rpool/nas")).toBeVisible();
  await expectAccessible(page);

  // Protection: a schedule and the backup passphrase, each with its link.
  await panel.getByRole("button", { name: /Protect the data/ }).click();
  await expect(panel.getByText("A snapshot schedule")).toBeVisible();
  await expect(panel.getByText("A passphrase for the configuration backup")).toBeVisible();

  // Every step done: the assistant goes away by itself.
  state.steps = { pool: true, share: true, user: true, protection: true };
  await page.reload();
  await expect(page.locator("[data-app=overview]")).toBeVisible();
  await expect(panel).toHaveCount(0);
});

test("Disk wipe: what is on a disk, the serial to type, and the disks that cannot be wiped", async ({ page }) => {
  const wiped = await fakeDisks(page, hostDisks());
  await signIn(page);
  const win = await openApp(page, "Storage", "storage");
  await win.getByRole("navigation", { name: "Storage sections" }).getByRole("button", { name: "Disks" }).click();
  // The card of a disk in the grid, by its exact device path (a partition such as /dev/sdx1 is not its card).
  const card = (dev: string) => win.getByRole("list", { name: "Disks", exact: true }).getByRole("listitem").filter({ has: page.getByText(dev, { exact: true }) });

  // The disk with old data: its card says it can be wiped, its details list the old pool and file system.
  await card("/dev/sdx").getByRole("button").first().click();
  await expect(card("/dev/sdx")).toContainText("Can be wiped");
  const details = win.getByRole("region", { name: "Details of /dev/sdx" });
  await expect(details.getByText("ZFS label of pool oldpool")).toBeVisible();
  await expect(details.getByText("ext4", { exact: true })).toBeVisible();
  await expect(details.getByText("Label photos")).toBeVisible();
  await expectAccessible(page);
  await details.getByRole("button", { name: /^Wipe / }).click();
  const wipe = page.getByRole("dialog", { name: "Wipe /dev/sdx" });
  await expect(wipe.getByText("Everything on this disk will be lost")).toBeVisible();
  const go = wipe.getByRole("button", { name: "Wipe disk" });
  await expect(go).toBeDisabled();
  await wipe.getByLabel("Type drive-scsi4 to confirm").fill("drive-scsi");
  await expect(go).toBeDisabled();
  await wipe.getByLabel("Type drive-scsi4 to confirm").fill("drive-scsi4");
  await expectAccessible(page);
  await go.click();
  // Wiping asks for a fresh confirmation when the sign-in is older than five minutes.
  const identity = page.getByRole("dialog", { name: "Confirm it is you" });
  if (await identity.isVisible().catch(() => false)) {
    await identity.getByLabel("Code").fill(await freshCode());
  }
  await expect(page.getByText("Disk wiped", { exact: true })).toBeVisible();
  await expect(wipe).toHaveCount(0);
  expect(wiped).toEqual([{ id: "scsi-0QEMU_QEMU_HARDDISK_drive-scsi4", confirm: "drive-scsi4" }]);
  await expect(card("/dev/sdx")).toContainText("Free");

  // The system disk is never wiped: the dialog says why and offers no way through.
  await win.getByRole("button", { name: "Close details" }).click();
  await card("/dev/sdy").getByRole("button").first().click();
  const sysDetails = win.getByRole("region", { name: "Details of /dev/sdy" });
  await expect(sysDetails.getByText("Mounted at /")).toBeVisible();
  await sysDetails.getByRole("button", { name: "Why /dev/sdy cannot be wiped" }).click();
  const refused = page.getByRole("dialog", { name: "Wipe /dev/sdy" });
  await expect(refused.getByText("The running Proxmox system is on this disk. anaNAS never touches it.")).toBeVisible();
  await expect(refused.getByRole("button", { name: "Wipe disk" })).toBeDisabled();
  await expectAccessible(page);
  await refused.getByRole("button", { name: "Cancel" }).click();

  // A disk passed to a guest names the guest.
  await win.getByRole("button", { name: "Close details" }).click();
  await card("/dev/sdz").getByRole("button").first().click();
  await win.getByRole("region", { name: "Details of /dev/sdz" }).getByRole("button", { name: "Why /dev/sdz cannot be wiped" }).click();
  await expect(page.getByRole("dialog", { name: "Wipe /dev/sdz" })).toContainText("It is passed to Proxmox guest 105.");
  await page.getByRole("dialog", { name: "Wipe /dev/sdz" }).getByRole("button", { name: "Cancel" }).click();
  expect(wiped).toHaveLength(1);
});

test("Adoption: a new database over a host with anaNAS shares, and a write refused until the host is adopted", async ({ page }) => {
  const adoption = {
    needed: true,
    adopted: false,
    host: { shares: ["Photos", "Docs"], exports: ["tank/media"], users: ["anna"], groups: ["family"], high_uid: 2004, high_gid: 2003 },
  };
  let adopted: unknown;
  await page.route("**/api/v1/system/adoption", async (route) => {
    if (route.request().method() === "POST") {
      adopted = route.request().postDataJSON();
      Object.assign(adoption, { needed: false, adopted: true });
    }
    await json(route, adoption);
  });
  // A write the backend refuses while the adoption is needed.
  await page.route("**/api/v1/groups", async (route) => {
    if (route.request().method() !== "POST") return route.continue();
    await json(route, { error: { code: "adoption_required", message: "adoption_required" } }, 409);
  });
  await signIn(page);

  const shares = await openApp(page, "Shares", "shares");
  const banner = shares.getByRole("alert").filter({ hasText: "This host already has anaNAS settings" });
  await expect(banner).toContainText("Photos, Docs");
  await expect(banner).toContainText("tank/media");
  await expect(banner).toContainText("anna");
  await expect(banner.getByRole("button", { name: "Restore the configuration backup" })).toBeVisible();
  await expectAccessible(page);
  await closeApp(page, shares);

  // The refused write says the same, in the dialog, and the banner is in Users & Groups too.
  const users = await openApp(page, "Users & Groups", "users");
  await expect(users.getByRole("alert").filter({ hasText: "This host already has anaNAS settings" })).toBeVisible();
  await users.getByRole("navigation", { name: "Users & Groups sections" }).getByRole("button", { name: "Groups" }).click();
  await users.getByRole("button", { name: "New group" }).first().click();
  const group = page.getByRole("dialog", { name: "New group" });
  await group.getByLabel("Group name").fill("friends");
  await group.getByRole("button", { name: "Create group" }).click();
  await expect(group.getByText("Restore the configuration backup, or adopt the host, before changing shares or users.")).toBeVisible();
  await group.getByRole("button", { name: "Cancel" }).click();

  // Restore points at System → Restore; Adopt asks first and says what it keeps.
  const usersBanner = users.getByRole("alert").filter({ hasText: "This host already has anaNAS settings" });
  await usersBanner.getByRole("button", { name: "Adopt" }).click();
  const confirm = page.getByRole("dialog", { name: "Adopt this host?" });
  await expect(confirm).toContainText("New users start above UID 2004 and new groups above GID 2003.");
  await expectAccessible(page);
  await confirm.getByRole("button", { name: "Adopt" }).click();
  await expect(page.getByText("Host adopted", { exact: true })).toBeVisible();
  expect(adopted).toEqual({ confirm: "adopt" });
  await expect(usersBanner).toHaveCount(0);

  const storage = await openApp(page, "Storage", "storage");
  await expect(storage.getByText("This host already has anaNAS settings")).toHaveCount(0);
});

test("Fresh confirmation: deleting a share and a new password go through the confirm dialog and are sent again", async ({ page }) => {
  // The development server confirms a recent sign-in by itself: the refusal is faked once per request.
  const seen: string[] = [];
  const once = (path: string, method: string) =>
    page.route(`**/api/v1${path}`, async (route) => {
      const req = route.request();
      if (req.method() !== method) return route.continue();
      seen.push(`${method} ${path}`);
      if (seen.filter((s) => s === `${method} ${path}`).length === 1) return json(route, { error: { code: "confirmation_required", message: "confirm" } }, 403);
      await json(route, {});
    });
  await once("/shares/Docs", "DELETE");
  await once("/users/alice/password", "POST");
  let confirmed = 0;
  await page.route("**/api/v1/auth/confirm", async (route) => {
    confirmed++;
    await json(route, { confirmed_until: new Date(Date.now() + 300_000).toISOString() });
  });
  await signIn(page);

  const shares = await openApp(page, "Shares", "shares");
  await shares.getByRole("button", { name: "Actions for Docs" }).click();
  await page.getByRole("menuitem", { name: "Delete…" }).click();
  const del = page.getByRole("dialog", { name: "Delete share" });
  await del.getByLabel("Type Docs to confirm").fill("Docs");
  await del.getByRole("button", { name: "Delete share" }).click();
  const identity = page.getByRole("dialog", { name: "Confirm it is you" });
  await expect(identity).toBeVisible();
  await expect(identity).toContainText("wiping a disk, a new password for a user, changing NFS exports");
  await expectAccessible(page);
  // The six-digit code is sent by itself once it is complete (OtpInput onComplete): no Confirm click.
  await identity.getByLabel("Code").fill("123456");
  await expect(page.getByText("Share deleted", { exact: true })).toBeVisible();
  expect(seen).toEqual(["DELETE /shares/Docs", "DELETE /shares/Docs"]);
  await closeApp(page, shares);

  const users = await openApp(page, "Users & Groups", "users");
  await users.getByRole("button", { name: "Actions for alice" }).click();
  await page.getByRole("menuitem", { name: "Set password…" }).click();
  const password = page.getByRole("dialog", { name: "Set a new password" });
  await password.getByLabel("Password", { exact: true }).fill("a new password for alice");
  await password.getByLabel("Repeat the password").fill("a new password for alice");
  await password.getByRole("button", { name: "Set password" }).click();
  await expect(identity).toBeVisible();
  await identity.getByLabel("Code").fill("123456");
  await expect(page.getByText("Password changed", { exact: true })).toBeVisible();
  expect(seen.slice(2)).toEqual(["POST /users/alice/password", "POST /users/alice/password"]);
  expect(confirmed).toBe(2);
});

test("Guided and advanced forms: one description, defaults, changed markers and reset", async ({ page }) => {
  await signIn(page);
  const win = await openApp(page, "Storage", "storage");
  await win.getByRole("navigation", { name: "Storage sections" }).getByRole("button", { name: "Datasets" }).click();
  await win.getByRole("button", { name: "New dataset" }).click();
  const dialog = page.getByRole("dialog", { name: "New dataset" });

  // Guided: the parent and the name, with an example; a NAS root may be the parent.
  await expect(dialog.locator("[data-form-mode=guided]")).toBeVisible();
  await expect(dialog.getByText("Example: photos")).toBeVisible();
  await expect(dialog.getByLabel("Compression")).toHaveCount(0);
  await dialog.getByLabel("Name", { exact: true }).fill("modes");

  // Advanced: every field in one form, each with its default; a change is marked and can be reset.
  await dialog.getByRole("radio", { name: "Advanced" }).click();
  await expect(dialog.locator("[data-form-mode=advanced]")).toBeVisible();
  await expect(dialog.getByLabel("Name", { exact: true })).toHaveValue("modes");
  await expect(dialog.getByText("Default: Same as the parent").first()).toBeVisible();
  await dialog.getByRole("combobox", { name: "Compression" }).click();
  await page.getByRole("option", { name: /zstd/ }).click();
  // Two changes are marked: the name (a basic field) and the compression.
  await expect(dialog.getByText("Changed", { exact: true })).toHaveCount(2);
  await expect(dialog.getByRole("button", { name: "Reset Compression to its default" })).toBeVisible();
  await expectAccessible(page);

  // Back to guided: the value survives, and the last step says how many advanced options changed.
  await dialog.getByRole("radio", { name: "Guided" }).click();
  await dialog.getByRole("button", { name: "Next" }).click();
  await expect(dialog.getByText("1 advanced option changed")).toBeVisible();
  await dialog.getByRole("button", { name: "Show advanced options" }).click();
  await dialog.getByRole("button", { name: "Reset Compression to its default" }).click();
  await expect(dialog.getByText(/advanced options, all at their defaults/)).toBeVisible();
  await dialog.getByRole("button", { name: "Back" }).click();
  await dialog.getByRole("button", { name: "Cancel" }).click();

  // The share dataset list never offers a pool or a NAS root itself.
  const shares = await openApp(page, "Shares", "shares");
  await shares.getByRole("button", { name: "New share" }).first().click();
  const share = page.getByRole("dialog", { name: "New share" });
  await share.getByRole("combobox", { name: "Dataset" }).click();
  await expect(page.getByRole("option", { name: "tank", exact: true })).toHaveCount(0);
  await page.keyboard.press("Escape");
  await share.getByRole("button", { name: "Cancel" }).click();
});
