// SPDX-License-Identifier: AGPL-3.0-only

// The seven themes (DESIGN "UI design",): every token pair that carries text reaches AA contrast, the accent
// stands out from a panel by 3:1, and the kit and the shell pass the accessibility checks in each theme.
import { expect, test, type Page } from "@playwright/test";

import { expectAccessible, signIn } from "./helpers";

const themes = [
  ["ana-dark", "anaNAS Dark"],
  ["ana-light", "anaNAS Light"],
  ["sol-dark", "Solarized Dark"],
  ["sol-light", "Solarized Light"],
  ["dracula", "Dracula"],
  ["nord", "Nord"],
  ["gruvbox", "Gruvbox"],
] as const;

/** Text tokens and the backgrounds they are drawn on, with the ratio each pair must reach. */
const pairs: [string, string, number][] = [
  ["fg", "bg", 4.5],
  ["fg", "surface", 4.5],
  ["fg", "selected", 4.5],
  ["muted", "bg", 4.5],
  ["muted", "surface", 4.5],
  ["accent-text", "surface", 4.5],
  ["accent-text", "selected", 4.5],
  ["accent-fg", "accent", 4.5],
  ["ok-text", "surface", 4.5],
  ["warn-text", "surface", 4.5],
  ["crit-text", "surface", 4.5],
  ["info-text", "surface", 4.5],
  ["idle-text", "surface", 4.5],
  ["accent", "surface", 3],
  ["accent", "bg", 3],
];

/** Contrast ratios of the pairs, measured as the browser draws the tokens (oklch and color-mix resolved by a canvas). */
function ratios(page: Page) {
  return page.evaluate((list) => {
    const canvas = document.createElement("canvas");
    canvas.width = canvas.height = 1;
    const ctx = canvas.getContext("2d", { willReadFrequently: true })!;
    const probe = document.createElement("span");
    document.body.append(probe);
    const rgb = (token: string, under?: [number, number, number]) => {
      probe.style.color = `var(--${token})`;
      ctx.clearRect(0, 0, 1, 1);
      if (under) {
        ctx.fillStyle = `rgb(${under.join(",")})`;
        ctx.fillRect(0, 0, 1, 1);
      }
      ctx.fillStyle = getComputedStyle(probe).color;
      ctx.fillRect(0, 0, 1, 1);
      const [r, g, b] = ctx.getImageData(0, 0, 1, 1).data;
      return [r!, g!, b!] as [number, number, number];
    };
    const lum = (c: [number, number, number]) => {
      const [r, g, b] = c.map((v) => {
        const s = v / 255;
        return s <= 0.03928 ? s / 12.92 : ((s + 0.055) / 1.055) ** 2.4;
      });
      return 0.2126 * r! + 0.7152 * g! + 0.0722 * b!;
    };
    const out = list.map(([text, back, min]) => {
      const b = rgb(back, rgb("bg"));
      const t = rgb(text, b);
      const [hi, lo] = [lum(t), lum(b)].sort((x, y) => y - x);
      return { pair: `${text} on ${back}`, ratio: Math.round(((hi! + 0.05) / (lo! + 0.05)) * 100) / 100, min };
    });
    probe.remove();
    return out;
  }, pairs);
}

test.describe.configure({ mode: "serial" });

for (const [id, name] of themes) {
  test(`theme ${name}: token contrast and the kit`, async ({ page }) => {
    await page.addInitScript((theme) => localStorage.setItem("ananas.theme", theme), id);
    await page.goto("/ui-kit");
    await expect(page.locator("html")).toHaveAttribute("data-palette", id);
    const low = (await ratios(page)).filter((r) => r.ratio < r.min);
    expect(low, `pairs under their ratio in ${name}`).toEqual([]);
    await expectAccessible(page);
  });
}

test("the shell in each theme, chosen from the picker", async ({ page }) => {
  await signIn(page);
  for (const [id, name] of themes) {
    await page.getByRole("button", { name: "Theme", exact: true }).click();
    await page.getByRole("menuitem", { name }).click();
    await expect(page.locator("html")).toHaveAttribute("data-palette", id);
    await expectAccessible(page);
  }
  // Back to the default for the files that follow.
  await page.getByRole("button", { name: "Theme", exact: true }).click();
  await page.getByRole("menuitem", { name: "Follow the device" }).click();
  await expect(page.locator("html")).toHaveAttribute("data-palette", "ana-light");
});
