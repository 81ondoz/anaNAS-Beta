// SPDX-License-Identifier: AGPL-3.0-only

// Datasets: the folders of a pool that carry their own settings (compression, quota) and their own snapshots.
import { FolderTree, MoreHorizontal, Pencil, Plus, Trash2 } from "lucide-react";
import { useState } from "react";
import { useTranslation } from "react-i18next";

import { api, ApiError, useDatasets, write, type Dataset, type DatasetProps, type DestroyPreview } from "@/api/client";
import { errorMessage, formatBytes, formatNumber } from "@/lib/format";
import { isRoot, parentable, useNasRoots } from "@/lib/roots";
import { reportError, useIsAdmin } from "@/shell/centres";
import { useIntent } from "@/shell/registry";
import { Button, IconButton } from "@/ui/button";
import { FormDialog, formDefaults, type FormField, type FormSpec } from "@/ui/described-form";
import { Badge, Banner, EmptyState } from "@/ui/feedback";
import { Card, Table, Td, Th, Tr } from "@/ui/layout";
import { Loaded } from "@/ui/loaded";
import { ConfirmDialog, Dialog, Menu, MenuContent, MenuItem, MenuSeparator, MenuTrigger, toast } from "@/ui/overlay";
import { AppSection } from "@/ui/app";

const GIB = 2 ** 30;
const recordSizes = ["4K", "8K", "16K", "32K", "64K", "128K", "256K", "512K", "1M"];
const segment = /^[A-Za-z0-9][A-Za-z0-9_.:-]*$/;
const none = (bytes: number | null) => !bytes;
const gib = (bytes: number | null) => (bytes ? String(Math.round((bytes / GIB) * 100) / 100) : "");
const toBytes = (text: string) => Math.round((Number(text.replace(",", ".")) || 0) * GIB);

/**
 * The dataset, described once. A create asks the parent, the name and the quota; compression, record
 * size, access times, the other limits are advanced. In an edit a setting left on "keep" is not sent, so it is not
 * touched, and a limit at its stored value is not sent either.
 */
function useDatasetSpec(datasets: Dataset[], roots: string[] | undefined, dataset?: Dataset): FormSpec {
  const { t } = useTranslation();
  const start = dataset ? "keep" : "inherit";
  const first = dataset
    ? [
        { value: "keep", label: t("storage.dataset.keep") },
        { value: "inherit", label: t("storage.dataset.inherit") },
      ]
    : [{ value: "inherit", label: t("storage.dataset.inherit") }];
  const parents = datasets.filter((d) => parentable(d, roots));
  const sizeError = (v: unknown) => (v !== "" && !(Number(String(v).replace(",", ".")) >= 0) ? t("storage.dataset.sizeInvalid") : undefined);
  const size = (key: string, level: "basic" | "advanced", current: number | null | undefined): FormField => ({
    key,
    level,
    kind: "text",
    label: t(`storage.dataset.${key}`),
    help: t(`storage.dataset.${key}Hint`),
    example: "500",
    placeholder: t("storage.dataset.noLimitGib"),
    default: gib(current ?? null),
    describe: (v) => (v === "" ? t("storage.dataset.noLimit") : `${String(v)} GiB`),
    validate: sizeError,
  });
  return {
    steps: dataset ? undefined : [{ id: "where", title: t("storage.dataset.stepWhere"), description: t("storage.dataset.stepWhereLead") }, { id: "limits", title: t("storage.dataset.stepLimits") }],
    fields: [
      ...(dataset
        ? []
        : ([
            {
              key: "parent",
              level: "basic",
              kind: "select",
              step: "where",
              mono: true,
              label: t("storage.dataset.parent"),
              help: t("storage.dataset.parentHint"),
              default: parents[0]?.name ?? "",
              options: parents.map((d) => ({ value: d.name, label: d.name })),
              validate: (v) => (v === "" ? t("storage.dataset.parentNone") : undefined),
            },
            {
              key: "name",
              level: "basic",
              kind: "text",
              step: "where",
              mono: true,
              label: t("storage.dataset.name"),
              help: t("storage.dataset.nameHint"),
              example: "photos",
              default: "",
              validate: (v, all) =>
                v === ""
                  ? t("storage.dataset.nameNeeded")
                  : !segment.test(String(v))
                    ? t("storage.dataset.nameInvalid")
                    : datasets.some((d) => d.name === `${String(all.parent)}/${String(v)}`)
                      ? t("storage.dataset.nameTaken")
                      : undefined,
            },
          ] satisfies FormField[])),
      { ...size("quota", "basic", dataset?.quota_bytes), step: "limits" },
      {
        key: "compression",
        level: "advanced",
        kind: "select",
        label: t("storage.dataset.compression"),
        help: t("storage.dataset.compressionHint"),
        default: start,
        options: [...first, { value: "lz4", label: t("storage.dataset.lz4") }, { value: "zstd", label: t("storage.dataset.zstd") }, { value: "off", label: t("storage.dataset.off") }],
      },
      {
        key: "recordsize",
        level: "advanced",
        kind: "select",
        label: t("storage.dataset.recordsize"),
        help: t("storage.dataset.recordsizeHint"),
        default: start,
        options: [...first, ...recordSizes.map((r) => ({ value: r, label: r }))],
      },
      {
        key: "atime",
        level: "advanced",
        kind: "select",
        label: t("storage.dataset.atime"),
        help: t("storage.dataset.atimeHint"),
        default: start,
        options: [...first, { value: "off", label: t("storage.dataset.atimeOff") }, { value: "on", label: t("storage.dataset.atimeOn") }],
      },
      size("refquota", "advanced", dataset?.refquota_bytes),
      size("reservation", "advanced", dataset?.reservation_bytes),
    ],
  };
}

/** Create (dataset undefined) or edit. */
function DatasetDialog({ datasets, dataset, onClose }: { datasets: Dataset[]; dataset?: Dataset; onClose: () => void }) {
  const { t } = useTranslation();
  const roots = useNasRoots();
  const spec = useDatasetSpec(datasets, roots, dataset);
  const [initial] = useState(() => formDefaults(spec));
  const [error, setError] = useState<string>();
  const start = dataset ? "keep" : "inherit";

  return (
    <FormDialog
      spec={spec}
      title={dataset ? t("storage.dataset.editTitle") : t("storage.dataset.newTitle")}
      description={dataset ? <code>{dataset.name}</code> : t("storage.dataset.newLead")}
      submitLabel={dataset ? t("common.save") : t("storage.dataset.createSubmit")}
      initial={initial}
      error={error}
      onCancel={onClose}
      onSubmit={async (v) => {
        setError(undefined);
        const full = dataset?.name ?? `${String(v.parent)}/${String(v.name)}`;
        const properties: DatasetProps = {};
        for (const key of ["compression", "recordsize", "atime"] as const) if (v[key] !== start) properties[key] = String(v[key]);
        const sizes = { quota_bytes: v.quota, refquota_bytes: v.refquota, reservation_bytes: v.reservation } as const;
        for (const key of Object.keys(sizes) as (keyof typeof sizes)[]) {
          const bytes = toBytes(String(sizes[key]));
          if (bytes !== (dataset?.[key] ?? 0)) properties[key] = bytes;
        }
        try {
          await write("/storage/datasets", { method: dataset ? "PATCH" : "POST", body: { name: full, properties } }, ["datasets", "pools", "assistant"]);
          toast({ tone: "ok", title: t(dataset ? "storage.dataset.saved" : "storage.dataset.created"), description: full });
          onClose();
        } catch (e) {
          setError(errorMessage(e));
          throw e;
        }
      }}
    />
  );
}

const loadPreview = (name: string) => api<DestroyPreview>(`/storage/datasets/destroy-preview?name=${encodeURIComponent(name)}`);

export function Datasets() {
  const { t } = useTranslation();
  const admin = useIsAdmin();
  const datasets = useDatasets();
  const roots = useNasRoots();
  const [editing, setEditing] = useState<Dataset | "new" | null>(null);
  useIntent("storage", ["new-dataset"], () => setEditing("new"));
  const [doomed, setDoomed] = useState<DestroyPreview | null>(null);

  const destroy = async () => {
    if (!doomed) return;
    try {
      await write(
        "/storage/datasets/destroy",
        { body: { name: doomed.name, confirm_name: doomed.name, recursive: doomed.children.length > 0 || doomed.snapshots > 0, seen: { children: doomed.children, snapshots: doomed.snapshots } } },
        ["datasets", "pools", "snapshots", "policies"],
      );
      toast({ tone: "ok", title: t("storage.dataset.destroyed"), description: doomed.name });
    } catch (e) {
      if (e instanceof ApiError && e.code === "changed") {
        // What the user confirmed is no longer what would be destroyed: show the new impact and ask again.
        setDoomed(await loadPreview(doomed.name).catch(() => doomed));
        toast({ tone: "warn", title: t("errors.changed") });
      } else if (e instanceof ApiError && e.code === "in_use") {
        // A share or an export was made on it meanwhile: the new preview names it.
        setDoomed(await loadPreview(doomed.name).catch(() => doomed));
        reportError(e);
      } else reportError(e);
      throw e;
    }
  };

  const add = admin ? (
    <Button variant="primary" onClick={() => setEditing("new")}>
      <Plus />
      {t("storage.dataset.new")}
    </Button>
  ) : null;

  return (
    <AppSection title={t("storage.dataset.title")} description={t("storage.dataset.lead")} action={datasets.data?.length ? add : null}>
      <Loaded query={datasets}>
        {(list) =>
          list.length === 0 ? (
            <Card flush>
              <EmptyState icon={FolderTree} title={t("storage.dataset.none")} action={add ?? <span className="text-xs text-subtle">{t("storage.adminOnly")}</span>}>
                {t("storage.dataset.noneBody")}
              </EmptyState>
            </Card>
          ) : (
            <Card flush>
              <Table>
                <thead>
                  <tr>
                    <Th>{t("storage.dataset.name")}</Th>
                    <Th numeric>{t("storage.dataset.used")}</Th>
                    <Th numeric>{t("storage.dataset.available")}</Th>
                    <Th numeric>{t("storage.dataset.quota")}</Th>
                    <Th>{t("storage.dataset.compression")}</Th>
                    <Th>{t("storage.dataset.mountpoint")}</Th>
                    {admin && (
                      <Th>
                        <span className="sr-only">{t("common.actions")}</span>
                      </Th>
                    )}
                  </tr>
                </thead>
                <tbody>
                  {list.map((d) => {
                    const parts = d.name.split("/");
                    const pool = parts.length === 1;
                    const root = isRoot(d.name, roots);
                    return (
                      <Tr key={d.name}>
                        <Td>
                          <span className="flex items-center gap-2" style={{ paddingLeft: (parts.length - 1) * 18 }} title={d.name}>
                            <code className={root ? "text-[13px] font-semibold" : "text-xs"}>{parts.at(-1)}</code>
                            {pool ? <Badge>{t("storage.dataset.pool")}</Badge> : root && <Badge tone="accent">{t("storage.dataset.nasRoot")}</Badge>}
                            {d.type === "volume" && <Badge>{t("storage.dataset.volume")}</Badge>}
                            {d.origin && <Badge tone="accent">{t("storage.dataset.clone")}</Badge>}
                          </span>
                        </Td>
                        <Td numeric>{formatBytes(d.used_bytes)}</Td>
                        <Td numeric className="text-muted">{formatBytes(d.available_bytes)}</Td>
                        <Td numeric className={none(d.quota_bytes) ? "text-subtle" : undefined}>{none(d.quota_bytes) ? "—" : formatBytes(d.quota_bytes!)}</Td>
                        <Td className="text-muted">
                          {d.compression} · {formatNumber(d.compress_ratio, 2)}×
                        </Td>
                        <Td mono className="text-muted">{d.mountpoint ?? "—"}</Td>
                        {admin && (
                          <Td className="w-0 pr-2">
                            <Menu>
                              <MenuTrigger asChild>
                                <IconButton label={t("storage.dataset.actions", { name: d.name })} size="icon-sm">
                                  <MoreHorizontal />
                                </IconButton>
                              </MenuTrigger>
                              <MenuContent>
                                <MenuItem icon={Pencil} onSelect={() => setEditing(d)}>
                                  {t("storage.dataset.edit")}
                                </MenuItem>
                                {!root && (
                                  <>
                                    <MenuSeparator />
                                    <MenuItem icon={Trash2} danger onSelect={() => void loadPreview(d.name).then(setDoomed, reportError)}>
                                      {t("storage.dataset.destroy")}
                                    </MenuItem>
                                  </>
                                )}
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
        {editing && datasets.data && <DatasetDialog datasets={datasets.data} dataset={editing === "new" ? undefined : editing} onClose={() => setEditing(null)} />}
      </Dialog>

      <ConfirmDialog
        open={doomed !== null}
        onOpenChange={(open) => !open && setDoomed(null)}
        title={t("storage.dataset.destroyTitle")}
        confirmLabel={t("storage.dataset.destroyConfirm")}
        danger
        requireName={doomed?.name}
        blocked={!!doomed && doomed.shares.length + doomed.exports.length > 0}
        onConfirm={destroy}
      >
        {doomed && (
          <>
            <p>{t("storage.dataset.destroyBody", { name: doomed.name, used: formatBytes(doomed.used_bytes) })}</p>
            {(doomed.children.length > 0 || doomed.snapshots > 0) && (
              <div>
                <p className="font-medium">{t("storage.dataset.destroyAlso")}</p>
                <ul className="mt-1 list-disc pl-5 text-[13px]">
                  {doomed.snapshots > 0 && <li>{t("storage.dataset.destroySnapshots", { count: doomed.snapshots })}</li>}
                  {doomed.children.length > 0 && (
                    <li>
                      {t("storage.dataset.destroyChildren", { count: doomed.children.length })}
                      <ul className="mt-1 max-h-32 overflow-auto font-mono text-xs leading-5 text-muted">
                        {doomed.children.map((c) => (
                          <li key={c}>{c}</li>
                        ))}
                      </ul>
                    </li>
                  )}
                </ul>
              </div>
            )}
            {doomed.shares.length + doomed.exports.length > 0 ? (
              <Banner status="crit" title={t("storage.dataset.destroyBlocked")}>
                <p>{t("storage.dataset.destroyBlockedBody")}</p>
                <ul aria-label={t("storage.dataset.destroyBlockers")} className="mt-1.5 list-disc pl-5">
                  {doomed.shares.map((s) => (
                    <li key={"s" + s}>{t("storage.dataset.destroyShare", { name: s })}</li>
                  ))}
                  {doomed.exports.map((x) => (
                    <li key={"x" + x}>{t("storage.dataset.destroyExport", { dataset: x })}</li>
                  ))}
                </ul>
              </Banner>
            ) : doomed.shared && (
              <Banner status="crit" title={t("storage.dataset.destroyShared")}>
                {t("storage.dataset.destroySharedBody")}
              </Banner>
            )}
            <p className="text-[13px] text-muted">{t("storage.dataset.destroyFinal")}</p>
          </>
        )}
      </ConfirmDialog>
    </AppSection>
  );
}
