// SPDX-License-Identifier: AGPL-3.0-only

import { expect, request, test, type APIRequestContext, type Page } from "@playwright/test";

// The Files app on a deployed instance, against the real host (run by deploy/accept-files-ui.sh):
// f6alice may read and write the share F6Test, f6bob may not open it at all. Everything this test makes is in
// one folder of its own, removed for good at the end.
test.describe.configure({ mode: "serial" });

const SHARE = "F6Test";
const folder = `ui-${Date.now()}`;
const PNG = Buffer.from("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg==", "base64");
const HTML = "<script>document.title='pwned';window.top.postMessage('pwned','*')</script><p>hello</p>";
const SVG = `<svg xmlns="http://www.w3.org/2000/svg" onload="document.title='pwned'"><circle r="4"/></svg>`;

async function signIn(page: Page, user: string, password: string | undefined) {
  if (!password) throw new Error(`no password for ${user} in the environment`);
  await page.goto("/");
  await page.getByLabel("User name").fill(user);
  await page.getByLabel("Password", { exact: true }).fill(password);
  await page.getByRole("button", { name: "Sign in" }).click();
  await expect(page.locator("[data-app=overview], nav[aria-label=Apps]").first()).toBeVisible();
}

async function openFiles(page: Page) {
  await page.getByRole("navigation", { name: "Apps", exact: true }).getByRole("button", { name: "Files" }).click();
  const win = page.locator("[data-app=files]");
  await expect(win).toBeVisible();
  await win.getByRole("navigation", { name: "Shares and places" }).getByRole("button", { name: SHARE, exact: true }).click();
  return win;
}

const DATASET = "datapool/ananas-f6test";

/** The development administrator, through the API only (it has no NAS account): to take a snapshot. */
async function adminApi(): Promise<APIRequestContext> {
  const password = process.env.ANANAS_ADMIN;
  if (!password) throw new Error("no password for devadmin in the environment");
  const ctx = await request.newContext({ baseURL: process.env.ANANAS_URL, ignoreHTTPSErrors: true });
  const login = await ctx.post("/api/v1/auth/login", { data: { username: "devadmin", password, code: "" } });
  expect(login.status()).toBe(200);
  const csrf = ((await login.json()) as { csrf_token: string }).csrf_token;
  const origin = new URL(process.env.ANANAS_URL!).origin;
  return request.newContext({ baseURL: process.env.ANANAS_URL, ignoreHTTPSErrors: true, storageState: await ctx.storageState(), extraHTTPHeaders: { "X-CSRF-Token": csrf, Origin: origin } });
}

const shown = (page: Page, text: string) => expect(page.getByText(text, { exact: true }).first()).toBeVisible({ timeout: 30_000 });

test("f6alice works in the share; user content never runs in the interface", async ({ page }) => {
  const titles: string[] = [];
  page.on("dialog", (d) => void d.dismiss());
  await page.exposeFunction("seenTitle", (t: string) => titles.push(t));
  await page.addInitScript(() => window.addEventListener("message", (e) => (window as unknown as { seenTitle: (t: string) => void }).seenTitle(String(e.data))));
  await signIn(page, "f6alice", process.env.ANANAS_ALICE);
  const win = await openFiles(page);

  await win.getByRole("button", { name: "New folder" }).click();
  await page.getByRole("dialog", { name: "New folder" }).getByLabel("Name").fill(folder);
  await page.getByRole("dialog", { name: "New folder" }).getByRole("button", { name: "New folder" }).click();
  await win.getByRole("button", { name: `Open the folder ${folder}` }).dblclick();

  await win.locator("input[type=file]").first().setInputFiles([
    { name: "evil.html", mimeType: "text/html", buffer: Buffer.from(HTML) },
    { name: "evil.svg", mimeType: "image/svg+xml", buffer: Buffer.from(SVG) },
    { name: "dot.png", mimeType: "image/png", buffer: PNG },
    { name: "a.txt", mimeType: "text/plain", buffer: Buffer.from("alice was here\n") },
  ]);
  await expect(win.getByRole("region", { name: "Uploads" }).getByText("Done")).toHaveCount(4, { timeout: 60_000 });

  // HTML and SVG are shown as text; the download of either is a sandboxed attachment, even when asked inline.
  await win.getByRole("button", { name: "evil.html", exact: true }).dblclick();
  await expect(page.getByRole("dialog", { name: "evil.html" }).locator("pre")).toHaveText(HTML);
  await page.keyboard.press("Escape");
  for (const name of ["evil.html", "evil.svg"]) {
    const res = await page.request.get(`/api/v1/files/${SHARE}/download?path=${encodeURIComponent(`${folder}/${name}`)}&inline=1`);
    expect(res.status()).toBe(200);
    expect(res.headers()["content-type"]).toBe("application/octet-stream");
    expect(res.headers()["content-security-policy"]).toContain("sandbox");
    expect(res.headers()["content-disposition"]).toMatch(/^attachment/);
    expect(res.headers()["x-content-type-options"]).toBe("nosniff");
  }
  // Even framed by the interface itself, the reply runs nothing.
  await page.evaluate((src) => {
    const f = document.createElement("iframe");
    f.src = src;
    document.body.append(f);
  }, `/api/v1/files/${SHARE}/download?path=${encodeURIComponent(`${folder}/evil.html`)}&inline=1`);
  await page.waitForTimeout(1500);
  expect(titles).toEqual([]);
  expect(await page.title()).not.toBe("pwned");

  // A thumbnail made on the host, in the grid view.
  await win.getByRole("radio", { name: "Grid" }).click();
  const thumb = win.locator("li", { hasText: "dot.png" }).locator("img");
  await expect(thumb).toBeVisible();
  await expect.poll(() => thumb.evaluate((i: HTMLImageElement) => i.naturalWidth)).toBeGreaterThan(0);
  await win.getByRole("radio", { name: "List" }).click();

  // A copy is a job on the host; the job centre and the folder show its end.
  await win.getByRole("button", { name: "Actions for a.txt" }).click();
  await page.getByRole("menuitem", { name: "Copy" }).click();
  await page.getByRole("dialog", { name: "Copy a.txt" }).getByRole("button", { name: "Copy" }).click();
  await expect(win.getByRole("button", { name: "a (copy).txt", exact: true })).toBeVisible({ timeout: 60_000 });

  // Compress and extract, both jobs.
  await win.getByRole("button", { name: "Actions for a.txt" }).click();
  await page.getByRole("menuitem", { name: "Compress" }).click();
  await page.getByRole("dialog", { name: "Compress a.txt" }).getByRole("button", { name: "Compress" }).click();
  await expect(win.getByRole("button", { name: "a.zip", exact: true })).toBeVisible({ timeout: 60_000 });
  await win.getByRole("button", { name: "Actions for a.zip" }).click();
  await page.getByRole("menuitem", { name: "Extract" }).click();
  await page.getByRole("dialog", { name: "Extract a.zip" }).getByRole("button", { name: "Extract" }).click();
  await expect(win.getByRole("button", { name: "Open the folder a" })).toBeVisible({ timeout: 60_000 });

  // A snapshot of the share (taken by the administrator) is browsed under Snapshots and a file restored from it.
  const admin = await adminApi();
  const snap = `ui-${Date.now()}`;
  expect((await admin.post("/api/v1/snapshots", { data: { dataset: DATASET, name: snap } })).status()).toBe(201);
  await win.getByRole("button", { name: "Snapshots", exact: true }).click();
  await win.getByRole("button", { name: `Open the folder ${snap}` }).dblclick();
  await win.getByRole("button", { name: `Open the folder ${folder}` }).dblclick();
  await expect(win.getByText("Snapshots are read-only: restore what you need.")).toBeVisible();
  await win.getByRole("button", { name: "Actions for a.txt" }).click();
  await page.getByRole("menuitem", { name: "Restore" }).click();
  const restore = page.getByRole("dialog", { name: "Restore a.txt" });
  await expect(restore.getByLabel("Restore to")).toHaveValue(`${folder}/a.txt`);
  await restore.getByLabel("Restore to").fill(`${folder}/restored.txt`);
  await restore.getByRole("button", { name: "Restore" }).click();
  await win.getByRole("button", { name: "All files", exact: true }).click();
  await win.getByRole("button", { name: `Open the folder ${folder}` }).dblclick();
  await expect(win.getByRole("button", { name: "restored.txt", exact: true })).toBeVisible({ timeout: 60_000 });
  const gone = await admin.post("/api/v1/snapshots/destroy", { data: { snapshot: `${DATASET}@${snap}`, confirm_name: `${DATASET}@${snap}` } });
  expect(gone.status()).toBeLessThan(300);

  // Search in the current folder.
  await win.getByRole("searchbox", { name: "Search in this folder" }).fill("copy");
  await win.getByRole("searchbox", { name: "Search in this folder" }).press("Enter");
  await expect(win.getByRole("button", { name: "a (copy).txt", exact: true })).toBeVisible();
  await win.getByRole("searchbox", { name: "Search in this folder" }).fill("");

  // The recycle bin: delete, find it there, restore it.
  await win.getByRole("button", { name: "Actions for a (copy).txt" }).click();
  await page.getByRole("menuitem", { name: "Delete", exact: true }).click();
  await page.getByRole("dialog", { name: "Delete 1 item?" }).getByRole("button", { name: "Delete", exact: true }).click();
  await shown(page, "Moved to the recycle bin");
  await win.getByRole("button", { name: "Recycle bin" }).click();
  await win.getByRole("button", { name: `Open the folder ${folder}` }).dblclick();
  await win.getByRole("button", { name: "Actions for a (copy).txt" }).click();
  await page.getByRole("menuitem", { name: "Restore" }).click();
  await page.getByRole("dialog", { name: "Restore a (copy).txt" }).getByRole("button", { name: "Restore" }).click();
  await shown(page, "Restored");

  // Clean up: the test folder goes for good (within five minutes of the sign-in, no second confirmation).
  await win.getByRole("button", { name: "All files", exact: true }).click();
  await win.getByRole("button", { name: `Actions for ${folder}` }).click();
  await page.getByRole("menuitem", { name: "Delete", exact: true }).click();
  const del = page.getByRole("dialog", { name: "Delete 1 item?" });
  await del.getByRole("switch", { name: /Delete for good/ }).click();
  await del.getByRole("button", { name: "Delete for good" }).click();
  await shown(page, "Deleted for good");
});

test("f6bob, without access to the share, sees nothing in it", async ({ page }) => {
  await signIn(page, "f6bob", process.env.ANANAS_BOB);
  const win = await openFiles(page);
  await expect(win.getByText("You have no access here")).toBeVisible();
  const res = await page.request.get(`/api/v1/files/${SHARE}/list?path=`);
  expect(res.status()).toBe(403);
});
