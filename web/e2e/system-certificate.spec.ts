// SPDX-License-Identifier: AGPL-3.0-only

import { expect, test, type Route } from "@playwright/test";

import { expectAccessible, freshCode, openApp, signIn } from "./helpers";

// System → Certificate. The development server serves the httptest certificate and issues nothing,
// so the backend side is a small stateful fake of /api/v1/network/certificate* in the browser (the backend itself is
// proven by server/internal/api and server/internal/certs). Runs after app.spec.ts, which made the administrator.
test.describe.configure({ mode: "serial" });

const day = 86_400_000;

class FakeCert {
  puts: Record<string, unknown>[] = [];
  renews = 0;
  /** PUTs still to refuse with confirmation_required. */
  refuseFresh = 0;
  /** Seconds left on the ACME issuance: the next reads report it as running, then as failed. */
  issuingReads = 0;
  cert: Record<string, unknown> = {
    mode: "self_signed",
    name: "",
    has_token: false,
    names: ["localhost", "ananas-ui", "192.168.10.221"],
    issuer: "anaNAS interface CA 124d7c",
    not_before: new Date(Date.now() - 10 * day).toISOString(),
    not_after: new Date(Date.now() + 387 * day).toISOString(),
    fingerprint_sha256: "a1".repeat(32),
    ca_available: true,
    acme_state: { issuing: false },
  };

  async route(route: Route) {
    const req = route.request();
    const path = new URL(req.url()).pathname.replace("/api/v1", "");
    const json = (status: number, body: unknown) => route.fulfill({ status, contentType: "application/json", body: JSON.stringify(body) });
    if (path === "/network/certificate" && req.method() === "GET") {
      if (this.issuingReads > 0 && --this.issuingReads === 0) this.cert.acme_state = { issuing: false, error: "the TXT record was not visible within 2 minutes", at: new Date().toISOString() };
      return json(200, this.cert);
    }
    if (path === "/network/certificate" && req.method() === "PUT") {
      // the backend wants a fresh confirmation when the last one is too old.
      if (this.refuseFresh > 0) {
        this.refuseFresh--;
        return json(403, { error: { code: "confirmation_required", message: "confirmation_required" } });
      }
      const body = req.postDataJSON() as Record<string, unknown>;
      this.puts.push(body);
      this.cert = { ...this.cert, mode: body.mode, name: body.name, ...(body.acme ? { acme: body.acme } : {}), has_token: this.cert.has_token || !!body.token };
      if (body.mode === "acme") {
        this.cert.acme_state = { issuing: true };
        this.issuingReads = 2;
        return json(202, this.cert);
      }
      this.cert.names = [body.name, "localhost", "ananas-ui", "192.168.10.221"];
      return json(200, this.cert);
    }
    if (path === "/network/certificate/renew") {
      this.renews++;
      return json(200, this.cert);
    }
    return json(404, { error: { code: "not_found", message: "not_found" } });
  }
}

test("certificate: the name, the certificate in use, the CA and its install steps", async ({ page }) => {
  const fake = new FakeCert();
  await page.route("**/api/v1/network/certificate**", (r) => fake.route(r));
  await signIn(page);
  const win = await openApp(page, "System", "system");
  await win.getByRole("navigation", { name: "System sections" }).getByRole("button", { name: "Certificate", exact: true }).click();

  await expect(win.getByText("Not set: reached by address only")).toBeVisible();
  await expect(win.getByText("anaNAS interface CA 124d7c")).toBeVisible();
  await expect(win.getByRole("list", { name: "Names and addresses" }).getByRole("listitem")).toHaveCount(3);
  await expect(win.getByText(/^(a1:){31}a1$/)).toBeVisible();
  await expect(win.getByText(/\d+ days left/)).toBeVisible();
  const ca = win.getByRole("link", { name: "Download the CA" });
  await expect(ca).toHaveAttribute("href", "/api/v1/network/certificate/ca");
  await expect(win.getByText("Certificate Trust Settings", { exact: false })).toBeVisible();
  await expectAccessible(page);

  // Renew issues the self-signed one again at once.
  await win.getByRole("button", { name: "Renew now" }).click();
  await expect(page.getByText("Certificate renewed", { exact: true })).toBeVisible();
  expect(fake.renews).toBe(1);

  // A name: refused for localhost, accepted for a DNS name; the new CA is announced.
  await win.getByRole("button", { name: "Change" }).click();
  const dialog = page.getByRole("dialog", { name: "Change" });
  // Guided or advanced, whichever an earlier spec left: every field used here is basic, so both draw it.
  await dialog.getByLabel("Interface name", { exact: true }).fill("localhost");
  await dialog.getByRole("button", { name: "Save" }).click();
  await expect(dialog.getByText("localhost and addresses cannot be the interface name.")).toBeVisible();
  await dialog.getByLabel("Interface name", { exact: true }).fill("nas.home.arpa");
  await expectAccessible(page, "[role=dialog]");
  await dialog.getByRole("button", { name: "Save" }).click();
  await expect(dialog).toHaveCount(0);
  expect(fake.puts.at(-1)).toEqual({ mode: "self_signed", name: "nas.home.arpa" });
  await expect(win.getByText("nas.home.arpa", { exact: true }).first()).toBeVisible();
  await expect(win.getByText("The CA can vouch only for nas.home.arpa", { exact: false })).toBeVisible();
});

test("certificate: ACME DNS-01 with a provider, the terms, the issuance and its failure", async ({ page }) => {
  const fake = new FakeCert();
  fake.cert.name = "nas.home.arpa";
  await page.route("**/api/v1/network/certificate**", (r) => fake.route(r));
  await signIn(page);
  const win = await openApp(page, "System", "system");
  await win.getByRole("navigation", { name: "System sections" }).getByRole("button", { name: "Certificate", exact: true }).click();
  await win.getByRole("button", { name: "Change" }).click();
  const dialog = page.getByRole("dialog", { name: "Change" });
  await expect(dialog.getByText("A new name makes a new anaNAS CA", { exact: false })).toBeVisible();

  // ACME: a public name, the provider's own fields, a token and the terms.
  await dialog.getByRole("combobox", { name: "Certificate" }).click();
  await page.getByRole("option", { name: "ACME (Let's Encrypt)" }).click();
  await dialog.getByRole("combobox", { name: "DNS provider" }).click();
  await page.getByRole("option", { name: "Cloudflare" }).click();
  await dialog.getByLabel("Interface name", { exact: true }).fill("nas");
  await dialog.getByRole("button", { name: "Save" }).click();
  await expect(dialog.getByText("ACME needs a public name, with a dot", { exact: false })).toBeVisible();
  await expect(dialog.getByText("Accept the terms to use ACME.")).toBeVisible();
  await dialog.getByLabel("Interface name", { exact: true }).fill("nas.example.com");
  await dialog.getByLabel("Zone id", { exact: true }).fill("0123abcd");
  await dialog.getByLabel("Token", { exact: true }).fill("cf-token-value");
  await dialog.getByLabel("Contact e-mail", { exact: true }).fill("admin@example.com");
  await dialog.getByRole("switch", { name: "I accept the terms of the CA" }).click();
  await expectAccessible(page, "[role=dialog]");
  await dialog.getByRole("button", { name: "Save" }).click();
  await expect(dialog).toHaveCount(0);
  expect(fake.puts.at(-1)).toEqual({
    mode: "acme",
    name: "nas.example.com",
    acme: { provider: "cloudflare", directory: "https://acme-v02.api.letsencrypt.org/directory", email: "admin@example.com", zone_id: "0123abcd" },
    token: "cf-token-value",
    accept_terms: true,
  });

  // Issuing in the background, then the failure with the CA's reason; Renew waits while it runs.
  await expect(win.getByText("The ACME certificate is being issued.", { exact: false })).toBeVisible();
  await expect(win.getByText("The last ACME attempt failed", { exact: false })).toBeVisible({ timeout: 15_000 });
  await expect(win.getByText("the TXT record was not visible within 2 minutes")).toBeVisible();
  await expectAccessible(page);

  // The stored token is never shown: the field stays empty and empty keeps it.
  await win.getByRole("button", { name: "Change" }).click();
  await expect(dialog.getByText("A token is stored: leave it empty to keep it.")).toBeVisible();
  await expect(dialog.getByLabel("Token", { exact: true })).toHaveValue("");
  await dialog.getByRole("switch", { name: "I accept the terms of the CA" }).click();
  await dialog.getByRole("button", { name: "Save" }).click();
  await expect(dialog).toHaveCount(0);
  expect(fake.puts.at(-1)).not.toHaveProperty("token");

  // Another account (a new zone) cannot use the stored token: it must be typed again. The change
  // needs a fresh confirmation: the confirm dialog asks for the code, then the same change is sent again.
  await win.getByRole("button", { name: "Change" }).click();
  await dialog.getByLabel("Zone id", { exact: true }).fill("4567efab");
  await dialog.getByRole("switch", { name: "I accept the terms of the CA" }).click();
  await dialog.getByRole("button", { name: "Save" }).click();
  await expect(dialog.getByText("The stored token is only for the same provider and account: type it again.")).toBeVisible();
  await dialog.getByLabel("Zone id", { exact: true }).fill("0123abcd");
  await expect(dialog.getByText("The stored token is only for the same provider and account: type it again.")).toHaveCount(0);
  await dialog.getByLabel("Zone id", { exact: true }).fill("4567efab");
  await dialog.getByLabel("Token", { exact: true }).fill("cf-token-other");
  fake.refuseFresh = 1;
  const before = fake.puts.length;
  await dialog.getByRole("button", { name: "Save" }).click();
  const confirm = page.getByRole("dialog", { name: "Confirm it is you" });
  await expect(confirm).toBeVisible();
  await expectAccessible(page, "[role=dialog]");
  await confirm.getByLabel("Code").fill(await freshCode());
  // The change is sent again once the confirmation is accepted. Wait for that request itself: while the confirmation
  // is open the dialog under it is hidden from the accessibility tree, so its absence alone says nothing yet.
  await expect.poll(() => fake.puts.length).toBe(before + 1);
  await expect(dialog).toHaveCount(0);
  expect(fake.puts.at(-1)).toMatchObject({ acme: { provider: "cloudflare", zone_id: "4567efab" }, token: "cf-token-other" });
});
