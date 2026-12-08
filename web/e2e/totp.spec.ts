// SPDX-License-Identifier: AGPL-3.0-only

import { expect, test } from "@playwright/test";

import { expectAccessible, freshCode, PASSWORD, replaceSecret, SETUP_TOKEN, signIn, USER } from "./helpers";

// The optional second factor. Runs after app.spec.ts, which made the administrator with one.
test.describe.configure({ mode: "serial" });

const notice = "This administrator account has no second factor";

test("first run: the second factor is recommended and can be skipped", async ({ page }) => {
  // The first run happens once per backend and app.spec.ts has done it: here the three setup calls are answered
  // by the test, to see what the interface sends when the user skips.
  let confirmed: unknown;
  await page.route("**/api/v1/setup/status", (r) => r.fulfill({ json: { setup_needed: true } }));
  await page.route("**/api/v1/setup/start", (r) =>
    r.fulfill({ json: { totp_secret: "JBSWY3DPEHPK3PXP", totp_uri: "otpauth://totp/anaNAS:admin?secret=JBSWY3DPEHPK3PXP&issuer=anaNAS" } }),
  );
  await page.route("**/api/v1/setup/confirm", (r) => {
    confirmed = r.request().postDataJSON();
    return r.fulfill({ json: { username: USER, recovery_codes: [] } });
  });

  await page.goto("/");
  await page.getByLabel("Setup token").fill(SETUP_TOKEN);
  await page.getByLabel("User name").fill(USER);
  await page.getByLabel("Password", { exact: true }).fill(PASSWORD);
  await page.getByLabel("Repeat the password").fill(PASSWORD);
  await page.getByRole("button", { name: "Next" }).click();

  await expect(page.getByRole("img", { name: "QR code for the authenticator app" })).toBeVisible();
  await expect(page.getByText("Strongly recommended")).toBeVisible();
  await expectAccessible(page);
  await page.getByRole("button", { name: "Continue without a second factor" }).click();

  // No recovery codes to show: straight to the sign-in, which does not insist on a code.
  await expect(page.getByRole("heading", { name: "Sign in to anaNAS" })).toBeVisible();
  expect(confirmed).toEqual({ setup_token: SETUP_TOKEN, without_totp: true });
  await expect(page.getByText("Leave it empty if your account has no second factor.")).toBeVisible();
});

test("account: turn the second factor off and on again", async ({ page }) => {
  test.setTimeout(240_000); // three codes, each from its own 30-second step
  await signIn(page);
  await expect(page.getByText(notice)).toHaveCount(0);

  await page.getByRole("button", { name: "User menu" }).click();
  await page.getByRole("menuitem", { name: "Account…" }).click();
  const account = page.getByRole("dialog", { name: "Account" });
  await expect(account.getByText("On", { exact: true })).toBeVisible();
  await expectAccessible(page);

  // Off: needs the password and a current code. A wrong password is refused.
  await account.getByRole("button", { name: "Turn off the second factor" }).click();
  await account.getByLabel("Password", { exact: true }).fill("not the password");
  await account.getByLabel("Verification code").fill("000000");
  await account.getByRole("button", { name: "Turn off the second factor" }).click();
  await expect(account.getByText("Wrong user name, password or code.")).toBeVisible();
  await account.getByLabel("Password", { exact: true }).fill(PASSWORD);
  await account.getByLabel("Verification code").fill(await freshCode());
  await account.getByRole("button", { name: "Turn off the second factor" }).click();
  await expect(account.getByText("Off", { exact: true })).toBeVisible();
  await account.getByRole("button", { name: "Close" }).click();

  // The warning stays in the workspace for an administrator, also after signing in again without a code.
  await expect(page.getByText(notice)).toBeVisible();
  await page.getByRole("button", { name: "User menu" }).click();
  await page.getByRole("menuitem", { name: "Sign out" }).click();
  await page.getByLabel("User name").fill(USER);
  await page.getByLabel("Password", { exact: true }).fill(PASSWORD);
  await page.getByRole("button", { name: "Sign in" }).click();
  await expect(page.locator("[data-app=overview]")).toBeVisible();
  await expect(page.getByText(notice)).toBeVisible();
  await expectAccessible(page);

  // On again, from the warning: a new secret, a code, and new recovery codes that must be acknowledged.
  await page.getByRole("button", { name: "Turn it on" }).click();
  await account.getByRole("button", { name: "Turn on the second factor" }).click();
  await expect(account.getByRole("img", { name: "QR code for the authenticator app" })).toBeVisible();
  const secret = (await account.locator("code").first().innerText()).trim();
  expect(secret).toMatch(/^[A-Z2-7]{16,}$/);
  replaceSecret(secret);
  await expectAccessible(page);
  await account.getByLabel("Verification code").fill(await freshCode());
  await expect(account.getByRole("list", { name: "Recovery codes" }).getByRole("listitem")).toHaveCount(10);
  const done = account.getByRole("button", { name: "Done" });
  await expect(done).toBeDisabled();
  await account.getByLabel("I have saved the recovery codes").check();
  await done.click();
  await expect(account.getByText("On", { exact: true })).toBeVisible();
  await expect(page.getByText(notice)).toHaveCount(0);

  // The next sign-in needs a code of the new secret.
  await account.getByRole("button", { name: "Close" }).click();
  await page.getByRole("button", { name: "User menu" }).click();
  await page.getByRole("menuitem", { name: "Sign out" }).click();
  await signIn(page);
});
