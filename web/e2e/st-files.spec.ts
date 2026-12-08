// SPDX-License-Identifier: AGPL-3.0-only

import { expect, test, type Page } from "@playwright/test";

import { expectAccessible, freshCode, openApp, signIn, closeApp } from "./helpers";

// The Files app against the development server's in-memory file system (server/internal/api/devfs_test.go).
// Runs after shares.spec.ts (file order), which shares tank/nas as Docs. Permissions are the host's job: the two
// users test runs against the real host (deploy/accept-files.sh and the deployed run of this app).
test.describe.configure({ mode: "serial" });

const SMB_PASSWORD = "a password for admin smb";

async function toast(page: Page, title: string) {
  await expect(page.getByText(title, { exact: true }).first()).toBeVisible();
}

test("Files: an administrator gets a NAS account, then manages files", async ({ page }) => {
  await signIn(page);

  // Without a NAS account the app says why and where to get one.
  let win = await openApp(page, "Files", "files");
  await expect(win.getByText("Your account has no NAS account")).toBeVisible();
  await expectAccessible(page);
  await win.getByRole("button", { name: "Open Users & Groups" }).click();
  const users = page.locator("[data-app=users]");
  const adminRow = users.getByRole("row", { name: /^admin\b/ });
  await expect(adminRow).toContainText("No NAS account");
  await adminRow.getByRole("button", { name: "Actions for admin" }).click();
  await page.getByRole("menuitem", { name: "Give a NAS account" }).click();

  // The form description in guided mode: two basic fields, checked before the server sees them.
  const link = page.getByRole("dialog", { name: "Give admin a NAS account" });
  await expect(link.getByRole("radio", { name: "Guided" })).toBeChecked();
  await link.getByLabel("Password for SMB", { exact: true }).fill(SMB_PASSWORD);
  await link.getByLabel("Repeat the password").fill("something else");
  await link.getByRole("button", { name: "Create NAS account" }).click();
  await expect(link.getByText("The two passwords differ.")).toBeVisible();
  await link.getByLabel("Repeat the password").fill(SMB_PASSWORD);
  await expectAccessible(page);
  await link.getByRole("button", { name: "Create NAS account" }).click();
  await toast(page, "NAS account created");
  await expect(adminRow).not.toContainText("No NAS account");
  await closeApp(page, users);

  // Linked, the administrator can be given a share like any NAS user (shares.spec.ts deleted its Docs).
  const shares = await openApp(page, "Shares", "shares");
  await shares.getByRole("button", { name: "New share" }).first().click();
  const share = page.getByRole("dialog", { name: "New share" });
  await share.getByLabel("Share name").fill("Docs");
  await share.getByRole("combobox", { name: "Dataset" }).click();
  await page.getByRole("option", { name: "tank/nas", exact: true }).click();
  await share.getByRole("button", { name: "Next" }).click();
  await share.getByRole("radiogroup", { name: "Access of admin" }).getByRole("radio", { name: "Read & write" }).click();
  await share.getByRole("button", { name: "Next" }).click();
  await share.getByRole("button", { name: "Create share" }).click();
  await toast(page, "Share created");
  await closeApp(page, shares);

  // Now the shares open. Root of Docs: the dev file system has Documents and Photos.
  await closeApp(page, win);
  win = await openApp(page, "Files", "files");
  await expect(win.getByRole("button", { name: "Open the folder Documents" })).toBeVisible();
  await expect(win.getByRole("button", { name: "Open the folder .recycle" })).toHaveCount(0);
  await expectAccessible(page);

  // Previews: text is read into a <pre>; an HTML file is shown as its source, never rendered (invariant 9).
  await win.getByRole("button", { name: "Open the folder Documents" }).dblclick();
  await win.getByRole("button", { name: "page.html", exact: true }).dblclick();
  const preview = page.getByRole("dialog", { name: "page.html" });
  await expect(preview.locator("pre")).toHaveText("<script>alert(1)</script>");
  await preview.getByRole("button", { name: "Close" }).first().click();

  // A new folder through the described form, then an upload, then an upload of the same name.
  await win.getByRole("button", { name: "New folder" }).click();
  const mkdir = page.getByRole("dialog", { name: "New folder" });
  await expect(mkdir.getByText("Example: Holidays 2026")).toBeVisible();
  await mkdir.getByLabel("Name").fill("Holidays");
  await mkdir.getByRole("button", { name: "New folder" }).click();
  await toast(page, "Folder created");
  await expect(win.getByRole("button", { name: "Open the folder Holidays" })).toBeVisible();

  const input = win.locator("input[type=file]").first();
  await input.setInputFiles({ name: "report.txt", mimeType: "text/plain", buffer: Buffer.from("quarterly report\n") });
  await expect(win.getByRole("region", { name: "Uploads" })).toContainText("Done");
  await expect(win.getByRole("button", { name: "report.txt", exact: true })).toBeVisible();
  await input.setInputFiles({ name: "report.txt", mimeType: "text/plain", buffer: Buffer.from("quarterly report, revised\n") });
  const clash = page.getByRole("dialog", { name: "1 file is already there" });
  await clash.getByRole("button", { name: "Replace" }).click();
  await expect(win.getByRole("region", { name: "Uploads" }).getByText("Done")).toHaveCount(2);
  await win.getByRole("button", { name: "report.txt", exact: true }).dblclick();
  await expect(page.getByRole("dialog", { name: "report.txt" }).locator("pre")).toHaveText("quarterly report, revised");
  await page.getByRole("dialog", { name: "report.txt" }).getByRole("button", { name: "Close" }).first().click();

  // Drag and drop onto a folder moves the item.
  await win.getByRole("row", { name: /report\.txt/ }).dragTo(win.getByRole("row", { name: /Holidays/ }));
  await toast(page, "Moved");
  await expect(win.getByRole("button", { name: "report.txt", exact: true })).toHaveCount(0);

  // Search in the current folder finds it below, and the result leads to its folder.
  await win.getByRole("searchbox", { name: "Search in this folder" }).fill("report");
  await win.getByRole("searchbox", { name: "Search in this folder" }).press("Enter");
  await expect(win.getByRole("cell", { name: "Documents/Holidays" })).toBeVisible();
  await win.getByRole("button", { name: "Documents/Holidays" }).click();
  await expect(win.getByRole("navigation", { name: "Location" })).toContainText("Holidays");

  // Grid view, kept in the preferences.
  await win.getByRole("radio", { name: "Grid" }).click();
  await expect(win.getByRole("list", { name: "1 item" })).toBeVisible();
  await expectAccessible(page);
  await win.getByRole("radio", { name: "List" }).click();

  // Delete goes to the recycle bin; restore puts it back where it was.
  await win.getByRole("checkbox", { name: "Select report.txt" }).click();
  await win.getByRole("button", { name: "Actions", exact: true }).click();
  await page.getByRole("menuitem", { name: "Delete", exact: true }).click();
  await page.getByRole("dialog", { name: "Delete 1 item?" }).getByRole("button", { name: "Delete", exact: true }).click();
  await toast(page, "Moved to the recycle bin");
  await win.getByRole("button", { name: "Recycle bin" }).click();
  await win.getByRole("button", { name: "Open the folder Documents" }).dblclick();
  await win.getByRole("button", { name: "Open the folder Holidays" }).dblclick();
  await win.getByRole("button", { name: "Actions for report.txt" }).click();
  await page.getByRole("menuitem", { name: "Restore" }).click();
  const restore = page.getByRole("dialog", { name: "Restore report.txt" });
  await expect(restore.getByLabel("Restore to")).toHaveValue("Documents/Holidays/report.txt");
  await restore.getByRole("button", { name: "Restore" }).click();
  await toast(page, "Restored");

  // Deleting for good needs a fresh confirmation. The sign-in still counts, so the server's refusal
  // after five minutes is simulated once; the dialog asks for the code and the request is sent again.
  await win.getByRole("button", { name: "All files", exact: true }).click();
  await win.getByRole("button", { name: "Open the folder Documents" }).dblclick();
  let refused = false;
  await page.route("**/api/v1/files/Docs/delete", async (route) => {
    if (refused) return route.continue();
    refused = true;
    await route.fulfill({ status: 403, contentType: "application/json", body: JSON.stringify({ error: { code: "confirmation_required", message: "confirm" } }) });
  });
  await win.getByRole("checkbox", { name: "Select notes.txt" }).click();
  await win.getByRole("button", { name: "Actions", exact: true }).click();
  await page.getByRole("menuitem", { name: "Delete", exact: true }).click();
  const del = page.getByRole("dialog", { name: "Delete 1 item?" });
  await del.getByRole("switch", { name: /Delete for good/ }).click();
  await del.getByRole("button", { name: "Delete for good" }).click();
  const confirm = page.getByRole("dialog", { name: "Confirm it is you" });
  await expect(confirm).toBeVisible();
  await expectAccessible(page);
  await confirm.getByLabel("Code").fill(await freshCode());
  await toast(page, "Deleted for good");
  await page.unroute("**/api/v1/files/Docs/delete");

  // A snapshot is read-only: restoring a file over the live one asks for "replace" in the advanced options.
  await win.getByRole("button", { name: "Snapshots", exact: true }).click();
  await win.getByRole("button", { name: "Open the folder daily-1" }).dblclick();
  await win.getByRole("button", { name: "Open the folder Documents" }).dblclick();
  await expect(win.getByText("Snapshots are read-only: restore what you need.")).toBeVisible();
  await expect(win.getByRole("button", { name: "Upload" })).toHaveCount(0);
  await win.getByRole("button", { name: "Actions for notes.txt" }).click();
  await page.getByRole("menuitem", { name: "Restore" }).click();
  const fromSnap = page.getByRole("dialog", { name: "Restore notes.txt" });
  await expect(fromSnap.getByLabel("Restore to")).toHaveValue("Documents/notes.txt");
  await expect(fromSnap.getByText("1 advanced option, at its default")).toBeVisible();
  await fromSnap.getByRole("radio", { name: "Advanced" }).click();
  await fromSnap.getByRole("switch", { name: "Replace what exists" }).click();
  await expect(fromSnap.getByText("Changed")).toBeVisible();
  await fromSnap.getByRole("radio", { name: "Guided" }).click();
  await expect(fromSnap.getByText("1 advanced option changed")).toBeVisible();
  await fromSnap.getByRole("button", { name: "Restore" }).click();
  await toast(page, "Restored");

  // Compress a folder into a zip (a job on the host), then extract it.
  await win.getByRole("button", { name: "All files", exact: true }).click();
  await win.getByRole("checkbox", { name: "Select Documents" }).click();
  await win.getByRole("button", { name: "Actions", exact: true }).click();
  await page.getByRole("menuitem", { name: "Compress" }).click();
  const zip = page.getByRole("dialog", { name: "Compress Documents" });
  await expect(zip.getByLabel("Name")).toHaveValue("Documents.zip");
  await zip.getByRole("button", { name: "Compress" }).click();
  await expect(win.getByRole("button", { name: "Documents.zip", exact: true })).toBeVisible();
  await win.getByRole("button", { name: "Actions for Documents.zip" }).click();
  await page.getByRole("menuitem", { name: "Extract" }).click();
  const unzip = page.getByRole("dialog", { name: "Extract Documents.zip" });
  await expect(unzip.getByLabel("Folder")).toHaveValue("Documents");
  await unzip.getByLabel("Folder").fill("Unpacked");
  await unzip.getByRole("button", { name: "Extract" }).click();
  await expect(win.getByRole("button", { name: "Open the folder Unpacked" })).toBeVisible();
});

test("UI kit: the described form in both modes", async ({ page }) => {
  await page.goto("/ui-kit#described");
  const section = page.locator("#described");
  await expect(section.getByText("Example: Photos")).toBeVisible();
  await section.getByRole("radio", { name: "Advanced" }).first().click();
  await expect(section.getByText("Default: On")).toBeVisible();
  await expectAccessible(page, "#described");
});
