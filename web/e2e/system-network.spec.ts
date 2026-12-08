// SPDX-License-Identifier: AGPL-3.0-only

import { expect, test, type Page, type Route } from "@playwright/test";

import { expectAccessible, openApp, signIn, closeApp } from "./helpers";

// System → Network and the network limits of the Shares app. The development server simulates no `net`
// family, so the host side is a small stateful fake of /api/v1/network* in the browser (the backend flow itself is
// proven by server/internal/api/network_test.go). Runs after st-files.spec.ts (file order), which leaves the Docs share.
test.describe.configure({ mode: "serial" });

type Model = { name: string; exclusive: boolean; multichannel: boolean; bonds: { name: string; mode: string; ports: string[] }[]; networks: Record<string, unknown>[] };

const empty = (): Model => ({ name: "", exclusive: false, multichannel: false, bonds: [], networks: [] });
const link = (name: string, kind: string, extra: Record<string, unknown> = {}) => ({ name, kind, mac: "52:54:00:00:00:01", state: "up", mtu: 1500, addresses: [], spare: false, ...extra });

/** The host and the backend's network state; `revertMs` is how long the next change waits for its confirmation. */
class FakeHost {
  confirmed: Model | null = null;
  hostModel: Model = empty();
  candidate: { model: Model; revert_at: string; by: string } | null = null;
  uses: Record<string, string[]> = {};
  revertMs = 120_000;
  applied: Model[] = [];

  state() {
    if (this.candidate && Date.parse(this.candidate.revert_at) < Date.now()) this.candidate = null; // the host's timer
    return {
      host: {
        links: [
          link("vmbr0", "bridge", { addresses: ["192.168.10.200/24"] }),
          link("enp0s31f6", "port", { master: "vmbr0", reason: "port of bridge vmbr0" }),
          link("vmbr1", "bridge", { addresses: ["10.255.255.1/30"] }),
          link("eth1", "port", { spare: true }),
          link("eth2", "port", { spare: true }),
          link("eth4", "port", { spare: true, state: "down" }),
          link("eth3", "port", { reason: "attached to guest 105" }),
        ],
        management: ["vmbr0", "enp0s31f6"],
        agent_device: "vmbr1",
        model: this.candidate?.model ?? this.hostModel,
        pending: !!this.candidate,
        ...(this.candidate ? { revert_at: this.candidate.revert_at } : {}),
        dhcp_installed: true,
      },
      confirmed: this.confirmed,
      candidate: this.candidate,
      uses: this.uses,
    };
  }

  async route(route: Route) {
    const req = route.request();
    const path = new URL(req.url()).pathname.replace("/api/v1", "");
    const json = (status: number, body: unknown) => route.fulfill({ status, contentType: "application/json", body: JSON.stringify(body) });
    const fail = (status: number, code: string) => json(status, { error: { code, message: code } });
    this.state();
    if (path === "/network") return json(200, this.state());
    if (path === "/network/apply") {
      const { model } = req.postDataJSON() as { model: Model };
      this.applied.push(model);
      if (this.candidate) return fail(409, "busy");
      const used = Object.entries(this.uses).some(([id, l]) => l.length && !model.networks.some((n) => n.id === id && !n.dhcp));
      if (used) return fail(409, "in_use");
      this.candidate = { model, revert_at: new Date(Date.now() + this.revertMs).toISOString(), by: "admin" };
      return json(200, { changed: ["address"], pending: true, revert_at: this.candidate.revert_at, leases: {} });
    }
    if (path === "/network/confirm") {
      if (!this.candidate) return fail(409, "not_pending");
      this.confirmed = this.hostModel = this.candidate.model;
      this.candidate = null;
      return json(200, { confirmed: true, model: this.confirmed, shares_error: "" });
    }
    if (path === "/network/revert") {
      if (!this.candidate) return fail(409, "not_pending");
      this.candidate = null;
      return json(200, { reverted: true });
    }
    return fail(404, "not_found");
  }
}

async function toast(page: Page, title: string) {
  await expect(page.getByText(title, { exact: true }).first()).toBeVisible();
}

async function openNetwork(page: Page, fake: FakeHost) {
  await page.route("**/api/v1/network**", (r) => fake.route(r));
  await signIn(page);
  const win = await openApp(page, "System", "system");
  await win.getByRole("navigation", { name: "System sections" }).getByRole("button", { name: "Network", exact: true }).click();
  await expect(win.getByRole("heading", { name: "Host interfaces" })).toBeVisible();
  return win;
}

test("Network: interfaces, a NAS network applied and kept after a reload, a bond put back", async ({ page }) => {
  const fake = new FakeHost();
  let win = await openNetwork(page, fake);

  // Management devices and the agent channel are never spare; a port Proxmox uses says why.
  await expect(win.locator("[data-link=vmbr0]")).toContainText("Management");
  await expect(win.locator("[data-link=vmbr1]")).toContainText("Agent channel");
  await expect(win.locator("[data-link=eth1]")).toContainText("Spare");
  await expect(win.locator("[data-link=eth3]")).toContainText("Not spare: attached to guest 105");
  await expect(win.getByText("No NAS network yet")).toBeVisible();
  await expectAccessible(page);

  // Guided: where, then the address.
  await win.getByRole("button", { name: "Add network" }).first().click();
  const form = page.getByRole("dialog", { name: "Add a NAS network" });
  await form.getByRole("radio", { name: "Guided" }).click();
  await form.getByLabel("Network", { exact: true }).fill("lan2");
  await form.getByRole("combobox", { name: "Device" }).click();
  // Only bridges of Proxmox (shared) and spare ports: never the agent channel or a port in use.
  await expect(page.getByRole("option", { name: /vmbr1/ })).toHaveCount(0);
  await expect(page.getByRole("option", { name: /eth3/ })).toHaveCount(0);
  await page.getByRole("option", { name: "eth1 (spare port)" }).click();
  await form.getByRole("button", { name: "Next" }).click();
  await form.getByLabel("Address", { exact: true }).fill("192.168.50.10");
  await form.getByRole("button", { name: "Apply" }).click();
  await expect(form.getByText("Write an IPv4 address with its prefix, such as 192.168.20.10/24.")).toBeVisible();
  await form.getByLabel("Address", { exact: true }).fill("192.168.50.10/24");
  await expectAccessible(page);
  await form.getByRole("button", { name: "Apply" }).click();
  await toast(page, "Applied: confirm it");
  expect(fake.applied.at(-1)?.networks).toEqual([{ id: "lan2", device: "eth1", vlan: 0, dhcp: false, address: "192.168.50.10/24", gateway: "", mtu: 0, check_target: "" }]);

  // The candidate waits with its countdown, and is still there after a reload.
  const pending = win.getByRole("alert").filter({ hasText: "A network change waits for your confirmation" });
  await expect(pending.getByRole("timer")).toHaveText(/^[12]:\d\d$/);
  await page.reload();
  win = page.locator("[data-app=system]");
  if (!(await win.isVisible({ timeout: 5000 }).catch(() => false))) win = await openApp(page, "System", "system");
  await win.getByRole("navigation", { name: "System sections" }).getByRole("button", { name: "Network", exact: true }).click();
  await expect(win.getByRole("alert").filter({ hasText: "A network change waits" })).toBeVisible();
  await expect(win.locator("[data-net=lan2]")).toContainText("192.168.50.10/24");
  await expect(win.getByRole("button", { name: "Add network" })).toBeDisabled();
  await expectAccessible(page);
  await win.getByRole("button", { name: "Keep this setting" }).click();
  await toast(page, "Network setting kept");
  await expect(win.getByText("A network change waits")).toHaveCount(0);
  await expect(win.locator("[data-link=eth1]")).toContainText("Spare");

  // A bond needs two spare ports no network uses; LACP is marked experimental. Then it is put back.
  await win.getByRole("button", { name: "Add bond" }).click();
  const bond = page.getByRole("dialog", { name: "Bond spare ports" });
  await expect(bond.getByRole("switch", { name: "Port eth1" })).toHaveCount(0);
  await bond.getByRole("combobox", { name: "Mode" }).click();
  await page.getByRole("option", { name: "LACP 802.3ad" }).click();
  await bond.getByRole("switch", { name: "Port eth2" }).click();
  await bond.getByRole("button", { name: "Apply" }).click();
  await expect(bond.getByText("Choose at least two ports.")).toBeVisible();
  await bond.getByRole("switch", { name: "Port eth4" }).click();
  await expectAccessible(page);
  await bond.getByRole("button", { name: "Apply" }).click();
  await toast(page, "Applied: confirm it");
  await expect(win.locator("[data-bond=anabond0]")).toContainText("experimental");
  await win.getByRole("button", { name: "Put the previous one back" }).click();
  await toast(page, "The previous network setting is back");
  await expect(win.locator("[data-bond=anabond0]")).toHaveCount(0);
  await closeApp(page, win);
});

test("Network: the NAS name put back by the host, a confirmation too late, networks that shares use", async ({ page }) => {
  const fake = new FakeHost();
  const lan2 = { id: "lan2", device: "eth1", vlan: 0, dhcp: false, address: "192.168.50.10/24", gateway: "", mtu: 0, check_target: "" };
  fake.confirmed = fake.hostModel = { ...empty(), networks: [lan2] };
  const win = await openNetwork(page, fake);

  // Advanced mode shows multichannel; guided keeps it and counts it.
  await win.getByRole("button", { name: "Change" }).click();
  const form = page.getByRole("dialog", { name: "NAS name and services" });
  await form.getByRole("radio", { name: "Advanced" }).click();
  await form.getByRole("textbox", { name: "NAS name" }).fill("nas!");
  await form.getByRole("button", { name: "Apply" }).click();
  await expect(form.getByText(/Use up to 15 letters, digits and hyphens/)).toBeVisible();
  await form.getByRole("textbox", { name: "NAS name" }).fill("ananas");
  await form.getByRole("switch", { name: "SMB multichannel" }).click();
  await expectAccessible(page);
  await form.getByRole("radio", { name: "Guided" }).click();
  await expect(form.getByText("1 advanced option changed")).toBeVisible();
  // Nobody confirms: the host's timer puts it back, and the page says so.
  fake.revertMs = 1500;
  await form.getByRole("button", { name: "Apply" }).click();
  await toast(page, "Applied: confirm it");
  await expect(win.getByText("The host put the previous network setting back")).toBeVisible({ timeout: 20_000 });
  await expect(win.getByText("The host name", { exact: true })).toBeVisible();
  await expectAccessible(page);

  // A confirmation that arrives after the host's timer.
  fake.revertMs = 120_000;
  await win.getByRole("button", { name: "Change" }).click();
  await page.getByRole("dialog", { name: "NAS name and services" }).getByRole("textbox", { name: "NAS name" }).fill("ananas");
  await page.getByRole("dialog", { name: "NAS name and services" }).getByRole("button", { name: "Apply" }).click();
  await expect(win.getByRole("timer")).toBeVisible();
  fake.candidate = null;
  await win.getByRole("button", { name: "Keep this setting" }).click();
  await expect(win.getByText("The host put the previous network setting back")).toBeVisible();

  // A share starts using lan2 after the page was read: the backend refuses, and the dialog then lists it.
  fake.uses = { lan2: ["share Docs", "export tank/backups"] };
  await win.getByRole("button", { name: "Actions for lan2" }).click();
  await page.getByRole("menuitem", { name: "Remove" }).click();
  const remove = page.getByRole("dialog", { name: "Remove a NAS network" });
  await remove.getByRole("button", { name: "Remove and apply" }).click();
  await toast(page, "A share or an export is limited to a network this change removes or gives DHCP. Change it in the Shares app first.");
  await expect(remove.getByText("This cannot be removed yet")).toBeVisible();
  await expect(remove.getByRole("button", { name: "Remove and apply" })).toBeDisabled();
  await expectAccessible(page);
  await remove.getByRole("button", { name: "Cancel" }).click();
  await expect(win.locator("[data-net=lan2]")).toContainText("share Docs, export tank/backups");

  // Nor can it turn to DHCP while shares use it.
  await win.getByRole("button", { name: "Actions for lan2" }).click();
  await page.getByRole("menuitem", { name: "Edit" }).click();
  const edit = page.getByRole("dialog", { name: "Edit network lan2" });
  await expect(edit.getByText("Shares are limited to this network")).toBeVisible();
  await edit.getByRole("button", { name: "Next" }).click();
  await edit.getByRole("switch", { name: "Address from DHCP" }).click();
  await edit.getByRole("button", { name: "Apply" }).click();
  await expect(edit.getByText("Shares or exports are limited to this network: it needs a static address.")).toBeVisible();
  await edit.getByRole("button", { name: "Back" }).click();
  await edit.getByRole("button", { name: "Cancel" }).click();
  await closeApp(page, win);
});

test("Shares: a share limited to a NAS network, an NFS client given as a network", async ({ page }) => {
  const fake = new FakeHost();
  fake.confirmed = fake.hostModel = {
    ...empty(),
    networks: [
      { id: "lan2", device: "eth1", vlan: 0, address: "192.168.50.10/24" },
      { id: "dyn", device: "eth2", vlan: 0, dhcp: true },
    ],
  };
  await page.route("**/api/v1/network**", (r) => fake.route(r));
  // The development backend has no confirmed network model, so it would refuse the limit: the request is checked here.
  let share: Record<string, unknown> | undefined;
  await page.route("**/api/v1/shares/Docs", async (route) => {
    if (route.request().method() !== "PUT") return route.continue();
    share = route.request().postDataJSON() as Record<string, unknown>;
    await route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify({ name: "Docs", prepared: false }) });
  });
  let exp: { clients: Record<string, string>[] } | undefined;
  await page.route("**/api/v1/nfs/exports", async (route) => {
    if (route.request().method() !== "PUT") return route.continue();
    exp = route.request().postDataJSON() as typeof exp;
    await route.fulfill({ status: 200, contentType: "application/json", body: "{}" });
  });
  await signIn(page);
  const win = await openApp(page, "Shares", "shares");

  await win.getByRole("button", { name: "Actions for Docs" }).click();
  await page.getByRole("menuitem", { name: "Edit…" }).click();
  const edit = page.getByRole("dialog", { name: "Edit share" });
  // The network limit is an advanced option, on the last guided step.
  await edit.getByRole("button", { name: "Next" }).click();
  await edit.getByRole("button", { name: "Show advanced options" }).click();
  // Only static networks of the confirmed model: a DHCP network has no fixed subnet.
  await expect(edit.getByRole("switch", { name: "Only from dyn" })).toHaveCount(0);
  await edit.getByRole("switch", { name: "Only from lan2" }).click();
  await expectAccessible(page);
  await edit.getByRole("button", { name: "Save" }).click();
  await expect(edit).toHaveCount(0);
  expect(share?.networks).toEqual(["lan2"]);

  const sections = win.getByRole("navigation", { name: "Shares sections" });
  await sections.getByRole("button", { name: "NFS exports" }).click();
  await win.getByRole("button", { name: "New export" }).click();
  const dialog = page.getByRole("dialog", { name: "New NFS export" });
  await dialog.getByRole("combobox", { name: "Dataset" }).click();
  await page.getByRole("option", { name: "tank/backups", exact: true }).click();
  await dialog.getByRole("combobox", { name: "Kind of client 1" }).click();
  await expect(page.getByRole("option", { name: /dyn/ })).toHaveCount(0);
  await page.getByRole("option", { name: "Network lan2 (192.168.50.10/24)" }).click();
  await expect(dialog.getByLabel("Address of client 1")).toBeHidden();
  await expectAccessible(page);
  await dialog.getByRole("button", { name: "Save export" }).click();
  await expect(dialog).toHaveCount(0);
  expect(exp?.clients).toEqual([{ access: "rw", network: "lan2" }]);
  await closeApp(page, win);
});
