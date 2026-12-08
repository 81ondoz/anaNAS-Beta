// SPDX-License-Identifier: AGPL-3.0-only

// The Snapshots app: the history of a dataset on a time rail, and the schedules that keep it filled.
import { CalendarClock, Camera, Copy, FolderOpen, History, MoreHorizontal, Trash2, Undo2 } from "lucide-react";
import { useState } from "react";
import { useTranslation } from "react-i18next";

import { api, ApiError, useDatasets, useShares, useSnapshots, write, type Dataset, type RollbackPreview, type Snapshot } from "@/api/client";
import i18n from "@/i18n";
import { errorMessage, formatBytes } from "@/lib/format";
import { insideRoot, isRoot, useNasRoots } from "@/lib/roots";
import { reportError, useIsAdmin } from "@/shell/centres";
import { setAppIntent, useIntent, openApp } from "@/shell/registry";
import { Button, IconButton } from "@/ui/button";
import { FormDialog, formDefaults, type FormSpec } from "@/ui/described-form";
import { Badge, Banner, EmptyState } from "@/ui/feedback";
import { Field, Select, Switch } from "@/ui/form";
import { Card } from "@/ui/layout";
import { Loaded } from "@/ui/loaded";
import { ConfirmDialog, Dialog, Menu, MenuContent, MenuItem, MenuSeparator, MenuTrigger, toast } from "@/ui/overlay";
import { Timeline, TimelineDay, TimelineItem } from "@/ui/timeline";
import { AppSection, AppSections } from "@/ui/app";

import { Policies } from "./policies";

const snapName = /^[A-Za-z0-9][A-Za-z0-9_.:-]{0,99}$/;
const datasetName = /^[A-Za-z][A-Za-z0-9_.:-]*(\/[A-Za-z0-9][A-Za-z0-9_.:-]*)+$/;
const changed = ["snapshots", "datasets", "pools"];

/** The scheduler names its snapshots ananas-<class>-YYYYMMDD-HHMM; everything else was made by a person or another tool. */
const classOf = (s: Snapshot) => /^ananas-(hourly|daily|weekly|monthly)-\d{8}-\d{4}$/.exec(s.snapshot)?.[1] ?? "manual";

const pad = (n: number) => String(n).padStart(2, "0");
const stamp = (d = new Date()) => `${d.getFullYear()}${pad(d.getMonth() + 1)}${pad(d.getDate())}-${pad(d.getHours())}${pad(d.getMinutes())}`;
const when = (s: Snapshot) => new Date(s.created * 1000);
const fullDate = (d: Date) => d.toLocaleString(i18n.language, { dateStyle: "long", timeStyle: "short" });

/** "Today", "Yesterday", or the date in full. */
function dayLabel(d: Date): string {
  const start = (x: Date) => new Date(x.getFullYear(), x.getMonth(), x.getDate()).getTime();
  const days = Math.round((start(d) - start(new Date())) / 86_400_000);
  if (days >= -1) return new Intl.RelativeTimeFormat(i18n.language, { numeric: "auto" }).format(days, "day");
  return d.toLocaleDateString(i18n.language, { weekday: "long", day: "numeric", month: "long", year: "numeric" });
}

/** A snapshot taken by hand, described once: the dataset and the name; "the datasets inside" is advanced. */
function TakeDialog({ datasets, initial, onClose }: { datasets: Dataset[]; initial: string; onClose: () => void }) {
  const { t } = useTranslation();
  const [error, setError] = useState<string>();
  const spec: FormSpec = {
    fields: [
      {
        key: "dataset",
        level: "basic",
        kind: "select",
        mono: true,
        label: t("snapshots.dataset"),
        help: t("snapshots.take.datasetHelp"),
        default: initial,
        options: datasets.map((d) => ({ value: d.name, label: d.name })),
      },
      {
        key: "name",
        level: "basic",
        kind: "text",
        mono: true,
        label: t("snapshots.take.name"),
        help: t("snapshots.take.nameHint"),
        example: "before-upgrade",
        default: `manual-${stamp()}`,
        validate: (v) => (snapName.test(String(v)) ? undefined : t("snapshots.take.nameInvalid")),
      },
      { key: "recursive", level: "advanced", kind: "switch", label: t("snapshots.take.recursive"), help: t("snapshots.take.recursiveHint"), default: false },
    ],
  };
  const [start] = useState(() => formDefaults(spec));
  return (
    <FormDialog
      spec={spec}
      title={t("snapshots.take.title")}
      description={t("snapshots.take.lead")}
      submitLabel={t("snapshots.take.submit")}
      initial={start}
      error={error}
      onCancel={onClose}
      onSubmit={async (v) => {
        setError(undefined);
        try {
          await write("/snapshots", { body: { dataset: v.dataset, name: v.name, recursive: v.recursive === true } }, changed);
          toast({ tone: "ok", title: t("snapshots.take.done"), description: `${String(v.dataset)}@${String(v.name)}` });
          onClose();
        } catch (e) {
          setError(errorMessage(e));
          throw e;
        }
      }}
    />
  );
}

/** A clone of a snapshot as a new dataset beside it, in a NAS root of the same pool. */
function CloneDialog({ snapshot, datasets, onClose }: { snapshot: Snapshot; datasets: Dataset[]; onClose: () => void }) {
  const { t } = useTranslation();
  const roots = useNasRoots();
  const [error, setError] = useState<string>();
  const pool = snapshot.dataset.split("/")[0]!;
  // A snapshot of a root clones beside its children, inside that root.
  const base = isRoot(snapshot.dataset, roots) ? `${snapshot.dataset}/${snapshot.dataset.split("/").at(-1)}` : snapshot.dataset;
  const spec: FormSpec = {
    fields: [
      {
        key: "target",
        level: "basic",
        kind: "text",
        mono: true,
        label: t("snapshots.clone.target"),
        help: t("snapshots.clone.targetHint", { pool }),
        example: `${pool}/photos-restored`,
        default: `${base}-${snapshot.snapshot}`.slice(0, 200),
        validate: (v) => {
          const target = String(v);
          if (!target.startsWith(`${pool}/`) || !insideRoot(target, roots)) return t("snapshots.clone.samePool", { pool });
          if (!datasetName.test(target)) return t("snapshots.clone.invalid");
          if (datasets.some((d) => d.name === target)) return t("snapshots.clone.taken");
          return undefined;
        },
      },
    ],
  };
  const [start] = useState(() => formDefaults(spec));
  return (
    <FormDialog
      spec={spec}
      title={t("snapshots.clone.title")}
      description={<code className="break-all">{snapshot.name}</code>}
      submitLabel={t("snapshots.clone.submit")}
      initial={start}
      error={error}
      onCancel={onClose}
      onSubmit={async (v) => {
        setError(undefined);
        const target = String(v.target);
        try {
          await write("/snapshots/clone", { body: { snapshot: snapshot.name, target } }, changed);
          toast({ tone: "ok", title: t("snapshots.clone.done"), description: target, action: { label: t("snapshots.clone.open"), onClick: () => openApp("storage") } });
          onClose();
        } catch (e) {
          setError(errorMessage(e));
          throw e;
        }
      }}
    >
      <p className="text-[13px] text-muted">{t("snapshots.clone.lead", { date: fullDate(when(snapshot)) })}</p>
    </FormDialog>
  );
}

const loadRollback = (snapshot: string) => api<RollbackPreview>(`/snapshots/rollback-preview?snapshot=${encodeURIComponent(snapshot)}`);

function TimelineSection() {
  const { t } = useTranslation();
  const admin = useIsAdmin();
  const datasets = useDatasets();
  const [picked, setPicked] = useState<string | null>(null);
  const [recursive, setRecursive] = useState(true);
  const dataset = picked ?? datasets.data?.[0]?.name ?? null;
  const snapshots = useSnapshots(dataset, recursive);

  const [taking, setTaking] = useState(false);
  const shares = useShares();
  // A snapshot is browsed in the Files app through the share of its dataset (.zfs/snapshot/<name>).
  const shareOf = (ds: string) => shares.data?.find((x) => x.dataset === ds)?.name;
  const browse = (snap: Snapshot) => {
    setAppIntent("files", { share: shareOf(snap.dataset), path: `.zfs/snapshot/${snap.snapshot}` });
    openApp("files");
  };
  const [cloning, setCloning] = useState<Snapshot | null>(null);
  const [deleting, setDeleting] = useState<Snapshot | null>(null);
  const [rollback, setRollback] = useState<{ snapshot: Snapshot; preview: RollbackPreview } | null>(null);

  const destroy = async () => {
    if (!deleting) return;
    try {
      await write("/snapshots/destroy", { body: { snapshot: deleting.name, confirm_name: deleting.name } }, changed);
      toast({ tone: "ok", title: t("snapshots.delete.done"), description: deleting.name });
    } catch (e) {
      reportError(e);
      throw e;
    }
  };

  const rollBack = async () => {
    if (!rollback) return;
    const name = rollback.snapshot.name;
    try {
      await write("/snapshots/rollback", { body: { snapshot: name, confirm_name: name, seen_newer: rollback.preview.newer } }, changed);
      toast({ tone: "ok", title: t("snapshots.rollback.done", { dataset: rollback.snapshot.dataset }), description: name });
    } catch (e) {
      if (e instanceof ApiError && e.code === "changed") {
        // Snapshots were taken or removed since the list was shown: show the new list and ask again.
        const preview = await loadRollback(name).catch(() => rollback.preview);
        setRollback({ snapshot: rollback.snapshot, preview });
        toast({ tone: "warn", title: t("errors.changed") });
      } else reportError(e);
      throw e;
    }
  };

  const take = admin && dataset ? (
    <Button variant="primary" onClick={() => setTaking(true)}>
      <Camera />
      {t("snapshots.take.button")}
    </Button>
  ) : null;

  return (
    <AppSection title={t("snapshots.timeline.title")} description={t("snapshots.timeline.lead")} action={take}>
      <Loaded query={datasets}>
        {(list) =>
          list.length === 0 || !dataset ? (
            <Card flush>
              <EmptyState icon={History} title={t("snapshots.timeline.noDataset")} action={<span className="text-xs text-subtle">{t("snapshots.timeline.noDatasetBody")}</span>} />
            </Card>
          ) : (
            <>
              <div className="flex flex-wrap items-end gap-x-6 gap-y-3">
                <Field label={t("snapshots.dataset")} className="w-full max-w-xs">
                  <Select value={dataset} onValueChange={setPicked} options={list.map((d) => ({ value: d.name, label: d.name }))} />
                </Field>
                <Switch className="pb-2" label={t("snapshots.timeline.recursive")} checked={recursive} onCheckedChange={setRecursive} />
              </div>
              <Loaded query={snapshots}>
                {(snaps) => {
                  if (snaps.length === 0)
                    return (
                      <Card flush>
                        <EmptyState icon={Camera} title={t("snapshots.timeline.none")} action={take ?? <span className="text-xs text-subtle">{t("storage.adminOnly")}</span>}>
                          {t("snapshots.timeline.noneBody")}
                        </EmptyState>
                      </Card>
                    );
                  // The API lists in creation order; the rail shows the newest first, grouped by local day.
                  const days: { label: string; items: Snapshot[] }[] = [];
                  for (const s of [...snaps].reverse()) {
                    const label = dayLabel(when(s));
                    if (days.at(-1)?.label === label) days.at(-1)!.items.push(s);
                    else days.push({ label, items: [s] });
                  }
                  return (
                    <Timeline label={t("snapshots.timeline.label", { dataset })}>
                      {days.map((day) => (
                        <TimelineDay key={day.label} label={day.label} aside={t("snapshots.timeline.count", { count: day.items.length })}>
                          {day.items.map((s) => {
                            const cls = classOf(s);
                            return (
                              <TimelineItem
                                key={s.name}
                                time={when(s).toLocaleTimeString(i18n.language, { hour: "2-digit", minute: "2-digit" })}
                                tone={cls === "manual" ? "neutral" : "accent"}
                                title={<code title={s.name}>{s.snapshot}</code>}
                                badge={<Badge tone={cls === "manual" ? "neutral" : "accent"}>{t(`snapshots.class.${cls}`)}</Badge>}
                                action={
                                  admin && (
                                    <Menu>
                                      <MenuTrigger asChild>
                                        <IconButton label={t("snapshots.actions", { name: s.name })} size="icon-sm">
                                          <MoreHorizontal />
                                        </IconButton>
                                      </MenuTrigger>
                                      <MenuContent>
                                        <MenuItem icon={Undo2} onSelect={() => void loadRollback(s.name).then((preview) => setRollback({ snapshot: s, preview }), reportError)}>
                                          {t("snapshots.rollback.menu")}
                                        </MenuItem>
                                        <MenuItem icon={FolderOpen} disabled={!shareOf(s.dataset)} onSelect={() => browse(s)}>
                                          {t(shareOf(s.dataset) ? "snapshots.browse" : "snapshots.browseNoShare")}
                                        </MenuItem>
                                        <MenuItem icon={Copy} onSelect={() => setCloning(s)}>
                                          {t("snapshots.clone.menu")}
                                        </MenuItem>
                                        <MenuSeparator />
                                        <MenuItem icon={Trash2} danger onSelect={() => setDeleting(s)}>
                                          {t("snapshots.delete.menu")}
                                        </MenuItem>
                                      </MenuContent>
                                    </Menu>
                                  )
                                }
                              >
                                {(recursive || s.dataset !== dataset) && <code>{s.dataset}</code>}
                                <span className="tabular" title={t("snapshots.usedTitle")}>
                                  {t("snapshots.used", { size: formatBytes(s.used_bytes) })}
                                </span>
                                {s.holds > 0 && <Badge title={t("snapshots.heldTitle")}>{t("snapshots.held")}</Badge>}
                              </TimelineItem>
                            );
                          })}
                        </TimelineDay>
                      ))}
                    </Timeline>
                  );
                }}
              </Loaded>
            </>
          )
        }
      </Loaded>

      <Dialog open={taking} onOpenChange={setTaking}>
        {taking && dataset && datasets.data && <TakeDialog datasets={datasets.data} initial={dataset} onClose={() => setTaking(false)} />}
      </Dialog>
      <Dialog open={cloning !== null} onOpenChange={(open) => !open && setCloning(null)}>
        {cloning && <CloneDialog snapshot={cloning} datasets={datasets.data ?? []} onClose={() => setCloning(null)} />}
      </Dialog>

      <ConfirmDialog
        open={deleting !== null}
        onOpenChange={(open) => !open && setDeleting(null)}
        title={t("snapshots.delete.title")}
        confirmLabel={t("snapshots.delete.confirm")}
        danger
        requireName={deleting?.name}
        onConfirm={destroy}
      >
        {deleting && (
          <>
            <p>{t("snapshots.delete.body", { date: fullDate(when(deleting)), dataset: deleting.dataset })}</p>
            <p className="text-[13px] text-muted">{t("snapshots.delete.note", { size: formatBytes(deleting.used_bytes) })}</p>
          </>
        )}
      </ConfirmDialog>

      <ConfirmDialog
        open={rollback !== null}
        onOpenChange={(open) => !open && setRollback(null)}
        title={t("snapshots.rollback.title", { dataset: rollback?.snapshot.dataset })}
        confirmLabel={t("snapshots.rollback.confirm")}
        danger
        requireName={rollback?.snapshot.name}
        onConfirm={rollBack}
      >
        {rollback && (
          <>
            <p>{t("snapshots.rollback.body", { dataset: rollback.snapshot.dataset, date: fullDate(when(rollback.snapshot)) })}</p>
            <ul className="flex list-disc flex-col gap-2 pl-5 text-[13px]">
              <li>{t("snapshots.rollback.lost")}</li>
              <li>
                {rollback.preview.newer.length === 0 ? (
                  t("snapshots.rollback.noNewer")
                ) : (
                  <>
                    <span className="font-medium text-crit-text">{t("snapshots.rollback.newer", { count: rollback.preview.newer.length })}</span>
                    <ul className="mt-1 max-h-32 overflow-auto rounded-md bg-sunken px-2.5 py-1.5 font-mono text-xs leading-5 break-all text-fg" aria-label={t("snapshots.rollback.newerLabel")}>
                      {rollback.preview.newer.map((n) => (
                        <li key={n}>{n}</li>
                      ))}
                    </ul>
                  </>
                )}
              </li>
              <li>{t("snapshots.rollback.noSafety")}</li>
            </ul>
            <Banner status="info" title={t("snapshots.rollback.cloneTitle")}>
              <p>{t("snapshots.rollback.cloneBody")}</p>
              <Button
                size="sm"
                className="mt-2"
                onClick={() => {
                  setCloning(rollback.snapshot);
                  setRollback(null);
                }}
              >
                <Copy />
                {t("snapshots.rollback.cloneInstead")}
              </Button>
            </Banner>
          </>
        )}
      </ConfirmDialog>
    </AppSection>
  );
}

type Section = "timeline" | "schedules";

export default function Snapshots() {
  const { t } = useTranslation();
  const [section, setSection] = useState<Section>("timeline");
  useIntent("snapshots", ["new-policy"], () => setSection("schedules"), false);
  return (
    <AppSections<Section>
      label={t("snapshots.sections")}
      value={section}
      onChange={setSection}
      sections={[
        { id: "timeline", label: t("snapshots.timeline.title"), icon: History },
        { id: "schedules", label: t("snapshots.policy.title"), icon: CalendarClock },
      ]}
    >
      {section === "timeline" ? <TimelineSection /> : <Policies />}
    </AppSections>
  );
}
