// SPDX-License-Identifier: AGPL-3.0-only

import { expect, test, type Page } from "@playwright/test";

import { expectAccessible, freshCode, PASSWORD, signIn, USER } from "./helpers";

// the device credentials of the sign-in. The phone approval runs against the real backend: the
// enrolment, the WebCrypto key in IndexedDB, the QR code, the phone page in a second tab of the same browser (same
// origin, so the same key) and the sign-in with the approval. Passkeys need the interface name and a
// trusted certificate, which the development server cannot give the browser: their screens run with the browser
// ceremony and the passkey endpoints simulated, and the real ceremony is tested by hand. Runs after app.spec.ts, which
// made the administrator with a second factor.
test.describe.configure({ mode: "serial" });

// A name for the development server, so that the sign-in page offers a passkey (it never does on an address).
const server = new URL(process.env.ANANAS_E2E_URL ?? "https://127.0.0.1:8443");
const NAME = "nas.test";
test.use({ launchOptions: { args: [`--host-resolver-rules=MAP ${NAME} ${server.hostname}`] } });

const b64u = (s: string) => Buffer.from(s).toString("base64url");

async function openAccount(page: Page) {
  await page.getByRole("button", { name: "User menu" }).click();
  await page.getByRole("menuitem", { name: "Account…" }).click();
  return page.getByRole("dialog", { name: "Account" });
}

async function signOut(page: Page) {
  await page.getByRole("button", { name: "User menu" }).click();
  await page.getByRole("menuitem", { name: "Sign out" }).click();
  await expect(page.getByRole("heading", { name: "Sign in to anaNAS" })).toBeVisible();
}

/** On the sign-in page: the password typed, then the QR code; returns the address the phone opens. */
async function askPhone(page: Page) {
  await page.getByLabel("User name").fill(USER);
  await page.getByLabel("Password", { exact: true }).fill(PASSWORD);
  await page.getByRole("button", { name: "Approve from my phone" }).click();
  await expect(page.getByRole("img", { name: "QR code to approve this sign-in from your phone" })).toBeVisible();
  const url = await page.getByRole("link", { name: /\/approve\// }).innerText();
  expect(url).toMatch(/^https:\/\/[^/]+\/approve\/[\w-]+$/);
  return url;
}

test("phone: enrol this browser, approve a sign-in from the QR code, deny another, remove it", async ({ page, context }) => {
  test.setTimeout(240_000); // codes from their own 30-second steps
  await signIn(page);
  let account = await openAccount(page);
  const phones = account.getByRole("region", { name: "Phones for sign-in approval" });
  await phones.getByRole("button", { name: "Enrol this browser" }).click();
  await expect(phones.getByText(/^Do this on the phone, at https:\/\//)).toBeVisible();
  await phones.getByLabel("Name of the phone").fill("Test phone");
  await expectAccessible(page, "[role=dialog]");
  await phones.getByLabel("Verification code").fill(await freshCode()); // the sixth digit sends it
  await expect(page.getByText("This browser can now approve sign-ins", { exact: true })).toBeVisible();
  const row = phones.getByRole("list", { name: "Phones for sign-in approval" }).getByRole("listitem");
  await expect(row).toHaveCount(1);
  await expect(row.getByText("This browser")).toBeVisible();
  await account.getByRole("button", { name: "Close" }).click();
  await signOut(page);

  // The QR code; the phone page shows who asks; Approve lets the waiting page in without a code.
  const url = await askPhone(page);
  await expectAccessible(page);
  const phone = await context.newPage();
  await phone.goto(url);
  await expect(phone.getByRole("heading", { name: "Approve a sign-in" })).toBeVisible();
  await expect(phone.getByText("Test phone, for admin")).toBeVisible();
  await expect(phone.getByText(/^\d+\.\d+\.\d+\.\d+$/)).toBeVisible(); // the address of the browser that asks
  await expectAccessible(phone);
  await phone.getByRole("button", { name: "Approve" }).click();
  await expect(phone.getByText("Sign-in approved")).toBeVisible();
  await expect(page.locator("[data-app=overview]")).toBeVisible();

  // The sign-in spent the approval: the request is gone and cannot be answered again.
  await phone.reload();
  await expect(phone.getByText("This request has expired")).toBeVisible();

  // Deny: the waiting page says so and offers a new code.
  await signOut(page);
  const second = await askPhone(page);
  await phone.goto(second);
  await phone.getByRole("button", { name: "Deny" }).click();
  await expect(phone.getByText("Sign-in refused")).toBeVisible();
  await expect(page.getByText("The phone refused this sign-in.")).toBeVisible();
  await expect(page.getByRole("button", { name: "Show a new code" })).toBeVisible();
  await expect(page.getByRole("button", { name: "Sign in" })).toBeDisabled();

  // Removing the phone deletes its key here too: the phone page then explains how to enrol.
  await signIn(page);
  account = await openAccount(page);
  await phones.getByRole("button", { name: "Remove Test phone" }).click();
  await page.getByRole("dialog", { name: "Remove Test phone?" }).getByRole("button", { name: "Remove" }).click();
  await expect(page.getByText("Test phone removed", { exact: true })).toBeVisible();
  await expect(phones.getByRole("listitem")).toHaveCount(0);
  await phone.goto(url.replace(/[^/]+$/, "unknown-id"));
  await expect(phone.getByText("This request has expired")).toBeVisible();
  await phone.close();
});

test("passkeys: without the interface name the account panel says where to set it", async ({ page }) => {
  await signIn(page);
  const account = await openAccount(page);
  const passkeys = account.getByRole("region", { name: "Passkeys" });
  await expect(passkeys.getByText("Passkeys need the interface name")).toBeVisible();
  await expect(passkeys.getByRole("button", { name: "Add a passkey" })).toHaveCount(0);
  await expectAccessible(page, "[role=dialog]");
  await passkeys.getByRole("button", { name: "Open System → Certificate" }).click();
  await expect(account).toHaveCount(0);
  await expect(page.locator("[data-app=system]").getByRole("heading", { name: "Certificate", exact: true })).toBeVisible();
});

test("passkeys: add one after a fresh confirmation, remove it, and sign in with one (ceremony simulated)", async ({ page }) => {
  test.setTimeout(150_000);
  // The browser's authenticator: what it was asked is kept, and it answers with fixed bytes.
  await page.addInitScript(() => {
    const enc = (s: string) => new TextEncoder().encode(s).buffer;
    const w = window as unknown as Record<string, unknown>;
    Object.defineProperty(navigator.credentials, "create", {
      value: async (o: CredentialCreationOptions) => {
        const p = o.publicKey!;
        w.created = { rp: p.rp.id, user: p.user.name, algs: p.pubKeyCredParams.map((x) => x.alg), resident: p.authenticatorSelection?.residentKey, uv: p.authenticatorSelection?.userVerification, exclude: p.excludeCredentials?.length };
        return { rawId: enc("cred-1"), response: { clientDataJSON: enc("client-data"), attestationObject: enc("attestation") } };
      },
    });
    Object.defineProperty(navigator.credentials, "get", {
      value: async (o: CredentialRequestOptions) => {
        w.got = { rpId: o.publicKey!.rpId, uv: o.publicKey!.userVerification, allow: o.publicKey!.allowCredentials?.length };
        return { rawId: enc("cred-1"), response: { clientDataJSON: enc("client-get"), authenticatorData: enc("auth-data"), signature: enc("sig"), userHandle: enc("handle") } };
      },
    });
  });

  // The passkey endpoints, faked: the list says the interface name is this page's host; the first options request
  // wants a fresh confirmation, which the real /auth/confirm gives.
  const list: Record<string, unknown>[] = [];
  let registered: unknown;
  let confirmations = 0;
  await page.route("**/api/v1/me/passkeys**", async (route) => {
    const req = route.request();
    const path = new URL(req.url()).pathname.replace("/api/v1", "");
    const json = (status: number, body?: unknown) => route.fulfill({ status, contentType: "application/json", body: body === undefined ? "" : JSON.stringify(body) });
    if (path === "/me/passkeys" && req.method() === "GET") return json(200, { passkeys: list, rp_id: new URL(req.url()).hostname });
    if (path === "/me/passkeys/options") {
      if (confirmations++ === 0) return json(403, { error: { code: "confirmation_required", message: "" } });
      return json(200, {
        challenge: b64u("challenge-1"),
        rp: { id: new URL(req.url()).hostname, name: "anaNAS" },
        user: { id: b64u("user-handle"), name: USER, display_name: USER },
        algorithms: [-7, -8, -257],
        exclude: [b64u("old")],
        timeout_ms: 300000,
        resident_key: "required",
        user_verification: "required",
        attestation: "none",
      });
    }
    if (path === "/me/passkeys" && req.method() === "POST") {
      registered = req.postDataJSON();
      list.push({ id: 1, name: (registered as { name: string }).name, algorithm: -7, created_at: new Date().toISOString(), last_used_at: null });
      return json(201, list[0]);
    }
    if (path === "/me/passkeys/1" && req.method() === "DELETE") {
      list.length = 0;
      return json(204);
    }
    return json(404, { error: { code: "not_found", message: "" } });
  });

  await signIn(page);
  const account = await openAccount(page);
  const passkeys = account.getByRole("region", { name: "Passkeys" });
  await passkeys.getByRole("button", { name: "Add a passkey" }).click();
  const confirm = page.getByRole("dialog", { name: "Confirm it is you" });
  await confirm.getByLabel("Code", { exact: true }).fill(await freshCode());
  await expect(confirm).toHaveCount(0);
  await passkeys.getByLabel("Name of the passkey").fill("Laptop");
  await expectAccessible(page, "[role=dialog]");
  await passkeys.getByRole("button", { name: "Create the passkey" }).click();
  await expect(page.getByText("Passkey added", { exact: true })).toBeVisible();
  expect(await page.evaluate(() => (window as unknown as { created: unknown }).created)).toEqual({ rp: server.hostname, user: USER, algs: [-7, -8, -257], resident: "required", uv: "required", exclude: 1 });
  expect(registered).toEqual({ name: "Laptop", client_data_json: b64u("client-data"), attestation_object: b64u("attestation") });
  const row = passkeys.getByRole("list", { name: "Passkeys" }).getByRole("listitem");
  await expect(row).toHaveCount(1);
  await expect(row.getByText("ES256")).toBeVisible();

  await passkeys.getByRole("button", { name: "Remove Laptop" }).click();
  await page.getByRole("dialog", { name: "Remove Laptop?" }).getByRole("button", { name: "Remove" }).click();
  await expect(page.getByText("Laptop removed", { exact: true })).toBeVisible();
  await expect(row).toHaveCount(0);
  await account.getByRole("button", { name: "Close" }).click();
  await signOut(page);

  // Sign-in: the button appears only on a name (nas.test, mapped to the server), and sends the assertion; the fake refuses it.
  let assertion: unknown;
  await page.route("**/api/v1/auth/passkey/options", (r) =>
    r.fulfill({ json: { challenge: b64u("challenge-2"), rp_id: NAME, timeout_ms: 300000, user_verification: "required" } }),
  );
  await page.route("**/api/v1/auth/passkey/login", (r) => {
    assertion = r.request().postDataJSON();
    return r.fulfill({ status: 401, json: { error: { code: "invalid_credentials", message: "" } } });
  });
  await expect(page.getByRole("button", { name: "Sign in with a passkey" })).toHaveCount(0); // the page is on an address
  await page.goto(`https://${NAME}:${server.port || 443}/`);
  await page.getByRole("button", { name: "Sign in with a passkey" }).click();
  await expect(page.getByText("Wrong user name, password or code.")).toBeVisible();
  expect(await page.evaluate(() => (window as unknown as { got: unknown }).got)).toEqual({ rpId: NAME, uv: "required", allow: 0 });
  expect(assertion).toEqual({
    credential_id: b64u("cred-1"),
    client_data_json: b64u("client-get"),
    authenticator_data: b64u("auth-data"),
    signature: b64u("sig"),
    user_handle: b64u("handle"),
  });
  await expectAccessible(page);
});
