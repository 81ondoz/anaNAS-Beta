// SPDX-License-Identifier: AGPL-3.0-only

import { expect, test, type Page, type Route } from "@playwright/test";

import { expectAccessible, freshCode, openApp, signIn } from "./helpers";

// The Protection app. The first test runs against the development server as it is (its
// simulated agent reports no incident): the state, the rules saved with a fresh confirmation, the events. The
// development server cannot open an incident, so the second test answers the guard routes in the browser with
// an incident of a blocked account (the evidence, two held snapshots, a failed step) and checks the requests the
// app sends: the release repeating the account, the lock date (extend only), write-once and the guided restore.
// It runs after sync.spec.ts and before z-backup.spec.ts (file order).
test.describe.configure({ mode: "serial" });

/** The fresh confirmation appears only when the last one is too old. */
async function confirmIfAsked(page: Page) {
  const confirm = page.getByRole("dialog", { name: "Confirm it is you" });
  if (await confirm.isVisible({ timeout: 2000 }).catch(() => false)) await confirm.getByLabel("Code").fill(await freshCode());
}

async function toast(page: Page, title: string | RegExp) {
  await expect(page.getByText(title).first()).toBeVisible();
}

test("Protection: state, rules saved on the host, exclusions, events", async ({ page }) => {
  await signIn(page);
  const win = await openApp(page, "Protection", "guard");
  await expect(win.getByRole("heading", { name: "Status" })).toBeVisible();
  await expect(win.getByText("Rules last applied")).toBeVisible();
  await expectAccessible(page);

  await win.getByRole("button", { name: "Rules", exact: true }).click();
  const rate = win.getByLabel("Files renamed or rewritten");
  await rate.fill("2");
  await win.getByRole("button", { name: "Save rules" }).click();
  await expect(win.getByText("Between 5 and 100000.")).toBeVisible();
  await rate.fill("50");
  await win.getByLabel("Endings", { exact: true }).fill(".crypt\nlocked");
  await expectAccessible(page);
  const saved = page.waitForRequest((r) => r.url().endsWith("/api/v1/guard/rules") && r.method() === "PUT");
  await win.getByRole("button", { name: "Save rules" }).click();
  await confirmIfAsked(page);
  const body = (await saved).postDataJSON();
  expect(body.rate_files).toBe(50);
  expect(body.extensions).toEqual([".crypt", ".locked"]);
  await toast(page, /^Rules saved/);

  await win.getByRole("button", { name: "Exclusions", exact: true }).click();
  await win.getByLabel("Client addresses").fill("not an address");
  await win.getByRole("button", { name: "Save exclusions" }).click();
  await expect(win.getByText("Not an address or subnet: not an address")).toBeVisible();
  await expectAccessible(page);

  await win.getByRole("button", { name: "Events", exact: true }).click();
  await expect(win.getByText("Nothing has happened yet.")).toBeVisible();
  await expectAccessible(page);
});

const incident = {
  id: "g-42",
  opened: "2026-11-24T10:05:00Z",
  account: "mario",
  address: "192.168.1.50",
  share: "Docs",
  reason: "rate",
  detail: "41 files renamed or rewritten in 60 s",
  first_suspicious: "2026-11-24T10:04:12Z",
  files: Array.from({ length: 14 }, (_, i) => `Reports/report-${i}.docx`),
  holds: [
    { snapshot: "tank/nas@ananas-guard-g-42", fresh: true },
    { snapshot: "tank/nas@daily-2026-11-24", fresh: false },
  ],
  errors: ["cloud: no running job"],
  active: true,
  interface_user: "mario",
};

function guardState() {
  return {
    rules: {
      enabled: true,
      rate_files: 40,
      rate_seconds: 60,
      delete_files: 500,
      extension_files: 3,
      extensions: [],
      canaries: true,
      exclusions: { accounts: [], addresses: [], shares: [] },
      worm: [] as { share: string; folder: string; grace_seconds: number }[],
    },
    applied: { at: "2026-11-24T10:00:00Z", error: "" },
    host: {
      enabled: true,
      cloud_paused: true,
      incidents: [incident],
      canaries: [{ share: "Docs", ok: false, bad: [".ananas-canary-a"] }],
      audit: { last_line: "2026-11-24T10:05:00Z" },
      worm: { last_sweep: "2026-11-24T10:05:00Z", locked: 3, errors: [] },
    },
    host_error: "",
    datasets: [
      { name: "tank", shares: [], lock_until: null, root: true },
      { name: "tank/nas", shares: ["Docs"], lock_until: "2030-01-01T23:59:59Z", root: false },
    ],
    shares: [
      { name: "Docs", dataset: "tank/nas", time_machine: false },
      { name: "Mac", dataset: "tank/mac", time_machine: true },
    ],
  };
}

const job = {
  id: "0123456789abcdef01234567",
  kind: "guard.restore",
  state: "succeeded",
  title: "Restore",
  progress: 100,
  message: "",
  params: {},
  result: null,
  error: "",
  created_by: "admin",
  created_at: "2026-11-24T10:10:00Z",
  started_at: "2026-11-24T10:10:00Z",
  finished_at: "2026-11-24T10:10:02Z",
};

test("Protection: an incident with its evidence, the release, lock dates, write-once and the guided restore", async ({ page }) => {
  const state = guardState();
  const sent: Record<string, unknown> = {};
  const json = (route: Route, body: unknown) => route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify(body) });
  await page.route("**/api/v1/guard**", async (route) => {
    const r = route.request();
    const path = new URL(r.url()).pathname.replace("/api/v1", "");
    if (r.method() !== "GET") sent[path] = r.postDataJSON();
    if (path === "/guard") return json(route, state);
    if (path === "/guard/events") return json(route, { events: [{ seq: 1, time: incident.opened, type: "detected", incident: "g-42", account: "mario", address: incident.address, share: "Docs", detail: incident.detail }] });
    if (path === "/guard/rules") {
      state.rules = r.postDataJSON();
      return json(route, state);
    }
    if (path === "/guard/incidents/g-42/release") {
      state.host.incidents = [{ ...incident, active: false, released: "2026-11-24T11:00:00Z" } as typeof incident];
      state.host.cloud_paused = false;
      return json(route, { incident: "g-42", account_enabled: true, interface_user_enabled: true, holds_released: [] });
    }
    if (path === "/guard/locks") return json(route, { dataset: "tank/nas", lock_until: r.postDataJSON().until });
    if (path === "/guard/restore/changes")
      return json(route, {
        snapshot: "tank/nas@daily-2026-11-24",
        dataset: "tank/nas",
        share: "Docs",
        truncated: false,
        changes: [
          { change: "modified", type: "file", path: "Reports/report-0.docx" },
          { change: "renamed", type: "file", path: "Reports/report-1.docx", new_path: "Reports/report-1.docx.crypt" },
          { change: "removed", type: "directory", path: "Old" },
          { change: "added", type: "file", path: "README-DECRYPT.txt" },
        ],
      });
    if (path === "/guard/restore") return route.fulfill({ status: 202, contentType: "application/json", body: JSON.stringify(job) });
    return route.fallback();
  });
  await page.route(`**/api/v1/jobs/${job.id}`, (route) => json(route, { job, logs: [] }));

  await signIn(page);
  const win = await openApp(page, "Protection", "guard");
  await expect(win.getByText("1 incident in force")).toBeVisible();
  await expect(win.getByText("Cloud runs are paused")).toBeVisible();
  await expect(win.getByText("Missing or changed")).toBeVisible();
  await expectAccessible(page);

  // The incident: reason, evidence (the first ten, then all), the holds and the failed step.
  await win.getByRole("button", { name: "Open incidents" }).click();
  const card = win.locator("[data-incident=g-42]");
  await expect(card.getByText("Too many files renamed or rewritten")).toBeVisible();
  await expect(card.getByText("Evidence: 14 files")).toBeVisible();
  await expect(card.getByText("Reports/report-13.docx")).toBeHidden();
  await card.getByRole("button", { name: "Show all 14 files" }).click();
  await expect(card.getByText("Reports/report-13.docx")).toBeVisible();
  await expect(card.getByText("cloud: no running job")).toBeVisible();
  await expect(card.getByText("tank/nas@ananas-guard-g-42")).toBeVisible();
  await expectAccessible(page);

  // The release repeats the blocked account; holds are kept unless asked.
  await card.getByRole("button", { name: "Release", exact: true }).click();
  const dialog = page.getByRole("dialog", { name: "Release the incident" });
  const go = dialog.getByRole("button", { name: "Release", exact: true });
  await expect(go).toBeDisabled();
  await dialog.getByLabel("Type mario to confirm").fill("mari");
  await expect(go).toBeDisabled();
  await dialog.getByLabel("Type mario to confirm").fill("mario");
  await expectAccessible(page);
  await go.click();
  await toast(page, "Incident released");
  expect(sent["/guard/incidents/g-42/release"]).toEqual({ confirm_account: "mario", enable_account: true, release_holds: false });
  await expect(card.getByText(/^Released /)).toBeVisible();
  await expect(card.getByRole("button", { name: "Release holds" })).toBeVisible();

  // The restore from the hold taken before the first change.
  await card.getByRole("button", { name: "Restore from here" }).click();
  await expect(win.getByText("Changed in Docs")).toBeVisible();
  await expect(win.getByText("Now Reports/report-1.docx.crypt")).toBeVisible();
  await expect(win.getByText("Added files are not removed")).toBeVisible();
  await expect(win.getByRole("checkbox", { name: "README-DECRYPT.txt" })).toHaveCount(0);
  await win.getByRole("checkbox", { name: "Select everything that can be restored" }).click();
  await expect(win.getByText("3 selected")).toBeVisible();
  await win.getByRole("checkbox", { name: "Old" }).click();
  await expectAccessible(page);
  await win.getByRole("button", { name: "Restore", exact: true }).last().click();
  const confirm = page.getByRole("dialog", { name: "Restore 2 items?" });
  await confirm.getByRole("button", { name: "Restore" }).click();
  await expect(page.getByRole("dialog", { name: "Guided restore" })).toBeVisible();
  expect(sent["/guard/restore"]).toEqual({ snapshot: "tank/nas@daily-2026-11-24", paths: ["Reports/report-0.docx", "Reports/report-1.docx"] });
  await page.keyboard.press("Escape");

  // Lock dates: only later days; the dataset name is typed.
  await win.getByRole("button", { name: "Lock dates", exact: true }).click();
  const row = win.locator("[data-dataset='tank/nas']");
  await expect(row).toContainText("Until");
  await expect(win.locator("[data-dataset=tank]")).toHaveCount(0);
  await row.getByRole("button", { name: "Extend" }).click();
  const lock = page.getByRole("dialog", { name: "Extend the lock of tank/nas" });
  const date = lock.getByLabel("Locked until");
  await expect(date).toHaveAttribute("min", "2030-01-02");
  await date.fill("2029-06-01");
  await expect(lock.getByText("Choose a later day, at most 100 years ahead.")).toBeVisible();
  await date.fill("2031-01-01");
  await lock.getByLabel("Type tank/nas to confirm").fill("tank/nas");
  await expectAccessible(page);
  await lock.getByRole("button", { name: "Lock" }).click();
  await toast(page, /^tank\/nas is locked until/);
  expect(sent["/guard/locks"]).toEqual({ dataset: "tank/nas", until: "2031-01-01T23:59:59Z" });

  // Write-once: a Time Machine share cannot be write-once as a whole; a folder of Docs for 7 days.
  await win.getByRole("button", { name: "Write-once", exact: true }).click();
  await win.getByRole("button", { name: "Add write-once" }).click();
  const add = page.getByRole("dialog", { name: "Make a share or folder write-once" });
  await add.getByRole("combobox", { name: "Share" }).click();
  await page.getByRole("option", { name: "Mac" }).click();
  await add.getByRole("button", { name: "Add write-once" }).click();
  await expect(add.getByText(/A Time Machine share cannot be write-once as a whole/)).toBeVisible();
  await add.getByRole("combobox", { name: "Share" }).click();
  await page.getByRole("option", { name: "Docs" }).click();
  await add.getByLabel("Folder").fill("/Contracts/2026/");
  await add.getByLabel("Grace period").fill("7");
  await add.getByRole("combobox", { name: "Unit" }).click();
  await page.getByRole("option", { name: "days" }).click();
  await expectAccessible(page);
  await add.getByRole("button", { name: "Add write-once" }).click();
  await confirmIfAsked(page);
  await toast(page, "Rules saved and applied");
  expect((sent["/guard/rules"] as { worm: unknown[] }).worm).toEqual([{ share: "Docs", folder: "Contracts/2026", grace_seconds: 604800 }]);
  await expect(win.locator("[data-worm='Docs/Contracts/2026']")).toContainText("7 days");
  await expectAccessible(page);
});
