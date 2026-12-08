// SPDX-License-Identifier: AGPL-3.0-only

// SMB shares: a dataset made reachable from Windows, macOS, iOS and Linux, and who may read or write in it.
import { MoreHorizontal, Pencil, Plus, Share2, Trash2, User as UserIcon, Users } from "lucide-react";
import { useState } from "react";
import { useTranslation } from "react-i18next";

import { ApiError, staticNetworks, useDatasets, useGroups, useNetwork, useShares, useUsers, write, type Principal, type Share } from "@/api/client";
import { edition } from "@/ext/edition";
import { errorMessage } from "@/lib/format";
import { shareable, useNasRoots } from "@/lib/roots";
import { reportError, useCan, useIsAdmin } from "@/shell/centres";
import { useIntent } from "@/shell/registry";
import { Button, IconButton } from "@/ui/button";
import { FormDialog, formDefaults, type FormField, type FormSpec, type FormValues } from "@/ui/described-form";
import { Badge, Banner, EmptyState, Skeleton } from "@/ui/feedback";
import { Segmented, Switch } from "@/ui/form";
import { Card, DetailList, Table, Td, Th, Tr } from "@/ui/layout";
import { Loaded } from "@/ui/loaded";
import { ConfirmDialog, Dialog, DialogContent, Menu, MenuContent, MenuItem, MenuSeparator, MenuTrigger, toast } from "@/ui/overlay";
import { AppSection } from "@/ui/app";

type Access = "none" | "ro" | "rw";
type Flag = "read_only" | "hidden" | "guest" | "recycle" | "previous_versions" | "time_machine";

const flags: Flag[] = ["recycle", "previous_versions", "time_machine", "read_only", "hidden", "guest"];
const nameOk = /^[A-Za-z][A-Za-z0-9_-]{0,27}$/;
const commentOk = /^[A-Za-z0-9 _.,()-]{0,80}$/;
const key = (p: Principal) => `${p.kind}:${p.source}:${p.name}`;

// Who may read or write is kept as a list of "rw=<principal>" and "ro=<principal>"; anyone else has no access.
const grant = (a: Exclude<Access, "none">, p: Principal) => `${a}=${key(p)}`;
const accessOf = (list: string[], p: Principal): Access => (list.includes(grant("rw", p)) ? "rw" : list.includes(grant("ro", p)) ? "ro" : "none");

/**
 * The table of who may read or write: one row per NAS user and group, then the principals an edition's picker
 * added (domain users and groups in Pro), which the picker under the table offers.
 */
function AccessTable({ rows, value, set, onPick }: { rows: Principal[]; value: string[]; set: (v: string[]) => void; onPick: (p: Principal) => void }) {
  const { t } = useTranslation();
  const Picker = edition.SharePrincipalPicker;
  const picker = Picker && (
    <Picker
      taken={rows}
      onPick={(p) => {
        onPick(p);
        if (accessOf(value, p) === "none") set([...value, grant("ro", p)]);
      }}
    />
  );
  if (rows.length === 0)
    return (
      <div className="flex flex-col gap-3">
        <p className="rounded-lg bg-sunken px-3 py-2.5 text-[13px] text-muted">{t("shares.smb.noUsers")}</p>
        {picker}
      </div>
    );
  return (
    <div className="flex flex-col gap-3">
      <ul className="max-h-56 divide-y divide-border overflow-auto rounded-lg border border-border">
        {rows.map((p) => {
          const Icon = p.kind === "group" ? Users : UserIcon;
          return (
            <li key={key(p)} className="flex flex-wrap items-center justify-between gap-2 px-3 py-1.5">
              <span className="flex min-w-0 items-center gap-2 text-[13px] text-fg">
                <Icon className="size-4 shrink-0 text-subtle" aria-hidden />
                <code className="truncate text-xs">{p.name}</code>
                {p.kind === "group" && <Badge>{t("shares.smb.group")}</Badge>}
                {p.source === "domain" && <Badge tone="accent">{t("shares.smb.domain")}</Badge>}
              </span>
              <Segmented<Access>
                label={t("shares.smb.accessFor", { name: p.name })}
                className="[&>button]:px-2 [&>button]:whitespace-nowrap sm:[&>button]:px-3"
                value={accessOf(value, p)}
                onValueChange={(a) => set([...value.filter((g) => g !== grant("rw", p) && g !== grant("ro", p)), ...(a === "none" ? [] : [grant(a, p)])])}
                options={[
                  { value: "none", label: t("shares.smb.none") },
                  { value: "ro", label: t("shares.smb.ro") },
                  { value: "rw", label: t("shares.smb.rw") },
                ]}
              />
            </li>
          );
        })}
      </ul>
      {picker}
    </div>
  );
}

/** The share, described once: name and dataset, who may use it, then the options. */
function useShareSpec(
  share: Share | undefined,
  shares: Share[],
  free: string[],
  rows: Principal[],
  netRows: { id: string; address: string }[],
  onPick: (p: Principal) => void,
): FormSpec {
  const { t } = useTranslation();
  const flag = (f: Flag, level: "basic" | "advanced", def: boolean): FormField => ({
    key: f,
    level,
    kind: "switch",
    step: "options",
    label: t(`shares.smb.flag.${f}`),
    help: t(`shares.smb.flagHint.${f}`),
    default: def,
  });
  return {
    // An edit has no name or dataset to ask: it starts at who may use the share.
    steps: [
      ...(share ? [] : [{ id: "what", title: t("shares.smb.stepWhat"), description: t("shares.smb.stepWhatLead") }]),
      { id: "access", title: t("shares.smb.stepAccess"), description: t("shares.smb.accessHint") },
      { id: "options", title: t("shares.smb.stepOptions") },
    ],
    fields: [
      ...(share
        ? []
        : ([
            {
              key: "name",
              level: "basic",
              kind: "text",
              step: "what",
              label: t("shares.smb.name"),
              help: t("shares.smb.nameHint"),
              example: "Photos",
              default: "",
              validate: (v) =>
                v === ""
                  ? t("shares.smb.nameNeeded")
                  : !nameOk.test(String(v))
                    ? t("shares.smb.nameInvalid")
                    : shares.some((s) => s.name?.toLowerCase() === String(v).toLowerCase())
                      ? t("shares.smb.nameTaken")
                      : undefined,
            },
            {
              key: "dataset",
              level: "basic",
              kind: "select",
              step: "what",
              mono: true,
              label: t("shares.dataset"),
              help: t("shares.smb.datasetHint"),
              placeholder: t("shares.choose"),
              default: free[0] ?? "",
              options: free.map((d) => ({ value: d, label: d })),
              validate: (v) => (v === "" ? t("shares.noDataset") : undefined),
            },
          ] satisfies FormField[])),
      {
        key: "comment",
        level: "advanced",
        kind: "text",
        label: t("shares.smb.comment"),
        help: t("shares.smb.commentHint"),
        example: t("shares.smb.commentExample"),
        default: "",
        validate: (v) => (commentOk.test(String(v)) ? undefined : t("shares.smb.commentInvalid")),
      },
      {
        key: "access",
        level: "basic",
        kind: "custom",
        step: "access",
        label: t("shares.smb.access"),
        help: t("shares.smb.accessHelp"),
        default: [],
        describe: (v) => t("shares.smb.grants", { count: (v as string[]).length }),
        render: (value, _all, set) => <AccessTable rows={rows} value={value as string[]} set={set} onPick={onPick} />,
      },
      flag("recycle", "basic", true),
      flag("previous_versions", "basic", true),
      flag("time_machine", "basic", false),
      {
        key: "time_machine_max_gb",
        level: "advanced",
        kind: "text",
        label: t("shares.smb.max"),
        help: t("shares.smb.maxHint"),
        example: "1000",
        placeholder: t("storage.dataset.noLimit"),
        default: "",
        when: (v) => v.time_machine === true,
        validate: (v) => (v !== "" && !/^\d{1,7}$/.test(String(v)) ? t("shares.smb.maxInvalid") : undefined),
      },
      flag("read_only", "advanced", false),
      flag("hidden", "advanced", false),
      flag("guest", "advanced", false),
      ...(netRows.length > 0
        ? [
            {
              key: "networks",
              level: "advanced" as const,
              kind: "custom" as const,
              label: t("shares.smb.networks"),
              help: t("shares.smb.networksHint"),
              default: [] as string[],
              describe: (v: unknown) => ((v as string[]).length ? (v as string[]).join(", ") : t("shares.smb.everyNetwork")),
              render: (value: unknown, _all: FormValues, set: (v: string[]) => void) => {
                const nets = value as string[];
                return (
                  <div className="flex flex-col gap-3">
                    {netRows.map((n) => (
                      <Switch
                        key={n.id}
                        label={t("shares.smb.onlyFrom", { id: n.id })}
                        description={n.address || t("shares.smb.networkGone")}
                        checked={nets.includes(n.id)}
                        onCheckedChange={(on) => set(on ? [...nets, n.id] : nets.filter((x) => x !== n.id))}
                      />
                    ))}
                  </div>
                );
              },
            },
          ]
        : []),
    ],
  };
}

/** Create (share undefined) or edit. The whole share is sent: the backend replaces it. */
function ShareDialog({ share, shares, onClose }: { share?: Share; shares: Share[]; onClose: () => void }) {
  const { t } = useTranslation();
  const datasets = useDatasets();
  const users = useUsers();
  const groups = useGroups();
  const roots = useNasRoots();
  const network = useNetwork(useCan("network.read"));
  const [error, setError] = useState<string>();
  // Principals added from an edition's picker during this edit (domain users and groups in Pro).
  const [picked, setPicked] = useState<Principal[]>([]);
  // The static networks of the confirmed model, then any the share already names: kept until switched off.
  const netRows = staticNetworks(network.data).map((n) => ({ id: n.id, address: n.address ?? "" }));
  for (const id of share?.networks ?? []) if (!netRows.some((n) => n.id === id)) netRows.push({ id, address: "" });

  // Every local NAS user and group, then whatever the share already lists that is not among them: it is kept.
  const rows: Principal[] = [
    ...(users.data ?? []).filter((u) => u.nas).map((u) => ({ kind: "user" as const, source: "local" as const, name: u.username })),
    ...(groups.data ?? []).map((g) => ({ kind: "group" as const, source: "local" as const, name: g.name })),
  ];
  for (const p of [...(share?.rw ?? []), ...(share?.ro ?? []), ...picked]) if (!rows.some((r) => key(r) === key(p))) rows.push({ kind: p.kind, source: p.source, name: p.name });

  // One share per dataset, never a pool or a NAS root itself, never the iPhone backup area.
  const free = (datasets.data ?? []).filter((d) => shareable(d, roots) && !shares.some((s) => s.dataset === d.name)).map((d) => d.name);
  const spec = useShareSpec(share, shares, free, rows, netRows, (p) => setPicked((list) => (list.some((x) => key(x) === key(p)) ? list : [...list, p])));
  if (!datasets.data || !users.data || !groups.data) return <DialogContent size="lg" title={share ? t("shares.smb.editTitle") : t("shares.smb.newTitle")}>{<Skeleton className="h-40" />}</DialogContent>;

  const initial: FormValues = share
    ? {
        comment: share.comment ?? "",
        access: [...(share.rw ?? []).map((p) => grant("rw", p)), ...(share.ro ?? []).map((p) => grant("ro", p))],
        ...Object.fromEntries(flags.map((f) => [f, share[f] ?? false])),
        time_machine_max_gb: share.time_machine_max_gb ? String(share.time_machine_max_gb) : "",
        networks: share.networks ?? [],
      }
    : {};

  return (
    <FormDialog
      spec={spec}
      size="lg"
      title={share ? t("shares.smb.editTitle") : t("shares.smb.newTitle")}
      description={share ? <code>{share.name}</code> : t("shares.smb.newLead")}
      submitLabel={share ? t("common.save") : t("shares.smb.createSubmit")}
      initial={formDefaults(spec, initial)}
      error={error}
      onCancel={onClose}
      onSubmit={async (v) => {
        setError(undefined);
        const name = share?.name ?? String(v.name);
        const list = v.access as string[];
        const pick = (a: Access) => rows.filter((p) => accessOf(list, p) === a);
        const on = Object.fromEntries(flags.map((f) => [f, v[f] === true])) as Record<Flag, boolean>;
        const body: Share = {
          dataset: share?.dataset ?? String(v.dataset),
          comment: String(v.comment),
          ...on,
          rw: pick("rw"),
          ro: pick("ro"),
          time_machine_max_gb: on.time_machine ? Number(v.time_machine_max_gb) || 0 : 0,
          networks: (v.networks as string[] | undefined) ?? [],
        };
        try {
          await write(`/shares/${encodeURIComponent(name)}`, { method: "PUT", body }, ["shares", "files", "assistant"]);
          toast({ tone: "ok", title: t(share ? "shares.smb.saved" : "shares.smb.created"), description: name });
          onClose();
        } catch (e) {
          setError(!share && e instanceof ApiError && e.code === "in_use" ? t("shares.smb.datasetTaken") : errorMessage(e));
          throw e;
        }
      }}
    >
      {share && <DetailList items={[{ label: t("shares.dataset"), value: share.dataset, mono: true }]} />}
      {!share && free.length === 0 && (
        <Banner status="info" title={t("shares.noDataset")}>
          {t("shares.noDatasetBody")}
        </Banner>
      )}
    </FormDialog>
  );
}

export function SmbShares() {
  const { t } = useTranslation();
  const admin = useIsAdmin();
  const shares = useShares();
  const [editing, setEditing] = useState<Share | "new" | null>(null);
  const [deleting, setDeleting] = useState<Share | null>(null);
  useIntent("shares", ["new-share"], () => setEditing("new"));

  const remove = async () => {
    if (!deleting?.name) return;
    try {
      await write(`/shares/${encodeURIComponent(deleting.name)}`, { method: "DELETE" }, ["shares", "files"]);
      toast({ tone: "ok", title: t("shares.smb.deleted"), description: deleting.name });
    } catch (e) {
      reportError(e);
      throw e;
    }
  };

  const add = admin ? (
    <Button variant="primary" onClick={() => setEditing("new")}>
      <Plus />
      {t("shares.smb.new")}
    </Button>
  ) : null;

  return (
    <AppSection title={t("shares.smb.title")} description={t("shares.smb.lead")} action={shares.data?.length ? add : null}>
      <Loaded query={shares}>
        {(list) =>
          list.length === 0 ? (
            <Card flush>
              <EmptyState icon={Share2} title={t("shares.smb.noneTitle")} action={add ?? <span className="text-xs text-subtle">{t("storage.adminOnly")}</span>}>
                {t("shares.smb.noneBody")}
              </EmptyState>
            </Card>
          ) : (
            <Card flush>
              <Table>
                <thead>
                  <tr>
                    <Th>{t("shares.smb.name")}</Th>
                    <Th>{t("shares.dataset")}</Th>
                    <Th>{t("shares.smb.access")}</Th>
                    <Th>{t("shares.smb.options")}</Th>
                    {admin && (
                      <Th>
                        <span className="sr-only">{t("common.actions")}</span>
                      </Th>
                    )}
                  </tr>
                </thead>
                <tbody>
                  {list.map((s) => {
                    const rw = s.rw?.length ?? 0;
                    const ro = s.ro?.length ?? 0;
                    return (
                      <Tr key={s.name}>
                        <Td>
                          <span className="block text-[13px] font-semibold">{s.name}</span>
                          {s.comment && <span className="block max-w-56 truncate text-xs text-subtle">{s.comment}</span>}
                        </Td>
                        <Td mono className="text-muted">{s.dataset}</Td>
                        <Td className={rw + ro === 0 && !s.guest ? "text-subtle" : "text-muted"}>
                          {rw + ro === 0 ? t(s.guest ? "shares.smb.guestOnly" : "shares.smb.nobody") : t("shares.smb.summary", { rw, ro })}
                        </Td>
                        <Td>
                          <span className="flex flex-wrap gap-1">
                            {flags.filter((f) => s[f]).map((f) => (
                              <Badge key={f} tone={f === "guest" || f === "read_only" ? "neutral" : "accent"}>
                                {t(`shares.smb.badge.${f}`)}
                              </Badge>
                            ))}
                            {(s.networks ?? []).map((id) => (
                              <Badge key={`net:${id}`}>{t("shares.smb.badgeNet", { id })}</Badge>
                            ))}
                          </span>
                        </Td>
                        {admin && (
                          <Td className="w-0 pr-2">
                            <Menu>
                              <MenuTrigger asChild>
                                <IconButton label={t("shares.actions", { name: s.name })} size="icon-sm">
                                  <MoreHorizontal />
                                </IconButton>
                              </MenuTrigger>
                              <MenuContent>
                                <MenuItem icon={Pencil} onSelect={() => setEditing(s)}>
                                  {t("shares.edit")}
                                </MenuItem>
                                <MenuSeparator />
                                <MenuItem icon={Trash2} danger onSelect={() => setDeleting(s)}>
                                  {t("shares.delete")}
                                </MenuItem>
                              </MenuContent>
                            </Menu>
                          </Td>
                        )}
                      </Tr>
                    );
                  })}
                </tbody>
              </Table>
            </Card>
          )
        }
      </Loaded>

      <Dialog open={editing !== null} onOpenChange={(open) => !open && setEditing(null)}>
        {editing && shares.data && <ShareDialog share={editing === "new" ? undefined : editing} shares={shares.data} onClose={() => setEditing(null)} />}
      </Dialog>

      <ConfirmDialog
        open={deleting !== null}
        onOpenChange={(open) => !open && setDeleting(null)}
        title={t("shares.smb.deleteTitle")}
        confirmLabel={t("shares.smb.deleteConfirm")}
        danger
        requireName={deleting?.name}
        onConfirm={remove}
      >
        {deleting && (
          <>
            <p>{t("shares.smb.deleteBody", { name: deleting.name })}</p>
            <p className="text-[13px] text-muted">{t("shares.smb.deleteKept", { dataset: deleting.dataset })}</p>
          </>
        )}
      </ConfirmDialog>
    </AppSection>
  );
}
