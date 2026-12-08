// SPDX-License-Identifier: AGPL-3.0-only

import { createHmac } from "node:crypto";
import { readFileSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";

import AxeBuilder from "@axe-core/playwright";
import { expect, type Locator, type Page } from "@playwright/test";

export const SETUP_TOKEN = "test-setup-token"; // fixed by the development server
export const USER = "admin";
export const PASSWORD = "correct horse battery";

// The spec files run in order against one backend, each in its own module instance: the TOTP secret made by
// the first-run test and the last step used are kept in a file so that later files can sign in.
const stateFile = join(tmpdir(), "ananas-e2e-auth.json");

type State = { secret: string; usedStep: number };

function load(): State {
  return JSON.parse(readFileSync(stateFile, "utf8")) as State;
}

export function saveSecret(secret: string) {
  writeFileSync(stateFile, JSON.stringify({ secret, usedStep: 0 } satisfies State));
}

/** The administrator enrolled again: later codes come from the new secret, and still never reuse a step. */
export function replaceSecret(secret: string) {
  writeFileSync(stateFile, JSON.stringify({ ...load(), secret } satisfies State));
}

/** RFC 6238 code (SHA-1, 6 digits, 30 s) for a base32 secret. */
function totp(base32: string, step: number): string {
  const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567";
  let bits = "";
  for (const c of base32.replace(/=+$/, "")) bits += alphabet.indexOf(c).toString(2).padStart(5, "0");
  const key = Buffer.from(bits.match(/.{8}/g)!.map((b) => parseInt(b, 2)));
  const counter = Buffer.alloc(8);
  counter.writeBigUInt64BE(BigInt(step));
  const mac = createHmac("sha1", key).update(counter).digest();
  const offset = mac[mac.length - 1]! & 15;
  return String((mac.readUInt32BE(offset) & 0x7fffffff) % 1_000_000).padStart(6, "0");
}

/** A code the backend has not seen yet: it refuses a second use of the same 30-second step. */
export async function freshCode(): Promise<string> {
  const state = load();
  let step = Math.floor(Date.now() / 30_000);
  if (step <= state.usedStep) {
    await new Promise((r) => setTimeout(r, (state.usedStep + 1) * 30_000 - Date.now() + 500));
    step = Math.floor(Date.now() / 30_000);
  }
  writeFileSync(stateFile, JSON.stringify({ ...state, usedStep: step }));
  return totp(state.secret, step);
}

/** Axe on the whole page, or only inside `include` (a selector). */
export async function expectAccessible(page: Page, include?: string) {
  // Colours are measured as drawn: wait for opening animations (dialogs fade in) to end first.
  await page.waitForFunction(() => document.getAnimations().every((a) => a.playState !== "running" || a.effect?.getTiming().iterations === Infinity));
  const axe = new AxeBuilder({ page });
  const { violations } = await (include ? axe.include(include) : axe).analyze();
  expect(violations.map((v) => `${v.id}: ${v.nodes.map((n) => n.target).join(", ")}`)).toEqual([]);
}

/**
 * The setup assistant stays beside the workspace while steps remain: the specs of the apps sign in with it
 * folded away for the session (setup-assistant.spec.ts opens it). It must run before the page loads.
 */
export async function foldAssistant(page: Page) {
  await page.addInitScript(() => sessionStorage.setItem("ananas.assistant.folded", "1"));
}

export async function signIn(page: Page, opts: { assistant?: boolean } = {}) {
  if (!opts.assistant) await foldAssistant(page);
  await page.goto("/");
  await page.getByLabel("User name").fill(USER);
  await page.getByLabel("Password", { exact: true }).fill(PASSWORD);
  await page.getByLabel("Verification code").fill(await freshCode());
  // The tabs of earlier files come back from the preferences: bring Overview into view, as a first visit shows it.
  const overview = page.locator("[data-app=overview]");
  await expect(page.locator("[data-app]:visible")).toHaveCount(1);
  if (!(await overview.isVisible())) await page.getByRole("navigation", { name: "Apps", exact: true }).getByRole("button", { name: "Overview", exact: true }).click();
  await expect(overview).toBeVisible();
}

/** Opens an app from the navigation and returns its pane. */
export async function openApp(page: Page, name: string, id: string) {
  await page.getByRole("navigation", { name: "Apps", exact: true }).getByRole("button", { name, exact: true }).click();
  const pane = page.locator(`[data-app=${id}]`);
  await expect(pane).toBeVisible();
  return pane;
}

/** Closes the tab of an open app (the pane its title names). The open tabs are kept in the preferences of the user. */
export async function closeApp(page: Page, pane: Locator) {
  const title = (await pane.locator("h1").textContent())!; // a tab out of view is hidden, its title still says which
  await page.getByRole("navigation", { name: "Open apps" }).getByRole("button", { name: `Close ${title}`, exact: true }).click();
  await expect(pane).toHaveCount(0);
}
