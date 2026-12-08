// SPDX-License-Identifier: AGPL-3.0-only

// System → Network: the host's interfaces and which ports are spare, the NAS name and
// the service switches, bonds of spare ports and the NAS networks. Every change sends the whole model to the host,
// which puts the previous one back unless this interface confirms it in time (confirm-or-revert lives on the host).
import { MoreHorizontal, Network as NetworkIcon, Pencil, Plus, Trash2 } from "lucide-react";
import { useEffect, useRef, useState, type ReactNode } from "react";
import type { TFunction } from "i18next";
import { useTranslation } from "react-i18next";

import { ApiError, queryClient, useEvents, useNetwork, write, type NetHost, type NetModel, type NetState } from "@/api/client";
import { errorMessage, relativeTime } from "@/lib/format";
import { useCan } from "@/shell/centres";
import { Button, IconButton } from "@/ui/button";
import { FormDialog, formDefaults, type FormField, type FormSpec, type FormValues } from "@/ui/described-form";
import { Badge, Banner, EmptyState, Progress, StatusDot } from "@/ui/feedback";
import { Card, DetailList, Table, Td, Th, Tr } from "@/ui/layout";
import { Loaded } from "@/ui/loaded";
import { ConfirmDialog, Dialog, Menu, MenuContent, MenuItem, MenuSeparator, MenuTrigger, toast } from "@/ui/overlay";
import { AppSection } from "@/ui/app";

type Net = NetModel["networks"][number];
type Bond = NetModel["bonds"][number];
type Link = NetHost["links"][number];
type Uses = NetState["uses"];
type T = TFunction;

const CONFIRM_SECONDS = 120; // the backend's default for confirm_seconds
const KEYS = ["network"];

// ---- Checks ----

const octets = (s: string) => {
  const p = s.split(".");
  return p.length === 4 && p.every((o) => /^\d{1,3}$/.test(o) && Number(o) <= 255);
};
export const isIPv4 = (s: string) => octets(s);
export const isCIDR = (s: string) => {
  const [a, n, ...rest] = s.split("/");
  return rest.length === 0 && !!a && octets(a) && !!n && /^\d{1,2}$/.test(n) && Number(n) >= 1 && Number(n) <= 32;
};
const intIn = (v: unknown, lo: number, hi: number) => /^\d+$/.test(String(v)) && Number(v) >= lo && Number(v) <= hi;

// ---- What the host has ----

/** Devices a network can share with Proxmox (an extra address or a VLAN only): bridges and an unbridged management port. */
const sharedDevices = (host: NetHost) =>
  host.links.filter((l) => l.name !== host.agent_device && (l.kind === "bridge" || (host.management.includes(l.name) && !l.master)) && l.kind !== "vlan");

/** Spare ports the NAS may own completely; management devices are never among them. */
const sparePorts = (host: NetHost) => host.links.filter((l) => l.kind === "port" && l.spare && !host.management.includes(l.name) && l.name !== host.agent_device);

const bondOf = (model: NetModel, port: string) => model.bonds.find((b) => b.ports.includes(port));

/** A bond of the model or a spare port: DHCP and the MTU are allowed only there. */
const dedicated = (host: NetHost, model: NetModel, device: string) => model.bonds.some((b) => b.name === device) || sparePorts(host).some((l) => l.name === device);

/** The shares and exports a model would leave without their network (dropped, or turned to DHCP). */
export function blockers(model: NetModel, uses: Uses): string[] {
  return Object.entries(uses)
    .filter(([id, list]) => list.length > 0 && !model.networks.some((n) => n.id === id && !n.dhcp))
    .flatMap(([, list]) => list);
}

/** "share Docs" / "export tank/nas" from the backend, in words. */
const describeUse = (t: T, use: string) => {
  const [kind, ...rest] = use.split(" ");
  const name = rest.join(" ");
  return kind === "share" ? t("system.network.useShare", { name }) : kind === "export" ? t("system.network.useExport", { name }) : use;
};

function netError(t: T, e: unknown, model: NetModel | undefined, uses: Uses): string {
  if (!(e instanceof ApiError)) return errorMessage(e);
  if (e.code === "in_use") {
    const list = model ? blockers(model, uses) : [];
    return list.length ? t("system.network.errors.inUseList", { list: list.map((u) => describeUse(t, u)).join(", ") }) : t("system.network.errors.in_use");
  }
  if (["exec_failed", "already_exists", "busy", "not_pending", "not_installed"].includes(e.code)) return t(`system.network.errors.${e.code}`);
  return errorMessage(e);
}

async function applyModel(t: T, model: NetModel) {
  const r = await write<{ pending: boolean; revert_at?: string; changed: string[] }>("/network/apply", { body: { model } }, KEYS).catch((e: unknown) => {
    // The shares that block it may be new to this page: read them again, so the dialogs list them.
    if (e instanceof ApiError && e.code === "in_use") void queryClient.invalidateQueries({ queryKey: KEYS });
    throw e;
  });
  toast(
    r.pending
      ? { tone: "info", title: t("system.network.applied"), description: t("system.network.appliedBody") }
      : { tone: "ok", title: t("system.network.unchanged"), description: t("system.network.unchangedBody") },
  );
}

/** A FormDialog that turns its values into a model and applies it; the error says why the host refused. */
function ApplyDialog({
  spec,
  title,
  initial,
  build,
  uses,
  onClose,
  children,
}: {
  spec: FormSpec;
  title: string;
  initial: FormValues;
  build: (v: FormValues) => NetModel;
  uses: Uses;
  onClose: () => void;
  children?: ReactNode;
}) {
  const { t } = useTranslation();
  const [error, setError] = useState<string>();
  return (
    <FormDialog
      spec={spec}
      title={title}
      submitLabel={t("system.network.apply")}
      initial={formDefaults(spec, initial)}
      error={error}
      onCancel={onClose}
      onSubmit={async (v) => {
        setError(undefined);
        const model = build(v);
        try {
          await applyModel(t, model);
          onClose();
        } catch (e) {
          setError(netError(t, e, model, uses));
          throw e;
        }
      }}
    >
      {children}
      <p className="text-[13px] text-muted">{t("system.network.applyLead", { seconds: CONFIRM_SECONDS })}</p>
    </FormDialog>
  );
}

// ---- The change waiting for its confirmation ----

function useNow(on: boolean) {
  const [now, setNow] = useState(Date.now);
  useEffect(() => {
    if (!on) return;
    const id = setInterval(() => setNow(Date.now()), 1000);
    return () => clearInterval(id);
  }, [on]);
  return now;
}

const clock = (s: number) => `${Math.floor(s / 60)}:${String(s % 60).padStart(2, "0")}`;

function Pending({ candidate, uses, canWrite, onOurs, onLost }: { candidate: NonNullable<NetState["candidate"]>; uses: Uses; canWrite: boolean; onOurs: () => void; onLost: () => void }) {
  const { t } = useTranslation();
  const now = useNow(true);
  const [busy, setBusy] = useState<"confirm" | "revert">();
  const end = Date.parse(candidate.revert_at);
  const left = Math.max(0, Math.ceil((end - now) / 1000));

  // The backend notices an expired change on the next read, and by itself 5 s after revert_at.
  useEffect(() => {
    const id = setTimeout(() => void queryClient.invalidateQueries({ queryKey: KEYS }), Math.max(0, end - Date.now() + 6000));
    return () => clearTimeout(id);
  }, [end]);

  const act = async (what: "confirm" | "revert") => {
    setBusy(what);
    onOurs();
    try {
      if (what === "confirm") {
        const r = await write<{ shares_error: string }>("/network/confirm", { body: {} }, ["network", "shares", "nfs"]);
        toast(
          r.shares_error
            ? { tone: "warn", title: t("system.network.keptSharesFailed"), description: r.shares_error }
            : { tone: "ok", title: t("system.network.kept") },
        );
      } else {
        await write("/network/revert", { body: {} }, KEYS);
        toast({ tone: "ok", title: t("system.network.reverted") });
      }
    } catch (e) {
      if (e instanceof ApiError && e.code === "not_pending") {
        onLost();
        void queryClient.invalidateQueries({ queryKey: KEYS });
      } else toast({ tone: "crit", title: netError(t, e, candidate.model, uses) });
    } finally {
      setBusy(undefined);
    }
  };

  return (
    <Banner
      status="warn"
      title={t("system.network.pendingTitle")}
      action={
        canWrite && (
          <>
            <Button size="sm" onClick={() => act("revert")} loading={busy === "revert"} disabled={!!busy}>
              {t("system.network.revert")}
            </Button>
            <Button size="sm" variant="primary" onClick={() => act("confirm")} loading={busy === "confirm"} disabled={!!busy}>
              {t("system.network.confirm")}
            </Button>
          </>
        )
      }
    >
      <p>
        {t("system.network.pendingBody", { by: candidate.by })}{" "}
        <span role="timer" className="font-mono font-medium tabular-nums">
          {clock(left)}
        </span>
      </p>
      <Progress className="mt-2" value={(left / CONFIRM_SECONDS) * 100} status="warn" label={t("system.network.timeLeft")} />
    </Banner>
  );
}

// ---- Forms ----

function useNameSpec(host: NetHost): FormSpec {
  const { t } = useTranslation();
  const mgmt = host.links.filter((l) => host.management.includes(l.name)).flatMap((l) => l.addresses);
  return {
    fields: [
      {
        key: "name",
        level: "basic",
        kind: "text",
        mono: true,
        label: t("system.network.name"),
        help: t("system.network.nameHelp"),
        example: "nas",
        default: "",
        validate: (v) => (/^([A-Za-z0-9][A-Za-z0-9-]{0,14})?$/.test(String(v)) ? undefined : t("system.network.nameInvalid")),
      },
      {
        key: "exclusive",
        level: "basic",
        kind: "switch",
        label: t("system.network.exclusive"),
        help: t("system.network.exclusiveHelp", { addresses: mgmt.join(", ") || "—" }),
        default: false,
      },
      {
        key: "multichannel",
        level: "advanced",
        kind: "switch",
        label: t("system.network.multichannel"),
        help: t("system.network.multichannelHelp"),
        default: false,
      },
    ],
  };
}

function useNetSpec(host: NetHost, model: NetModel, uses: Uses, current?: Net): FormSpec {
  const { t } = useTranslation();
  const used = (current && uses[current.id]?.length) || 0;
  const devices = [
    ...sharedDevices(host).map((l) => ({ value: l.name, label: t("system.network.deviceShared", { name: l.name }) })),
    ...sparePorts(host)
      .filter((l) => !bondOf(model, l.name))
      .map((l) => ({ value: l.name, label: t("system.network.deviceSpare", { name: l.name }) })),
    ...model.bonds.map((b) => ({ value: b.name, label: t("system.network.deviceBond", { name: b.name }) })),
  ];
  if (current && !devices.some((d) => d.value === current.device)) devices.push({ value: current.device, label: current.device });
  const own = (v: FormValues) => dedicated(host, model, String(v.device));
  const fields: FormField[] = [
    ...(current
      ? []
      : [
          {
            key: "id",
            level: "basic",
            kind: "text",
            mono: true,
            step: "where",
            label: t("system.network.id"),
            help: t("system.network.idHelp"),
            example: "cameras",
            default: "",
            validate: (v: unknown) =>
              !/^[a-z0-9][a-z0-9-]{0,15}$/.test(String(v)) ? t("system.network.idInvalid") : model.networks.some((n) => n.id === v) ? t("system.network.idTaken") : undefined,
          } satisfies FormField,
        ]),
    {
      key: "device",
      level: "basic",
      kind: "select",
      step: "where",
      label: t("system.network.device"),
      help: t("system.network.deviceHelp"),
      default: devices[0]?.value ?? "",
      options: devices,
      validate: (v) => (String(v) === "" ? t("system.network.deviceNeeded") : undefined),
    },
    {
      key: "vlan",
      level: "basic",
      kind: "text",
      mono: true,
      step: "where",
      label: t("system.network.vlan"),
      help: t("system.network.vlanHelp"),
      example: "20",
      default: "0",
      validate: (v, vals) =>
        !intIn(v, 0, 4094)
          ? t("system.network.vlanInvalid")
          : model.networks.some((n) => n.id !== current?.id && n.device === vals.device && (n.vlan ?? 0) === Number(v))
            ? t("system.network.vlanTaken")
            : undefined,
    },
    {
      key: "dhcp",
      level: "basic",
      kind: "switch",
      step: "address",
      label: t("system.network.dhcp"),
      help: host.dhcp_installed ? t("system.network.dhcpHelp") : t("system.network.dhcpMissing"),
      default: false,
      when: own,
      validate: (v) => (v === true && used > 0 ? t("system.network.dhcpUsed") : undefined),
    },
    {
      key: "address",
      level: "basic",
      kind: "text",
      mono: true,
      step: "address",
      label: t("system.network.address"),
      help: t("system.network.addressHelp"),
      example: "192.168.20.10/24",
      default: "",
      when: (v) => !(own(v) && v.dhcp === true),
      validate: (v) => (isCIDR(String(v)) ? undefined : t("system.network.addressInvalid")),
    },
    {
      key: "gateway",
      level: "advanced",
      kind: "text",
      mono: true,
      step: "address",
      label: t("system.network.gateway"),
      help: t("system.network.gatewayHelp"),
      example: "192.168.20.1",
      default: "",
      when: (v) => !(own(v) && v.dhcp === true),
      validate: (v) => (String(v) === "" || isIPv4(String(v)) ? undefined : t("system.network.ipInvalid")),
    },
    {
      key: "mtu",
      level: "advanced",
      kind: "text",
      mono: true,
      label: t("system.network.mtu"),
      help: t("system.network.mtuHelp"),
      default: "1500",
      when: own,
      validate: (v) => (intIn(v, 1280, 9000) ? undefined : t("system.network.mtuInvalid")),
    },
    {
      key: "check_target",
      level: "advanced",
      kind: "text",
      mono: true,
      label: t("system.network.check"),
      help: t("system.network.checkHelp"),
      example: "192.168.20.1",
      default: "",
      validate: (v) => (String(v) === "" || isIPv4(String(v)) ? undefined : t("system.network.ipInvalid")),
    },
  ];
  return {
    steps: [
      { id: "where", title: t("system.network.stepWhere"), description: t("system.network.stepWhereLead") },
      { id: "address", title: t("system.network.stepAddress"), description: t("system.network.stepAddressLead") },
    ],
    fields,
  };
}

/** Values of the form back into a network; what the device does not allow is left out. */
function toNet(host: NetHost, model: NetModel, v: FormValues, id: string): Net {
  const device = String(v.device);
  const own = dedicated(host, model, device);
  const dhcp = own && v.dhcp === true;
  const mtu = own ? Number(v.mtu) : 1500;
  return {
    id,
    device,
    vlan: Number(v.vlan) || 0,
    dhcp,
    address: dhcp ? "" : String(v.address),
    gateway: dhcp ? "" : String(v.gateway),
    mtu: mtu === 1500 ? 0 : mtu,
    check_target: String(v.check_target),
  };
}

const netValues = (n: Net): FormValues => ({
  device: n.device,
  vlan: String(n.vlan ?? 0),
  dhcp: n.dhcp ?? false,
  address: n.address ?? "",
  gateway: n.gateway ?? "",
  mtu: String(n.mtu || 1500),
  check_target: n.check_target ?? "",
});

function useBondSpec(host: NetHost, model: NetModel, current?: Bond): FormSpec {
  const { t } = useTranslation();
  const names = Array.from({ length: 10 }, (_, i) => `anabond${i}`).filter((n) => n === current?.name || !model.bonds.some((b) => b.name === n));
  // Spare ports no network uses directly and no other bond holds.
  const ports = sparePorts(host).filter((l) => !model.networks.some((n) => n.device === l.name) && (bondOf(model, l.name)?.name ?? current?.name) === current?.name);
  const picked = (v: FormValues) => ports.filter((p) => v[`port:${p.name}`] === true).length;
  return {
    fields: [
      ...(current
        ? []
        : [
            {
              key: "name",
              level: "basic",
              kind: "select",
              label: t("system.network.bondName"),
              help: t("system.network.bondNameHelp"),
              default: names[0] ?? "",
              options: names.map((n) => ({ value: n, label: n })),
            } satisfies FormField,
          ]),
      {
        key: "mode",
        level: "basic",
        kind: "select",
        label: t("system.network.bondMode"),
        help: t("system.network.bondModeHelp"),
        default: "active-backup",
        options: (["active-backup", "802.3ad"] as const).map((m) => ({ value: m, label: t(`system.network.modes.${m}`) })),
      },
      ...ports.map(
        (p, i): FormField => ({
          key: `port:${p.name}`,
          level: "basic",
          kind: "switch",
          label: t("system.network.bondPort", { name: p.name }),
          help: [p.mac, p.state].filter(Boolean).join(" · "),
          default: false,
          validate: i === ports.length - 1 ? (_, v) => (picked(v) < 2 ? t("system.network.bondPorts") : undefined) : undefined,
        }),
      ),
    ],
  };
}

// ---- The section ----

type Editing = { kind: "name" } | { kind: "net"; net?: Net } | { kind: "bond"; bond?: Bond };
type Removing = { kind: "net"; net: Net } | { kind: "bond"; bond: Bond };

function Body({ state }: { state: NetState }) {
  const { t } = useTranslation();
  const canWrite = useCan("network.write");
  const events = useEvents();
  const [editing, setEditing] = useState<Editing | null>(null);
  const [removing, setRemoving] = useState<Removing | null>(null);
  const [lost, setLost] = useState(false);
  const ours = useRef(false);
  const seen = useRef(state.candidate?.revert_at);

  const { host, candidate, uses } = state;
  const model: NetModel = candidate?.model ?? state.confirmed ?? host.model;
  const locked = !canWrite || !!candidate;

  // A candidate that went away without Confirm or Revert from here was put back by the host.
  useEffect(() => {
    const now = candidate?.revert_at;
    if (seen.current && !now && !ours.current) setLost(true);
    if (now) setLost(false);
    if (!now) ours.current = false;
    seen.current = now;
  }, [candidate?.revert_at]);

  const last = events.data?.find((e) => e.type.startsWith("network.change."));
  const putBack = !candidate && (lost || (last && /\.(expired|failed)$/.test(last.type)));

  const nameSpec = useNameSpec(host);
  const editNet = editing?.kind === "net" ? editing.net : undefined;
  const netSpec = useNetSpec(host, model, uses, editNet);
  const editBond = editing?.kind === "bond" ? editing.bond : undefined;
  const bondSpec = useBondSpec(host, model, editBond);

  const removeUse = removing?.kind === "net" ? (uses[removing.net.id] ?? []) : [];
  const removeBondUser = removing?.kind === "bond" ? model.networks.find((n) => n.device === removing.bond.name) : undefined;
  const remove = async () => {
    if (!removing) return;
    const next: NetModel =
      removing.kind === "net"
        ? { ...model, networks: model.networks.filter((n) => n.id !== removing.net.id) }
        : { ...model, bonds: model.bonds.filter((b) => b.name !== removing.bond.name) };
    try {
      await applyModel(t, next);
    } catch (e) {
      toast({ tone: "crit", title: netError(t, e, next, uses) });
      throw e;
    }
  };

  const linkRole = (l: Link): ReactNode => {
    if (host.management.includes(l.name)) return <Badge>{t("system.network.roleManagement")}</Badge>;
    if (l.name === host.agent_device) return <Badge>{t("system.network.roleAgent")}</Badge>;
    const bond = bondOf(model, l.name);
    if (bond) return <Badge tone="accent">{t("system.network.roleBond", { name: bond.name })}</Badge>;
    if (l.kind === "port" && l.spare) return <Badge tone="accent">{t("system.network.roleSpare")}</Badge>;
    if (l.kind === "port") return <span className="text-xs text-subtle">{t("system.network.roleNotSpare", { reason: l.reason || t("system.network.inUse") })}</span>;
    return null;
  };
  const spare = sparePorts(host);
  const bondPorts = spare.filter((l) => !model.networks.some((n) => n.device === l.name) && !bondOf(model, l.name));

  return (
    <div className="flex flex-col gap-4">
      {candidate && (
        <Pending
          candidate={candidate}
          uses={uses}
          canWrite={canWrite}
          onOurs={() => (ours.current = true)}
          onLost={() => setLost(true)}
        />
      )}
      {putBack && (
        <Banner status="crit" title={t("system.network.putBackTitle")}>
          {last && /\.(expired|failed)$/.test(last.type) ? `${last.message} (${relativeTime(last.time)})` : t("system.network.putBackBody")}
        </Banner>
      )}
      {!state.confirmed && !candidate && (host.model.networks.length > 0 || host.model.name) && (
        <Banner status="info" title={t("system.network.unconfirmedTitle")}>
          {t("system.network.unconfirmedBody")}
        </Banner>
      )}

      <Card
        title={t("system.network.nasTitle")}
        aside={
          canWrite && (
            <Button size="sm" onClick={() => setEditing({ kind: "name" })} disabled={locked}>
              <Pencil />
              {t("system.network.change")}
            </Button>
          )
        }
      >
        <DetailList
          items={[
            { label: t("system.network.name"), value: model.name || t("system.network.hostName"), mono: !!model.name },
            { label: t("system.network.exclusive"), value: t(model.exclusive ? "form.on" : "form.off") },
            {
              label: t("system.network.multichannel"),
              value: (
                <span className="flex items-center gap-2">
                  {t(model.multichannel ? "form.on" : "form.off")}
                  <Badge>{t("system.network.experimental")}</Badge>
                </span>
              ),
            },
          ]}
        />
      </Card>

      <Card
        flush
        title={t("system.network.netsTitle")}
        aside={
          canWrite &&
          model.networks.length > 0 && (
            <Button size="sm" onClick={() => setEditing({ kind: "net" })} disabled={locked}>
              <Plus />
              {t("system.network.addNet")}
            </Button>
          )
        }
      >
        {model.networks.length === 0 ? (
          <EmptyState
            icon={NetworkIcon}
            title={t("system.network.noNet")}
            action={
              canWrite && (
                <Button variant="primary" onClick={() => setEditing({ kind: "net" })} disabled={locked}>
                  <Plus />
                  {t("system.network.addNet")}
                </Button>
              )
            }
          >
            {t("system.network.noNetBody")}
          </EmptyState>
        ) : (
          <Table>
            <thead>
              <tr>
                <Th>{t("system.network.id")}</Th>
                <Th>{t("system.network.device")}</Th>
                <Th>{t("system.network.address")}</Th>
                <Th>{t("system.network.gateway")}</Th>
                <Th numeric>{t("system.network.mtu")}</Th>
                <Th>{t("system.network.usedBy")}</Th>
                {canWrite && (
                  <Th>
                    <span className="sr-only">{t("common.actions")}</span>
                  </Th>
                )}
              </tr>
            </thead>
            <tbody>
              {model.networks.map((n) => (
                <Tr key={n.id} data-net={n.id}>
                  <Td mono className="font-semibold">
                    {n.id}
                  </Td>
                  <Td mono>
                    {n.device}
                    {n.vlan ? <span className="text-subtle"> · VLAN {n.vlan}</span> : null}
                  </Td>
                  <Td mono>{n.dhcp ? <Badge>{t("system.network.dhcpShort")}</Badge> : n.address}</Td>
                  <Td mono className="text-muted">
                    {n.gateway || "—"}
                  </Td>
                  <Td numeric>{n.mtu || 1500}</Td>
                  <Td className="whitespace-normal text-muted">{(uses[n.id] ?? []).map((u) => describeUse(t, u)).join(", ") || "—"}</Td>
                  {canWrite && (
                    <Td className="w-0 pr-2">
                      <Menu>
                        <MenuTrigger asChild>
                          <IconButton label={t("system.network.actions", { name: n.id })} size="icon-sm" disabled={locked}>
                            <MoreHorizontal />
                          </IconButton>
                        </MenuTrigger>
                        <MenuContent>
                          <MenuItem icon={Pencil} onSelect={() => setEditing({ kind: "net", net: n })}>
                            {t("system.network.edit")}
                          </MenuItem>
                          <MenuSeparator />
                          <MenuItem icon={Trash2} danger onSelect={() => setRemoving({ kind: "net", net: n })}>
                            {t("system.network.remove")}
                          </MenuItem>
                        </MenuContent>
                      </Menu>
                    </Td>
                  )}
                </Tr>
              ))}
            </tbody>
          </Table>
        )}
      </Card>

      <Card
        flush
        title={t("system.network.bondsTitle")}
        aside={
          canWrite && (
            <Button size="sm" onClick={() => setEditing({ kind: "bond" })} disabled={locked || bondPorts.length < 2}>
              <Plus />
              {t("system.network.addBond")}
            </Button>
          )
        }
      >
        {model.bonds.length === 0 ? (
          <p className="px-4 pb-4 text-[13px] text-muted">{bondPorts.length < 2 ? t("system.network.noBondPorts") : t("system.network.noBond")}</p>
        ) : (
          <Table>
            <thead>
              <tr>
                <Th>{t("system.network.bondName")}</Th>
                <Th>{t("system.network.bondMode")}</Th>
                <Th>{t("system.network.ports")}</Th>
                {canWrite && (
                  <Th>
                    <span className="sr-only">{t("common.actions")}</span>
                  </Th>
                )}
              </tr>
            </thead>
            <tbody>
              {model.bonds.map((b) => (
                <Tr key={b.name} data-bond={b.name}>
                  <Td mono className="font-semibold">
                    {b.name}
                  </Td>
                  <Td>
                    <span className="flex items-center gap-2">
                      {t(`system.network.modes.${b.mode}`)}
                      {b.mode === "802.3ad" && <Badge>{t("system.network.experimental")}</Badge>}
                    </span>
                  </Td>
                  <Td mono>{b.ports.join(", ")}</Td>
                  {canWrite && (
                    <Td className="w-0 pr-2">
                      <Menu>
                        <MenuTrigger asChild>
                          <IconButton label={t("system.network.actions", { name: b.name })} size="icon-sm" disabled={locked}>
                            <MoreHorizontal />
                          </IconButton>
                        </MenuTrigger>
                        <MenuContent>
                          <MenuItem icon={Pencil} onSelect={() => setEditing({ kind: "bond", bond: b })}>
                            {t("system.network.edit")}
                          </MenuItem>
                          <MenuSeparator />
                          <MenuItem icon={Trash2} danger onSelect={() => setRemoving({ kind: "bond", bond: b })}>
                            {t("system.network.remove")}
                          </MenuItem>
                        </MenuContent>
                      </Menu>
                    </Td>
                  )}
                </Tr>
              ))}
            </tbody>
          </Table>
        )}
      </Card>

      <Card flush title={t("system.network.linksTitle")}>
        <p className="px-4 pb-2 text-xs text-muted">{t("system.network.linksLead")}</p>
        <Table>
          <thead>
            <tr>
              <Th>{t("system.network.link")}</Th>
              <Th>{t("system.network.kind")}</Th>
              <Th>{t("system.network.state")}</Th>
              <Th numeric>{t("system.network.mtu")}</Th>
              <Th>{t("system.network.addresses")}</Th>
              <Th>{t("system.network.role")}</Th>
            </tr>
          </thead>
          <tbody>
            {host.links.map((l) => (
              <Tr key={l.name} data-link={l.name}>
                <Td mono className="font-semibold">
                  {l.name}
                  {l.master && <span className="block font-sans text-xs font-normal text-subtle">{t("system.network.inMaster", { name: l.master })}</span>}
                </Td>
                <Td>{t(`system.network.kinds.${l.kind}`)}</Td>
                <Td>
                  <span className="flex items-center gap-1.5">
                    <StatusDot status={l.state === "up" ? "ok" : l.state === "down" ? "crit" : "idle"} />
                    {l.state}
                  </span>
                </Td>
                <Td numeric>{l.mtu}</Td>
                <Td mono className="whitespace-normal text-muted">
                  {l.addresses.join(", ") || "—"}
                </Td>
                <Td className="whitespace-normal">{linkRole(l)}</Td>
              </Tr>
            ))}
          </tbody>
        </Table>
      </Card>

      <Dialog open={editing !== null} onOpenChange={(open) => !open && setEditing(null)}>
        {editing?.kind === "name" && (
          <ApplyDialog
            spec={nameSpec}
            title={t("system.network.nameTitle")}
            initial={{ name: model.name, exclusive: model.exclusive, multichannel: model.multichannel }}
            build={(v) => ({ ...model, name: String(v.name), exclusive: v.exclusive === true, multichannel: v.multichannel === true })}
            uses={uses}
            onClose={() => setEditing(null)}
          />
        )}
        {editing?.kind === "net" && (
          <ApplyDialog
            spec={netSpec}
            title={editNet ? t("system.network.editNetTitle", { id: editNet.id }) : t("system.network.addNetTitle")}
            initial={editNet ? netValues(editNet) : {}}
            build={(v) => {
              const net = toNet(host, model, v, editNet?.id ?? String(v.id));
              return { ...model, networks: editNet ? model.networks.map((n) => (n.id === editNet.id ? net : n)) : [...model.networks, net] };
            }}
            uses={uses}
            onClose={() => setEditing(null)}
          >
            {editNet && (uses[editNet.id]?.length ?? 0) > 0 && (
              <Banner status="info" title={t("system.network.limitedTitle")}>
                {t("system.network.limitedBody", { list: uses[editNet.id]!.map((u) => describeUse(t, u)).join(", ") })}
              </Banner>
            )}
          </ApplyDialog>
        )}
        {editing?.kind === "bond" && (
          <ApplyDialog
            spec={bondSpec}
            title={editBond ? t("system.network.editBondTitle", { name: editBond.name }) : t("system.network.addBondTitle")}
            initial={editBond ? { mode: editBond.mode, ...Object.fromEntries(editBond.ports.map((p) => [`port:${p}`, true])) } : {}}
            build={(v) => {
              const bond: Bond = {
                name: editBond?.name ?? String(v.name),
                mode: v.mode === "802.3ad" ? "802.3ad" : "active-backup",
                ports: Object.keys(v)
                  .filter((k) => k.startsWith("port:") && v[k] === true)
                  .map((k) => k.slice(5)),
              };
              return { ...model, bonds: editBond ? model.bonds.map((b) => (b.name === editBond.name ? bond : b)) : [...model.bonds, bond] };
            }}
            uses={uses}
            onClose={() => setEditing(null)}
          >
            <Banner status="info" title={t("system.network.bondLeadTitle")}>
              {t("system.network.bondLead")}
            </Banner>
          </ApplyDialog>
        )}
      </Dialog>

      <ConfirmDialog
        open={removing !== null}
        onOpenChange={(open) => !open && setRemoving(null)}
        title={removing?.kind === "bond" ? t("system.network.removeBondTitle") : t("system.network.removeNetTitle")}
        confirmLabel={t("system.network.removeApply")}
        danger
        blocked={removeUse.length > 0 || !!removeBondUser}
        onConfirm={remove}
      >
        {removing?.kind === "net" &&
          (removeUse.length > 0 ? (
            <Banner status="warn" title={t("system.network.removeBlocked")}>
              {t("system.network.removeBlockedBody", { list: removeUse.map((u) => describeUse(t, u)).join(", ") })}
            </Banner>
          ) : (
            <p>{t("system.network.removeNetBody", { id: removing.net.id, address: removing.net.address || t("system.network.dhcpShort") })}</p>
          ))}
        {removing?.kind === "bond" &&
          (removeBondUser ? (
            <Banner status="warn" title={t("system.network.removeBlocked")}>
              {t("system.network.removeBondUsed", { id: removeBondUser.id })}
            </Banner>
          ) : (
            <p>{t("system.network.removeBondBody", { name: removing.bond.name, ports: removing.bond.ports.join(", ") })}</p>
          ))}
        {removing && <p className="text-[13px] text-muted">{t("system.network.applyLead", { seconds: CONFIRM_SECONDS })}</p>}
      </ConfirmDialog>
    </div>
  );
}

export function Network() {
  const { t } = useTranslation();
  const net = useNetwork();
  return (
    <AppSection title={t("system.network.title")} description={t("system.network.lead")}>
      <Loaded query={net}>{(state) => <Body state={state} />}</Loaded>
    </AppSection>
  );
}
