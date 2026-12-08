// SPDX-License-Identifier: AGPL-3.0-only

import { expect, test, type Page } from "@playwright/test";

import { signIn } from "./helpers";

// Every app at the width of a phone, with what the earlier spec files left in it: nothing is wider than the page,
// nothing has to be scrolled sideways to be read, tables are drawn as cards.

const apps = ["overview", "storage", "snapshots", "files", "shares", "users", "backup", "cloudsync", "guard", "notifications", "logs", "system"];

/** What is wider than the page or scrolls sideways inside the app in view, as short descriptions. */
async function sideways(page: Page, app: string): Promise<string[]> {
  return page.evaluate((id) => {
    const pane = document.querySelector(`[data-app="${id}"]`);
    if (!pane) return [`no pane for ${id}`];
    const name = (el: Element) => `${el.tagName.toLowerCase()}.${[...el.classList].slice(0, 4).join(".")}`;
    const out = new Set<string>();
    if (document.documentElement.scrollWidth > document.documentElement.clientWidth) out.add("the page itself");
    for (const el of pane.querySelectorAll<HTMLElement>("*")) {
      if (!el.offsetParent && getComputedStyle(el).position !== "fixed") continue;
      // The row of section pills is the one thing that scrolls sideways on purpose.
      if (el.closest("nav")) continue;
      const style = getComputedStyle(el);
      if (/auto|scroll/.test(style.overflowX) && el.scrollWidth > el.clientWidth + 1) out.add(`scrolls sideways: ${name(el)}`);
      const box = el.getBoundingClientRect();
      if (box.width > 0 && (box.right > innerWidth + 1 || box.left < -1) && !el.closest(".sr-only")) out.add(`off the page: ${name(el)}`);
    }
    return [...out];
  }, app);
}

test("every app at 390 px: nothing wider than the page, no sideways scrolling", async ({ page }) => {
  test.setTimeout(240_000);
  await signIn(page);
  await page.setViewportSize({ width: 390, height: 844 });
  const found: string[] = [];
  for (const app of apps) {
    await page.evaluate((id) => (location.hash = `#/${id}`), app);
    const pane = page.locator(`[data-app="${app}"]`);
    await expect(pane).toBeVisible();
    await expect(pane.getByRole("heading", { level: 1 })).toBeVisible();
    const sections = pane.getByRole("navigation").first().getByRole("button");
    const count = (await pane.getByRole("navigation").count()) ? await sections.count() : 0;
    for (let i = 0; i < Math.max(count, 1); i++) {
      let label = "";
      if (count) {
        await sections.nth(i).click();
        label = ` / ${(await sections.nth(i).innerText()).trim()}`;
      }
      // Lists arrive from the backend: give the section the time to draw them.
      await expect(pane.locator("[aria-busy=true]")).toHaveCount(0);
      await page.waitForTimeout(500);
      for (const what of await sideways(page, app)) found.push(`${app}${label}: ${what}`);
    }
  }
  expect(found).toEqual([]);
});

test("a table is drawn as cards on a phone, each value with the name of its column", async ({ page }) => {
  await signIn(page);
  await page.setViewportSize({ width: 390, height: 844 });
  await page.evaluate(() => (location.hash = "#/users"));
  const pane = page.locator("[data-app=users]");
  const row = pane.getByRole("row").filter({ hasText: "admin" }).first();
  await expect(row).toBeVisible();
  const cell = row.getByRole("cell").nth(1);
  expect(await cell.evaluate((el) => getComputedStyle(el).display)).not.toBe("table-cell");
  expect(await cell.getAttribute("data-label")).toBeTruthy();
  await page.screenshot({ path: "e2e/results/phone-users.png" });

  // The kit shows the same in a narrow card, at any width of the page.
  await page.setViewportSize({ width: 1280, height: 800 });
  await page.goto("/ui-kit");
  const narrow = page.locator("section").filter({ has: page.getByRole("heading", { name: "Disks, where the table is narrow" }) }).last();
  await narrow.scrollIntoViewIfNeeded();
  expect(await narrow.getByRole("cell").first().evaluate((el) => getComputedStyle(el).display)).toBe("flex");
  await narrow.screenshot({ path: "e2e/results/kit-table-cards.png" });
});
