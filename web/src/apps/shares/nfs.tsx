// SPDX-License-Identifier: AGPL-3.0-only

// NFS exports: datasets mounted by Linux machines and hypervisors, by client address. Exports written by hand in
// other files of the host are listed too, read-only.
import { MoreHorizontal, Network, Pencil, Plus, Trash2, X } from "lucide-react";
import { useState } from "react";
import { useTranslation } from "react-i18next";

import { staticNetworks, useDatasets, useNetwork, useNfsExports, write, type NfsExport } from "@/api/client";
import { errorMessage } from "@/lib/format";
import { shareable, useNasRoots } from "@/lib/roots";
import { reportError, useCan, useIsAdmin } from "@/shell/centres";
import { Button, IconButton } from "@/ui/button";
import { FormDialog, formDefaults, type FormSpec } from "@/ui/described-form";
import { Badge, Banner, EmptyState, Skeleton } from "@/ui/feedback";
import { Input, Segmented, Select } from "@/ui/form";
import { Card, Table, Td, Th, Tr } from "@/ui/layout";
import { Loaded } from "@/ui/loaded";
import { ConfirmDialog, Dialog, DialogContent, Menu, MenuContent, MenuItem, MenuSeparator, MenuTrigger, toast } from "@/ui/overlay";
import { AppSection } from "@/ui/app";

type Client = NfsExport["clients"][number];
type Squash = NonNullable<NfsExport["squash"]>;

const ADDRESS = "@address"; // the kind of a client given by address; network ids never start with @

// An IPv4 or IPv6 address, alone or as a network in CIDR form.
const clientOk = /^[0-9A-Fa-f:.]+(\/\d{1,3})?$/;

// The clients are kept in the form as one JSON string each, so the described form can hold them as a list.
const encode = (list: Client[]) => list.map((c) => JSON.stringify(c));
const decode = (list: unknown) => (list as string[]).map((s) => JSON.parse(s) as Client);
const clientValid = (c: Client) => !!c.network || clientOk.test(c.client ?? "");

/** The list of clients: an address or network each, read-write or read-only. */
function ClientList({ value, set, kinds }: { value: Client[]; set: (v: Client[]) => void; kinds: { value: string; label: string }[] }) {
  const { t } = useTranslation();
  const change = (i: number, patch: Partial<Client>) => set(value.map((c, j) => (j === i ? { ...c, ...patch } : c)));
  return (
    <div className="flex flex-col gap-2">
      <ul className="flex flex-col gap-2">
        {value.map((c, i) => (
          <li key={i} className="flex flex-wrap items-center gap-2">
            {kinds.length > 1 && (
              <Select
                label={t("shares.nfs.kindOf", { n: i + 1 })}
                className="w-auto min-w-36"
                value={c.network ?? ADDRESS}
                onValueChange={(k) => change(i, k === ADDRESS ? { network: undefined, client: "" } : { network: k, client: undefined })}
                options={kinds}
              />
            )}
            <div className={c.network ? "hidden" : "min-w-40 flex-1"}>
              <Input
                mono
                aria-label={t("shares.nfs.client", { n: i + 1 })}
                aria-invalid={(!c.network && c.client !== "" && !clientOk.test(c.client ?? "")) || undefined}
                value={c.client}
                onChange={(e) => change(i, { client: e.target.value.trim() })}
                placeholder="192.168.1.0/24"
                autoComplete="off"
                spellCheck={false}
              />
            </div>
            <Segmented<Client["access"]>
              label={t("shares.nfs.accessOf", { n: i + 1 })}
              value={c.access}
              onValueChange={(access) => change(i, { access })}
              options={[
                { value: "rw", label: t("shares.smb.rw") },
                { value: "ro", label: t("shares.smb.ro") },
              ]}
            />
            <IconButton label={t("shares.nfs.removeClient", { n: i + 1 })} size="icon-sm" disabled={value.length === 1} onClick={() => set(value.filter((_, j) => j !== i))}>
              <X />
            </IconButton>
          </li>
        ))}
      </ul>
      <Button size="sm" variant="ghost" className="self-start" onClick={() => set([...value, { client: "", access: "rw" }])}>
        <Plus />
        {t("shares.nfs.addClient")}
      </Button>
    </div>
  );
}

/** The export, described once: the dataset and its clients; how root is mapped is advanced. */
function ExportDialog({ current, taken, onClose }: { current?: NfsExport; taken: string[]; onClose: () => void }) {
  const { t } = useTranslation();
  const datasets = useDatasets();
  const roots = useNasRoots();
  const [error, setError] = useState<string>();
  const network = useNetwork(useCan("network.read"));
  // A client is an address or a static network of the confirmed model; a network the export names is kept.
  const kinds = [{ value: ADDRESS, label: t("shares.nfs.byAddress") }, ...staticNetworks(network.data).map((n) => ({ value: n.id, label: t("shares.nfs.byNetwork", { id: n.id, address: n.address }) }))];
  for (const c of current?.clients ?? []) if (c.network && !kinds.some((k) => k.value === c.network)) kinds.push({ value: c.network, label: c.network });

  const free = (datasets.data ?? []).filter((d) => shareable(d, roots) && !taken.includes(d.name)).map((d) => d.name);
  const spec: FormSpec = {
    fields: [
      ...(current
        ? []
        : [
            {
              key: "dataset",
              level: "basic" as const,
              kind: "select" as const,
              mono: true,
              label: t("shares.dataset"),
              help: t("shares.nfs.datasetHint"),
              placeholder: t("shares.choose"),
              default: free[0] ?? "",
              options: free.map((d) => ({ value: d, label: d })),
              validate: (v: unknown) => (v === "" ? t("shares.noDataset") : undefined),
            },
          ]),
      {
        key: "clients",
        level: "basic",
        kind: "custom",
        label: t("shares.nfs.clients"),
        help: t("shares.nfs.clientsHint"),
        default: encode([{ client: "", access: "rw" }]),
        describe: (v) => t("shares.nfs.clientCount", { count: (v as string[]).length }),
        validate: (v) => (decode(v).every(clientValid) ? undefined : t("shares.nfs.clientInvalid")),
        render: (value, _all, set) => <ClientList value={decode(value)} set={(list) => set(encode(list))} kinds={kinds} />,
      },
      {
        key: "squash",
        level: "advanced",
        kind: "select",
        label: t("shares.nfs.squash"),
        help: t("shares.nfs.squashHelp"),
        default: "root",
        options: (["root", "all", "none"] as const).map((s) => ({ value: s, label: t(`shares.nfs.squashName.${s}`) })),
      },
    ],
    summary: (v) => <p className="text-xs text-muted">{t(`shares.nfs.squashHint.${String(v.squash) as Squash}`)}</p>,
  };
  if (!datasets.data) return <DialogContent size="lg" title={current ? t("shares.nfs.editTitle") : t("shares.nfs.newTitle")}>{<Skeleton className="h-40" />}</DialogContent>;

  return (
    <FormDialog
      spec={spec}
      size="lg"
      title={current ? t("shares.nfs.editTitle") : t("shares.nfs.newTitle")}
      description={current ? <code>{current.dataset}</code> : t("shares.nfs.newLead")}
      submitLabel={t("shares.nfs.save")}
      initial={formDefaults(spec, current ? { squash: current.squash ?? "root", clients: encode(current.clients) } : {})}
      error={error}
      onCancel={onClose}
      onSubmit={async (v) => {
        setError(undefined);
        const dataset = current?.dataset ?? String(v.dataset);
        try {
          // Changing an export needs a fresh confirmation: request() asks for it and sends again.
          await write("/nfs/exports", { method: "PUT", body: { dataset, squash: v.squash as Squash, clients: decode(v.clients) } satisfies NfsExport }, ["nfs", "assistant"]);
          toast({ tone: "ok", title: t("shares.nfs.saved"), description: dataset });
          onClose();
        } catch (e) {
          setError(errorMessage(e));
          throw e;
        }
      }}
    >
      {!current && free.length === 0 && (
        <Banner status="info" title={t("shares.noDataset")}>
          {t("shares.noDatasetBody")}
        </Banner>
      )}
    </FormDialog>
  );
}

export function NfsExports() {
  const { t } = useTranslation();
  const admin = useIsAdmin();
  const nfs = useNfsExports();
  const [editing, setEditing] = useState<NfsExport | "new" | null>(null);
  const [deleting, setDeleting] = useState<NfsExport | null>(null);

  const remove = async () => {
    if (!deleting) return;
    try {
      await write(`/nfs/exports?dataset=${encodeURIComponent(deleting.dataset)}`, { method: "DELETE" }, ["nfs"]);
      toast({ tone: "ok", title: t("shares.nfs.deleted"), description: deleting.dataset });
    } catch (e) {
      reportError(e);
      throw e;
    }
  };

  const add = admin ? (
    <Button variant="primary" onClick={() => setEditing("new")}>
      <Plus />
      {t("shares.nfs.new")}
    </Button>
  ) : null;

  return (
    <AppSection title={t("shares.nfs.title")} description={t("shares.nfs.lead")} action={nfs.data?.exports.length ? add : null}>
      <Loaded query={nfs}>
        {({ exports, external }) => (
          <>
            {exports.length === 0 ? (
              <Card flush>
                <EmptyState icon={Network} title={t("shares.nfs.noneTitle")} action={add ?? <span className="text-xs text-subtle">{t("storage.adminOnly")}</span>}>
                  {t("shares.nfs.noneBody")}
                </EmptyState>
              </Card>
            ) : (
              <Card flush>
                <Table>
                  <thead>
                    <tr>
                      <Th>{t("shares.dataset")}</Th>
                      <Th>{t("shares.nfs.clients")}</Th>
                      <Th>{t("shares.nfs.squash")}</Th>
                      {admin && (
                        <Th>
                          <span className="sr-only">{t("common.actions")}</span>
                        </Th>
                      )}
                    </tr>
                  </thead>
                  <tbody>
                    {exports.map((x) => (
                      <Tr key={x.dataset}>
                        <Td mono>{x.dataset}</Td>
                        <Td className="h-auto py-2">
                          <ul className="flex flex-col gap-1">
                            {x.clients.map((c) => (
                              <li key={c.client ?? `net:${c.network}`} className="flex items-center gap-2">
                                {c.network ? <Badge>{t("shares.nfs.networkBadge", { id: c.network })}</Badge> : <code className="text-xs">{c.client}</code>}
                                <Badge tone={c.access === "rw" ? "accent" : "neutral"}>{t(`shares.smb.${c.access}`)}</Badge>
                              </li>
                            ))}
                          </ul>
                        </Td>
                        <Td className="text-muted">{t(`shares.nfs.squashName.${x.squash ?? "root"}`)}</Td>
                        {admin && (
                          <Td className="w-0 pr-2">
                            <Menu>
                              <MenuTrigger asChild>
                                <IconButton label={t("shares.actions", { name: x.dataset })} size="icon-sm">
                                  <MoreHorizontal />
                                </IconButton>
                              </MenuTrigger>
                              <MenuContent>
                                <MenuItem icon={Pencil} onSelect={() => setEditing(x)}>
                                  {t("shares.edit")}
                                </MenuItem>
                                <MenuSeparator />
                                <MenuItem icon={Trash2} danger onSelect={() => setDeleting(x)}>
                                  {t("shares.delete")}
                                </MenuItem>
                              </MenuContent>
                            </Menu>
                          </Td>
                        )}
                      </Tr>
                    ))}
                  </tbody>
                </Table>
              </Card>
            )}

            {external.length > 0 && (
              <Card flush title={t("shares.nfs.external")} aside={<Badge>{t("shares.nfs.readOnly")}</Badge>}>
                <p className="px-4 pb-2 text-xs text-muted">{t("shares.nfs.externalBody")}</p>
                <Table>
                  <thead>
                    <tr>
                      <Th>{t("shares.nfs.path")}</Th>
                      <Th>{t("shares.nfs.clients")}</Th>
                      <Th>{t("shares.nfs.source")}</Th>
                    </tr>
                  </thead>
                  <tbody>
                    {external.map((x) => (
                      <Tr key={`${x.source}:${x.path}`}>
                        <Td mono>{x.path}</Td>
                        <Td className="h-auto py-2">
                          <ul className="flex flex-col gap-1 font-mono text-xs">
                            {x.clients.map((c) => (
                              <li key={c.client}>
                                {c.client} <span className="text-subtle">({c.options.join(",")})</span>
                              </li>
                            ))}
                          </ul>
                        </Td>
                        <Td mono className="text-muted">{x.source}</Td>
                      </Tr>
                    ))}
                  </tbody>
                </Table>
              </Card>
            )}
          </>
        )}
      </Loaded>

      <Dialog open={editing !== null} onOpenChange={(open) => !open && setEditing(null)}>
        {editing && nfs.data && <ExportDialog current={editing === "new" ? undefined : editing} taken={nfs.data.exports.map((x) => x.dataset)} onClose={() => setEditing(null)} />}
      </Dialog>

      <ConfirmDialog
        open={deleting !== null}
        onOpenChange={(open) => !open && setDeleting(null)}
        title={t("shares.nfs.deleteTitle")}
        confirmLabel={t("shares.nfs.deleteConfirm")}
        danger
        onConfirm={remove}
      >
        {deleting && (
          <>
            <p>{t("shares.nfs.deleteBody", { dataset: deleting.dataset })}</p>
            <p className="text-[13px] text-muted">{t("shares.nfs.deleteKept")}</p>
          </>
        )}
      </ConfirmDialog>
    </AppSection>
  );
}
