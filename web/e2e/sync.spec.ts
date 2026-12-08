// SPDX-License-Identifier: AGPL-3.0-only

import { expect, test, type Page } from "@playwright/test";

import { expectAccessible, freshCode, openApp, signIn } from "./helpers";

// The Cloud app against the development server's simulated cloud (server/internal/api/devcloud_test.go): an OAuth
// paste is accepted when the address holds code=, iCloud always asks a code and refuses 000000, a dry run
// previews three changes and a two-way run reports the conflict Docs/shared.txt. Runs after st-files.spec.ts
// (file order), which gives admin a NAS account and shares tank/nas as Docs.
test.describe.configure({ mode: "serial" });

async function toast(page: Page, title: string) {
  await expect(page.getByText(title, { exact: true }).first()).toBeVisible();
}

/** The fresh confirmation appears only when the last one is too old. */
async function confirmIfAsked(page: Page) {
  const confirm = page.getByRole("dialog", { name: "Confirm it is you" });
  if (await confirm.isVisible({ timeout: 2000 }).catch(() => false)) await confirm.getByLabel("Code").fill(await freshCode());
}

test("Cloud: accounts, a one-way pair with preview, a two-way task with a conflict, the recovery backup", async ({ page }) => {
  await signIn(page);
  const win = await openApp(page, "Cloud", "cloudsync");
  await expect(win.getByText("Add a signed-in account first.")).toBeVisible();
  await expect(win.getByRole("button", { name: "New task" }).first()).toBeDisabled();
  await win.getByRole("button", { name: "Accounts" }).click();
  await expect(win.getByText("No cloud account yet")).toBeVisible();
  await expectAccessible(page);

  // OneDrive: the browser sign-in, then the paste of the address it lands on.
  await win.getByRole("button", { name: "Add account" }).first().click();
  let form = page.getByRole("dialog", { name: "Add a cloud account" });
  await form.getByLabel("Account name").fill("Family OneDrive");
  await expectAccessible(page);
  await form.getByRole("button", { name: "Sign in" }).click();
  const oauth = page.getByRole("dialog", { name: "Sign in to OneDrive" });
  await expect(oauth.getByRole("link", { name: "Open the sign-in page" })).toHaveAttribute("href", /^https?:\/\//);
  const address = oauth.getByLabel("Address of the page that did not load");
  const prefix = (await address.getAttribute("placeholder"))!.replace(/…$/, "");
  await address.fill("https://example.com/elsewhere");
  await oauth.getByRole("button", { name: "Finish sign-in" }).click();
  await expect(oauth.getByText(`Paste the address that starts with ${prefix}`)).toBeVisible();
  await expectAccessible(page);
  await address.fill(`${prefix}?state=dev&code=dev-code`);
  await oauth.getByRole("button", { name: "Finish sign-in" }).click();
  await toast(page, "Account signed in");
  await expect(win.locator("[data-remote=family-onedrive]")).toContainText("Ready");

  // iCloud Drive: Apple ID and password, then the 2FA code; a wrong code is refused.
  await win.getByRole("button", { name: "Add account" }).first().click();
  form = page.getByRole("dialog", { name: "Add a cloud account" });
  await form.getByRole("combobox", { name: "Service" }).click();
  await page.getByRole("option", { name: "iCloud", exact: true }).click();
  await form.getByLabel("Account name").fill("My iCloud");
  await form.getByLabel("Apple ID").fill("someone@icloud.com");
  await form.getByLabel("Password", { exact: true }).fill("an apple password");
  await form.getByRole("button", { name: "Sign in" }).click();
  const code = page.getByRole("dialog", { name: "Verification code" });
  await code.getByLabel("Code", { exact: true }).fill("000000");
  await code.getByRole("button", { name: "Verify" }).click();
  await expect(code.getByRole("alert").last()).toBeVisible();
  await expectAccessible(page);
  await code.getByLabel("Code", { exact: true }).fill("123456");
  await code.getByRole("button", { name: "Verify" }).click();
  await toast(page, "Account signed in");
  await expect(win.locator("[data-remote=my-icloud]")).toContainText("iCloud Drive");
  await expect(win.locator("[data-remote=my-icloud]")).toContainText("The iCloud sign-in lasts until");

  // The recovery switch is a property of the account.
  await win.locator("[data-remote=family-onedrive]").getByRole("switch", { name: /Recovery destination/ }).click();
  await expect(win.locator("[data-remote=family-onedrive]").getByRole("switch", { name: /Recovery destination/ })).toBeChecked();

  // A one-way pair in guided mode: three steps, the folder from the picker, then the preview of both tasks.
  await win.getByRole("button", { name: "Tasks" }).click();
  await win.getByRole("button", { name: "New task" }).first().click();
  const wizard = page.getByRole("dialog", { name: "New sync task" });
  await wizard.getByRole("button", { name: "Next" }).click();
  await expect(wizard.getByText("This cannot be empty.")).toBeVisible();
  await wizard.getByLabel("Task name").fill("Documents");
  await expect(wizard.getByRole("combobox", { name: "Direction" })).toContainText("One-way pair");
  await expectAccessible(page);
  await wizard.getByRole("button", { name: "Next" }).click();
  await expect(wizard.getByRole("combobox", { name: "Dataset" })).toContainText("tank/nas");
  await wizard.getByRole("button", { name: "Choose a folder" }).first().click();
  await page.getByRole("list", { name: "Folders" }).getByRole("button", { name: "Documents" }).click();
  await page.getByRole("button", { name: "Choose /Documents" }).click();
  await expect(wizard.getByLabel("Folder on the NAS")).toHaveValue("Documents");
  await wizard.getByRole("button", { name: "Next" }).click();
  await expect(wizard.getByLabel("Deletion limit", { exact: true })).toHaveValue("50");
  await expectAccessible(page);
  await wizard.getByRole("button", { name: "Create and preview" }).click();
  await toast(page, "2 tasks created");
  const preview = page.getByRole("dialog", { name: "Preview" });
  await expect(preview.getByRole("region", { name: "Documents (upload)" })).toContainText("3 changes");
  await expect(preview.getByRole("region", { name: "Documents (download)" })).toContainText("3 changes");
  await expectAccessible(page);
  await preview.getByRole("region", { name: "Documents (upload)" }).getByRole("button", { name: "Run now" }).click();

  // The run is a job: its log opens, and the task shows how it went.
  const job = page.getByRole("dialog").filter({ hasText: "Log" });
  await expect(job.getByText("Completed").first()).toBeVisible({ timeout: 30_000 });
  await job.getByRole("button", { name: "Close", exact: true }).click();
  await expect(job).toHaveCount(0);
  const upRow = win.getByRole("row", { name: /Documents \(upload\)/ });
  await expect(upRow).toContainText("Completed");
  // Its preview succeeded too, so the download may run.
  await expect(win.getByRole("row", { name: /Documents \(download\)/ }).getByRole("button", { name: "Run", exact: true })).toBeEnabled();

  // A two-way task with iCloud Drive in advanced mode: it must be allowed explicitly.
  await win.getByRole("button", { name: "New task" }).first().click();
  const two = page.getByRole("dialog", { name: "New sync task" });
  await two.getByRole("radio", { name: "Advanced" }).click();
  await two.getByLabel("Task name").fill("Shared");
  await two.getByRole("combobox", { name: "Account" }).click();
  await page.getByRole("option", { name: "My iCloud" }).click();
  await two.getByRole("combobox", { name: "Direction" }).click();
  await page.getByRole("option", { name: /Two-way/ }).click();
  await two.getByLabel("Deletion limit", { exact: true }).fill("150");
  await two.getByRole("button", { name: "Create and preview" }).click();
  await expect(two.getByText("Write a percentage from 1 to 100.")).toBeVisible();
  await expect(two.getByText("Two-way sync with iCloud Drive must be allowed explicitly.")).toBeVisible();
  await two.getByLabel("Deletion limit", { exact: true }).fill("20");
  await two.getByRole("switch", { name: /Allow two-way sync with iCloud Drive/ }).click();
  await two.getByLabel("Bandwidth windows").fill("08:00,512k 23:00,off");
  await expectAccessible(page);
  await two.getByRole("button", { name: "Create and preview" }).click();
  await toast(page, "Task created");
  await preview.getByRole("button", { name: "Run now" }).click();
  await expect(job.getByText("Completed").first()).toBeVisible({ timeout: 30_000 });
  await job.getByRole("button", { name: "Close", exact: true }).click();
  await expect(job).toHaveCount(0);

  // The conflict waits in the queue; both versions are on the NAS.
  const sharedRow = win.getByRole("row", { name: /Shared 1 conflict|Shared tank/ });
  await expect(sharedRow).toContainText("1 conflict");
  await sharedRow.getByRole("button", { name: "Actions for Shared" }).click();
  await page.getByRole("menuitem", { name: "Conflicts" }).click();
  const conflicts = page.getByRole("dialog", { name: "Conflicts of Shared" });
  await expect(conflicts.getByText("Docs/shared.txt")).toBeVisible();
  await expectAccessible(page);
  await conflicts.getByRole("button", { name: "Mark as solved" }).click();
  await expect(conflicts.getByText("No pending conflicts.")).toBeVisible();
  await conflicts.getByRole("button", { name: "Close", exact: true }).click();
  await expect(sharedRow).not.toContainText("conflict");

  // A change must be previewed again before the task may run.
  await upRow.getByRole("button", { name: "Actions for Documents (upload)" }).click();
  await page.getByRole("menuitem", { name: "Change" }).click();
  const edit = page.getByRole("dialog", { name: "Change Documents (upload)" });
  await edit.getByRole("radio", { name: "Advanced" }).click();
  await edit.getByLabel("Leave out").fill("Temp");
  await edit.getByRole("button", { name: "Save and preview" }).click();
  await toast(page, "Task saved");
  await expect(preview.getByRole("region", { name: "Documents (upload)" })).toContainText("3 changes");
  await preview.getByRole("button", { name: "Close", exact: true }).click();

  // Recovery: the passphrase (fresh confirmation), then a backup now.
  await win.getByRole("button", { name: "Recovery" }).click();
  await expect(win.getByText("No passphrase yet")).toBeVisible();
  await expect(win.getByText("Family OneDrive")).toBeVisible();
  await win.getByRole("button", { name: "Set passphrase" }).click();
  const pass = page.getByRole("dialog", { name: "Backup passphrase" });
  await pass.getByLabel("Passphrase", { exact: true }).fill("short");
  await pass.getByRole("button", { name: "Save passphrase" }).click();
  await expect(pass.getByText("Use at least 12 characters.")).toBeVisible();
  await pass.getByLabel("Passphrase", { exact: true }).fill("a long backup passphrase");
  await pass.getByLabel("Repeat the passphrase").fill("a long backup passphrase");
  await pass.getByRole("button", { name: "Save passphrase" }).click();
  await confirmIfAsked(page);
  await toast(page, "Passphrase saved");
  await win.getByRole("button", { name: "Back up now" }).click();
  await toast(page, "Backup written");
  await expectAccessible(page);

  // The upload of the backup is a job: its log is open.
  await job.getByRole("button", { name: "Close", exact: true }).click();
  await expect(job).toHaveCount(0);

  // Leave the form mode as later files expect it: guided.
  await win.getByRole("button", { name: "Tasks" }).click();
  await win.getByRole("button", { name: "New task" }).first().click();
  await page.getByRole("dialog", { name: "New sync task" }).getByRole("radio", { name: "Guided" }).click();
  await page.getByRole("dialog", { name: "New sync task" }).getByRole("button", { name: "Cancel" }).click();
});
