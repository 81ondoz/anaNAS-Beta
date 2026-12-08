// SPDX-License-Identifier: AGPL-3.0-only

// The sync tasks: the wizard (one FormSpec), the dry-run preview that must come before a run, the
// conflicts queue of a two-way task, the choice after a rollback, and the log of each run (the job's log).
import { AlertTriangle, ArrowDownToLine, ArrowLeftRight, ArrowUpFromLine, Eye, FileText, FolderOpen, MoreHorizontal, Pencil, Play, Plus, RefreshCw, Square, Trash2 } from "lucide-react";
import { useState } from "react";
import type { TFunction } from "i18next";
import { useTranslation } from "react-i18next";

import { ApiError, useDatasets, useJob, useSession, useShares, type Job } from "@/api/client";
import { join, parentOf, useFolder } from "@/apps/files/api";
import { errorMessage, relativeTime } from "@/lib/format";
import { isActive, JobDialog, reportError } from "@/shell/centres";
import { setAppIntent, openApp } from "@/shell/registry";
import { Button, IconButton } from "@/ui/button";
import { FormDialog, formDefaults, type FormField, type FormSpec, type FormValues } from "@/ui/described-form";
import { Badge, Banner, EmptyState, Progress, Skeleton, StatusBadge, type Status } from "@/ui/feedback";
import { Field, Select } from "@/ui/form";
import { Table, Td, Th, Tr } from "@/ui/layout";
import { Loaded } from "@/ui/loaded";
import { ConfirmDialog, Dialog, DialogContent, Menu, MenuContent, MenuItem, MenuSeparator, MenuTrigger, Popover, PopoverContent, PopoverTrigger, toast, Tooltip } from "@/ui/overlay";
import { AppSection } from "@/ui/app";
import { Heading } from "@/ui/heading";

import { cloud, folderList, slug, taskJob, useConflicts, useRemotes, useTasks, type Remote, type RunResult, type Task, type TaskSpec } from "./api";

const modeIcon = { push: ArrowUpFromLine, pull: ArrowDownToLine, bisync: ArrowLeftRight };
const SCHEDULES = ["0", "15", "60", "360", "1440", "10080"];
const badFolder = (v: string) => v.startsWith("/") || v.length > 4096 || (v !== "" && v.split("/").some((c) => c === "" || c === "." || c === ".."));
const BW = /^((((Mon|Tue|Wed|Thu|Fri|Sat|Sun)-)?\d{2}:\d{2}),)?(off|\d+(\.\d+)?[BKMGTP]?(:\d+(\.\d+)?[BKMGTP]?)?)$/i;
const intIn = (v: unknown, min: number, max: number) => /^\d+$/.test(String(v)) && Number(v) >= min && Number(v) <= max;

/** Folders of a dataset, browsed through its share (the Files app's listing); `onPick` gets the folder chosen. */
function FolderPicker({ share, value, onPick, label }: { share?: string; value: string; onPick: (path: string) => void; label: string }) {
  const { t } = useTranslation();
  const [open, setOpen] = useState(false);
  const [dir, setDir] = useState(value);
  const folder = useFolder(open && share ? share : null, dir);
  const button = (
    <IconButton label={label} variant="secondary" disabled={!share}>
      <FolderOpen />
    </IconButton>
  );
  if (!share) return <Tooltip content={t("cloudsync.picker.noShare")}>{<span>{button}</span>}</Tooltip>;
  return (
    <Popover
      open={open}
      onOpenChange={(o) => {
        setOpen(o);
        if (o) setDir(badFolder(value) ? "" : value);
      }}
    >
      <PopoverTrigger asChild>{button}</PopoverTrigger>
      <PopoverContent className="w-72 p-2">
        <div className="mb-1 flex items-center justify-between gap-2 px-1">
          <code className="truncate text-xs text-muted">/{dir}</code>
          {dir !== "" && (
            <Button size="sm" variant="ghost" onClick={() => setDir(parentOf(dir))}>
              {t("cloudsync.picker.up")}
            </Button>
          )}
        </div>
        <ul className="max-h-56 overflow-auto" aria-label={t("cloudsync.picker.folders")}>
          {folder.isLoading && <Skeleton className="h-16" />}
          {folder.isError && <li className="px-2 py-1 text-xs text-crit-text">{errorMessage(folder.error)}</li>}
          {folder.data?.entries
            .filter((e) => e.type === "dir" && !(dir === "" && e.name.startsWith(".")))
            .map((e) => (
              <li key={e.name}>
                <button type="button" className="w-full truncate rounded px-2 py-1 text-left text-[13px] hover:bg-hover" onClick={() => setDir(join(dir, e.name))}>
                  {e.name}
                </button>
              </li>
            ))}
          {folder.data && !folder.data.entries.some((e) => e.type === "dir") && <li className="px-2 py-1 text-xs text-subtle">{t("cloudsync.picker.none")}</li>}
        </ul>
        <Button
          size="sm"
          variant="primary"
          className="mt-2 w-full"
          onClick={() => {
            onPick(dir);
            setOpen(false);
          }}
        >
          {t("cloudsync.picker.choose", { path: `/${dir}` })}
        </Button>
      </PopoverContent>
    </Popover>
  );
}

const shareFor = (shares: { name?: string; dataset: string }[] | undefined, dataset: string) => shares?.find((s) => s.dataset === dataset)?.name;

/** The task wizard. A new task may be a one-way pair (default): two tasks, upload and download. */
function useTaskSpec(task: Task | undefined, remotes: Remote[], datasets: string[], shareOf: (ds: string) => string | undefined, username: string): FormSpec {
  const { t } = useTranslation();
  const remoteOf = (v: FormValues) => remotes.find((r) => r.id === v.remote);
  const dir = (v: FormValues) => String(v.direction);
  const has = (...d: string[]) => (v: FormValues) => d.includes(dir(v));
  const folder = (key: string, label: string, help: string, dflt: string, extra: Partial<FormField> = {}): FormField => ({
    key,
    level: "basic",
    kind: "text",
    mono: true,
    step: "where",
    label,
    help,
    placeholder: t("cloudsync.form.root"),
    default: dflt,
    validate: (v) => (badFolder(String(v)) ? t("cloudsync.form.folderInvalid") : undefined),
    ...extra,
  });
  const listPicker = (v: string, all: FormValues, set: (s: string) => void) => (
    <FolderPicker share={shareOf(String(all.dataset))} value="" label={t("cloudsync.picker.add")} onPick={(p) => p && set([...folderList(v), p].join(", "))} />
  );
  const directions = (task ? ["push", "pull", "bisync"] : ["pair", "push", "pull", "bisync"]).map((d) => ({ value: d, label: t(`cloudsync.mode.${d}`) }));
  const schedules = [...SCHEDULES, ...(task && !SCHEDULES.includes(String(task.schedule_minutes)) ? [String(task.schedule_minutes)] : [])];

  return {
    steps: [
      { id: "what", title: t("cloudsync.form.stepWhat"), description: t("cloudsync.form.stepWhatLead") },
      { id: "where", title: t("cloudsync.form.stepWhere") },
      { id: "when", title: t("cloudsync.form.stepWhen") },
    ],
    fields: [
      {
        key: "label",
        level: "basic",
        kind: "text",
        step: "what",
        label: t("cloudsync.form.taskLabel"),
        help: t("cloudsync.form.taskLabelHelp"),
        example: t("cloudsync.form.taskLabelExample"),
        default: "",
        validate: (v) => (String(v).trim() === "" ? t("cloudsync.form.required") : String(v).length > 56 ? t("cloudsync.form.tooLong") : undefined),
      },
      {
        key: "remote",
        level: "basic",
        kind: "select",
        step: "what",
        label: t("cloudsync.form.remote"),
        help: t("cloudsync.form.remoteHelp"),
        default: remotes.find((r) => r.state === "ready")?.id ?? "",
        options: remotes.map((r) => ({ value: r.id, label: r.label })),
        validate: (v) => (v === "" ? t("cloudsync.form.required") : undefined),
      },
      {
        key: "direction",
        level: "basic",
        kind: "select",
        step: "what",
        label: t("cloudsync.form.direction"),
        help: t("cloudsync.form.directionHelp"),
        default: "pair",
        options: directions,
        validate: (v, all) => (remoteOf(all)?.service === "photos" && v !== "pull" ? t("cloudsync.form.photosPull") : undefined),
      },
      {
        key: "dataset",
        level: "basic",
        kind: "select",
        step: "where",
        label: t("cloudsync.form.dataset"),
        help: t("cloudsync.form.datasetHelp"),
        default: datasets[0] ?? "",
        options: datasets.map((d) => ({ value: d, label: d })),
        validate: (v) => (v === "" ? t("cloudsync.form.required") : undefined),
      },
      folder("path", t("cloudsync.form.path"), t("cloudsync.form.pathHelp"), "", {
        picker: (v, all, set) => <FolderPicker share={shareOf(String(all.dataset))} value={v} label={t("cloudsync.picker.choosePath")} onPick={set} />,
      }),
      folder("remote_path", t("cloudsync.form.remotePath"), t("cloudsync.form.remotePathHelp"), "anaNAS", { example: "anaNAS/Documents" }),
      folder("pull_path", t("cloudsync.form.pullPath"), t("cloudsync.form.pullPathHelp"), t("cloudsync.form.pullPathDefault"), {
        when: has("pair"),
        validate: (v) => (String(v) === "" || badFolder(String(v)) ? t("cloudsync.form.folderInvalid") : undefined),
        picker: (v, all, set) => <FolderPicker share={shareOf(String(all.dataset))} value={v} label={t("cloudsync.picker.choosePath")} onPick={set} />,
      }),
      { ...folder("pull_remote_path", t("cloudsync.form.pullRemotePath"), t("cloudsync.form.pullRemotePathHelp"), ""), level: "advanced", when: has("pair") },
      {
        key: "schedule",
        level: "basic",
        kind: "select",
        step: "when",
        label: t("cloudsync.form.schedule"),
        help: t("cloudsync.form.scheduleHelp"),
        default: "1440",
        options: schedules.map((m) => ({ value: m, label: t(`cloudsync.schedule.${m}`, { defaultValue: t("cloudsync.schedule.every", { minutes: m }) }) })),
      },
      {
        key: "max_delete",
        level: "basic",
        kind: "text",
        step: "when",
        label: t("cloudsync.form.maxDelete"),
        help: t("cloudsync.form.maxDeleteHelp"),
        default: "50",
        validate: (v, all) =>
          dir(all) === "bisync" ? (intIn(v, 1, 100) ? undefined : t("cloudsync.form.percentInvalid")) : intIn(v, 0, 1_000_000) ? undefined : t("cloudsync.form.countInvalid"),
      },
      {
        key: "experimental",
        level: "basic",
        kind: "switch",
        step: "when",
        label: t("cloudsync.form.experimental"),
        help: t("cloudsync.form.experimentalHelp"),
        default: false,
        when: (v) => dir(v) === "bisync" && remoteOf(v)?.type === "iclouddrive",
        validate: (v) => (v !== true ? t("cloudsync.form.experimentalRequired") : undefined),
      },
      { key: "include", level: "advanced", kind: "text", mono: true, label: t("cloudsync.form.include"), help: t("cloudsync.form.includeHelp"), example: "Photos, Documents/2026", default: "", picker: listPicker },
      { key: "exclude", level: "advanced", kind: "text", mono: true, label: t("cloudsync.form.exclude"), help: t("cloudsync.form.excludeHelp"), example: "Temp", default: "", picker: listPicker },
      {
        key: "bwlimit",
        level: "advanced",
        kind: "text",
        mono: true,
        label: t("cloudsync.form.bwlimit"),
        help: t("cloudsync.form.bwlimitHelp"),
        example: "08:00,512k 23:00,off",
        default: "",
        validate: (v) => (String(v).trim() === "" || String(v).trim().split(/\s+/).every((p) => BW.test(p)) ? undefined : t("cloudsync.form.bwlimitInvalid")),
      },
      {
        key: "versions_path",
        level: "advanced",
        kind: "text",
        mono: true,
        label: t("cloudsync.form.versions"),
        help: t("cloudsync.form.versionsHelp"),
        placeholder: "anaNAS-versions/<id>",
        default: "",
        when: has("push", "pair"),
        validate: (v) => (badFolder(String(v)) ? t("cloudsync.form.folderInvalid") : undefined),
      },
      {
        key: "conflict",
        level: "advanced",
        kind: "select",
        label: t("cloudsync.form.conflict"),
        help: t("cloudsync.form.conflictHelp"),
        default: "newer",
        options: (["newer", "older", "larger", "smaller", "path1", "path2"] as const).map((c) => ({ value: c, label: t(`cloudsync.conflict.${c}`) })),
        when: has("bisync"),
      },
      {
        key: "presync_keep",
        level: "advanced",
        kind: "text",
        label: t("cloudsync.form.presync"),
        help: t("cloudsync.form.presyncHelp"),
        default: "7",
        validate: (v) => (intIn(v, 0, 100) ? undefined : t("cloudsync.form.countInvalid")),
      },
      {
        key: "account",
        level: "advanced",
        kind: "text",
        mono: true,
        label: t("cloudsync.form.account"),
        help: t("cloudsync.form.accountHelp"),
        default: username,
        validate: (v) => (/^[a-z_][a-z0-9_-]{0,31}$/.test(String(v)) ? undefined : t("cloudsync.form.accountInvalid")),
      },
    ],
  };
}

/** The stored task as form values, so an edit starts from what is saved. */
function valuesOf(task: Task): FormValues {
  const s = task.spec;
  return {
    label: task.label,
    remote: s.remote,
    direction: s.mode,
    dataset: s.dataset,
    path: s.path,
    remote_path: s.remote_path ?? "",
    schedule: String(task.schedule_minutes),
    max_delete: String(s.max_delete),
    experimental: s.experimental ?? false,
    include: (s.include ?? []).join(", "),
    exclude: (s.exclude ?? []).join(", "),
    bwlimit: s.bwlimit ?? "",
    versions_path: s.versions_path ?? "",
    conflict: s.conflict ?? "newer",
    presync_keep: String(s.presync_keep ?? 7),
    account: s.account,
  };
}

type Body = TaskSpec & { label: string; schedule_minutes: number };

/** One request body per task: a pair is an upload and a download that leaves the uploaded folder alone. */
function bodies(v: FormValues, t: TFunction, taken: string[]): Body[] {
  // The host needs the id of a new task: made from the name, unique among the tasks.
  const idFor = (suffix: string) => {
    const stem = slug(String(v.label)).slice(0, 24).replace(/-+$/, "") + suffix;
    let id = stem;
    for (let n = 2; taken.includes(id); n++) id = `${stem}-${n}`;
    taken.push(id);
    return id;
  };
  const direction = String(v.direction);
  const list = (k: string) => (folderList(String(v[k])).length ? folderList(String(v[k])) : undefined);
  const base = {
    remote: String(v.remote),
    dataset: String(v.dataset),
    account: String(v.account),
    max_delete: Number(v.max_delete),
    presync_keep: Number(v.presync_keep),
    schedule_minutes: Number(v.schedule),
    ...(String(v.bwlimit).trim() ? { bwlimit: String(v.bwlimit).trim() } : {}),
  };
  const label = String(v.label).trim();
  const push: Body = {
    ...base,
    id: idFor(direction === "pair" ? "-up" : ""),
    label: direction === "pair" ? t("cloudsync.tasks.pairUp", { label }) : label,
    mode: "push",
    path: String(v.path),
    remote_path: String(v.remote_path),
    include: list("include"),
    exclude: list("exclude"),
    ...(String(v.versions_path) ? { versions_path: String(v.versions_path) } : {}),
  };
  if (direction === "push") return [push];
  if (direction === "pair") {
    const from = String(v.pull_remote_path);
    // Downloading the whole account would bring the uploaded folder and its versions back: leave them out.
    const skip = from === "" && v.remote_path !== "" ? [String(v.remote_path).split("/")[0]!, "anaNAS-versions"] : undefined;
    return [push, { ...base, id: idFor("-down"), label: t("cloudsync.tasks.pairDown", { label }), mode: "pull", path: String(v.pull_path), remote_path: from, exclude: skip }];
  }
  const one: Body = { ...base, id: idFor(""), label, mode: direction as "pull" | "bisync", path: String(v.path), remote_path: String(v.remote_path), include: list("include"), exclude: list("exclude") };
  return direction === "bisync" ? [{ ...one, conflict: v.conflict as TaskSpec["conflict"], experimental: v.experimental === true }] : [one];
}

type Previewing = { task: string; label: string; job: string }[];

function TaskDialog({ task, remotes, taken, onClose, onPreview }: { task?: Task; remotes: Remote[]; taken: string[]; onClose: () => void; onPreview: (p: Previewing) => void }) {
  const { t } = useTranslation();
  const datasets = useDatasets();
  const shares = useShares();
  const username = useSession().data?.user.username ?? "";
  const names = (datasets.data ?? []).filter((d) => d.type === "filesystem" && d.name.includes("/")).map((d) => d.name);
  const spec = useTaskSpec(task, remotes, names, (ds) => shareFor(shares.data, ds), username);
  const [error, setError] = useState<string>();
  if (!datasets.data) return <DialogContent title={t("cloudsync.tasks.add")}>{<Skeleton className="h-40" />}</DialogContent>;
  return (
    <FormDialog
      spec={spec}
      title={task ? t("cloudsync.tasks.editTitle", { name: task.label }) : t("cloudsync.tasks.addTitle")}
      description={task ? t("cloudsync.tasks.editLead") : undefined}
      submitLabel={task ? t("cloudsync.tasks.saveAndPreview") : t("cloudsync.tasks.createAndPreview")}
      initial={task ? formDefaults(spec, valuesOf(task)) : formDefaults(spec)}
      error={error}
      onCancel={onClose}
      onSubmit={async (v) => {
        setError(undefined);
        try {
          const saved: Task[] = [];
          for (const body of bodies(v, t, [...taken])) saved.push(task ? await cloud<Task>(`/tasks/${task.id}`, body, "PUT") : await cloud<Task>("/tasks", body));
          // Every change is previewed before the task may run.
          const jobs: Previewing = [];
          for (const s of saved) jobs.push({ task: s.id, label: s.label, job: (await taskJob(s.id, "dryrun")).id });
          toast({ tone: "ok", title: t(task ? "cloudsync.tasks.saved" : "cloudsync.tasks.created", { count: saved.length }) });
          onPreview(jobs);
        } catch (e) {
          setError(errorMessage(e));
          throw e;
        }
      }}
    >
      {!task && <p className="text-[13px] text-muted">{t("cloudsync.tasks.addLead")}</p>}
    </FormDialog>
  );
}

const actionTone: Record<string, "neutral" | "accent"> = { copy: "accent", update: "accent", delete: "neutral" };

/** What one dry run would change, once its job has ended. A two-way task can also preview a resync. */
function PreviewOf({ entry, onRun, onResync }: { entry: Previewing[number]; onRun: () => void; onResync: (mode: string) => void }) {
  const { t } = useTranslation();
  const twoWay = useTasks().data?.find((x) => x.id === entry.task)?.spec.mode === "bisync";
  const [shown, setShown] = useState<{ job: string; mode?: string }>({ job: entry.job });
  const [side, setSide] = useState("path1");
  const [asking, setAsking] = useState(false);
  const { data } = useJob(shown.job);
  const job = data?.job;
  const result = (job?.result ?? {}) as RunResult;
  const preview = result.preview ?? [];
  const previewResync = async () => {
    setAsking(true);
    try {
      setShown({ job: (await taskJob(entry.task, "dryrun", { resync_mode: side })).id, mode: side });
    } catch (e) {
      reportError(e);
    } finally {
      setAsking(false);
    }
  };
  return (
    <section className="flex flex-col gap-2" aria-label={entry.label}>
      <Heading className="text-[13px] font-medium text-fg">
        {entry.label}
        {shown.mode && <span className="font-normal text-muted"> · {t("cloudsync.preview.resyncOf", { side: t(`cloudsync.resync.${shown.mode}`) })}</span>}
      </Heading>
      {!job || isActive(job) ? (
        <Progress value={job?.progress ?? 0} label={t("cloudsync.preview.running")} />
      ) : job.state !== "succeeded" ? (
        <Banner status="crit" title={t("cloudsync.preview.failed")}>
          {job.error}
        </Banner>
      ) : (
        <>
          <p className="text-[13px] text-muted">{preview.length === 0 ? t("cloudsync.preview.nothing") : t("cloudsync.preview.changes", { count: preview.length })}</p>
          {preview.length > 0 && (
            <ul className="max-h-48 overflow-auto rounded-lg bg-sunken p-2 font-mono text-xs leading-6">
              {preview.map((p, i) => (
                <li key={i} className="flex gap-2">
                  <Badge tone={actionTone[p.action] ?? "neutral"}>{t(`cloudsync.preview.action.${p.action}`, { defaultValue: p.action })}</Badge>
                  <span className="break-all">{p.path}</span>
                </li>
              ))}
            </ul>
          )}
          {shown.mode ? (
            <Button variant="danger" size="sm" className="self-start" onClick={() => onResync(shown.mode!)}>
              <RefreshCw />
              {t("cloudsync.preview.resyncNow")}
            </Button>
          ) : (
            <Button variant="primary" size="sm" className="self-start" onClick={onRun}>
              <Play />
              {t("cloudsync.tasks.runNow")}
            </Button>
          )}
        </>
      )}
      {twoWay && job && !isActive(job) && (
        <div className="mt-1 flex flex-wrap items-end gap-2 rounded-lg border border-border p-3">
          <Field label={t("cloudsync.preview.resyncSide")} hint={t("cloudsync.preview.resyncHint")} className="min-w-52 flex-1">
            <Select value={side} onValueChange={setSide} options={["path1", "path2", "newer"].map((o) => ({ value: o, label: t(`cloudsync.resync.${o}`) }))} />
          </Field>
          <Button size="sm" loading={asking} onClick={() => void previewResync()}>
            {t("cloudsync.preview.resync")}
          </Button>
        </div>
      )}
    </section>
  );
}

function PreviewDialog({ entries, onClose, onRun, onResync }: { entries: Previewing; onClose: () => void; onRun: (task: string) => void; onResync: (task: string, mode: string) => void }) {
  const { t } = useTranslation();
  return (
    <Dialog open onOpenChange={(open) => !open && onClose()}>
      <DialogContent size="lg" title={t("cloudsync.preview.title")} description={t("cloudsync.preview.lead")}>
        <div className="flex flex-col gap-5">
          {entries.map((e) => (
            <PreviewOf key={e.job} entry={e} onRun={() => onRun(e.task)} onResync={(mode) => onResync(e.task, mode)} />
          ))}
        </div>
      </DialogContent>
    </Dialog>
  );
}

function ConflictsDialog({ task, onClose, share }: { task: Task; onClose: () => void; share?: string }) {
  const { t } = useTranslation();
  const conflicts = useConflicts(task.id);
  return (
    <Dialog open onOpenChange={(open) => !open && onClose()}>
      <DialogContent size="lg" title={t("cloudsync.conflicts.title", { name: task.label })} description={t("cloudsync.conflicts.lead")}>
        <Loaded query={conflicts}>
          {(list) =>
            list.length === 0 ? (
              <p className="text-[13px] text-muted">{t("cloudsync.conflicts.none")}</p>
            ) : (
              <ul className="flex flex-col divide-y divide-border">
                {list.map((c) => (
                  <li key={c.path} className="flex flex-wrap items-center gap-2 py-2">
                    <span className="min-w-0 flex-1">
                      <code className="block truncate text-[13px]">{c.path}</code>
                      <span className="text-xs text-subtle">{relativeTime(c.found_at)}</span>
                    </span>
                    <Button
                      size="sm"
                      disabled={!share}
                      onClick={() => {
                        setAppIntent("files", { share, path: parentOf(join(task.spec.path, c.path)) });
                        openApp("files");
                      }}
                    >
                      <FolderOpen />
                      {t("cloudsync.conflicts.open")}
                    </Button>
                    <Button size="sm" variant="primary" onClick={() => void cloud(`/tasks/${task.id}/conflicts/resolve`, { path: c.path }).catch(reportError)}>
                      {t("cloudsync.conflicts.resolve")}
                    </Button>
                  </li>
                ))}
              </ul>
            )
          }
        </Loaded>
      </DialogContent>
    </Dialog>
  );
}

/** Two choices described once: resync a two-way task, or enable a task a rollback disabled. */
function ChoiceDialog({ task, kind, onClose, onJob }: { task: Task; kind: "resync" | "enable"; onClose: () => void; onJob: (job: Job) => void }) {
  const { t } = useTranslation();
  const [error, setError] = useState<string>();
  const options = kind === "resync" ? ["path1", "path2", "newer"] : ["nas", "cloud"];
  const spec: FormSpec = {
    fields: [
      {
        key: "choice",
        level: "basic",
        kind: "select",
        label: t(`cloudsync.${kind}.choice`),
        help: t(`cloudsync.${kind}.choiceHelp`),
        default: options[0]!,
        options: options.map((o) => ({ value: o, label: t(`cloudsync.${kind}.${o}`) })),
      },
    ],
  };
  return (
    <FormDialog
      spec={spec}
      danger
      title={t(`cloudsync.${kind}.title`, { name: task.label })}
      submitLabel={t(`cloudsync.${kind}.submit`)}
      initial={formDefaults(spec)}
      error={error}
      onCancel={onClose}
      onSubmit={async (v) => {
        setError(undefined);
        try {
          const r =
            kind === "resync" ? await taskJob(task.id, "resync", { mode: v.choice }) : await cloud<Job | Task>(`/tasks/${task.id}/enable`, { winner: v.choice });
          toast({ tone: "ok", title: t(`cloudsync.${kind}.done`), description: task.label });
          if ("state" in r && "kind" in r) onJob(r as Job);
          onClose();
        } catch (e) {
          setError(e instanceof ApiError && e.code === "use_download" ? t("cloudsync.enable.useDownload") : errorMessage(e));
          throw e;
        }
      }}
    >
      <p className="text-[13px] text-muted">{t(`cloudsync.${kind}.lead`)}</p>
    </FormDialog>
  );
}

function statusOf(task: Task): Status {
  if (!task.enabled) return "warn";
  if (task.last_state === "running" || task.last_state === "queued") return "info";
  if (task.last_state === "failed" || task.last_error) return "crit";
  return task.last_state === "succeeded" ? "ok" : "idle";
}

type Open = { kind: "edit" | "conflicts" | "resync" | "enable" | "delete"; task: Task } | { kind: "new" };

export function Tasks() {
  const { t } = useTranslation();
  const tasks = useTasks();
  const remotes = useRemotes();
  const shares = useShares();
  const [open, setOpen] = useState<Open | null>(null);
  const [preview, setPreview] = useState<Previewing | null>(null);
  const [log, setLog] = useState<string | null>(null);
  const close = () => setOpen(null);
  const remoteName = (id: string) => remotes.data?.find((r) => r.id === id)?.label ?? id;
  const ready = (remotes.data ?? []).some((r) => r.state === "ready");

  const run = async (task: string) => {
    try {
      const job = await taskJob(task, "run");
      setPreview(null);
      setLog(job.id);
    } catch (e) {
      toast({ tone: "crit", title: errorMessage(e) });
    }
  };
  const resync = async (task: string, mode: string) => {
    try {
      const job = await taskJob(task, "resync", { mode });
      setPreview(null);
      setLog(job.id);
    } catch (e) {
      reportError(e);
    }
  };
  const dryrun = async (task: Task) => {
    try {
      setPreview([{ task: task.id, label: task.label, job: (await taskJob(task.id, "dryrun")).id }]);
    } catch (e) {
      reportError(e);
    }
  };

  return (
    <AppSection
      title={t("cloudsync.tasks.title")}
      description={t("cloudsync.tasks.lead")}
      action={
        <Button variant="primary" disabled={!ready} onClick={() => setOpen({ kind: "new" })}>
          <Plus />
          {t("cloudsync.tasks.add")}
        </Button>
      }
    >
      {!ready && remotes.data && <Banner status="info" title={t("cloudsync.tasks.needAccount")} />}
      <Loaded query={tasks}>
        {(list) =>
          list.length === 0 ? (
            <EmptyState
              icon={ArrowLeftRight}
              title={t("cloudsync.tasks.empty")}
              action={
                <Button variant="primary" disabled={!ready} onClick={() => setOpen({ kind: "new" })}>
                  {t("cloudsync.tasks.add")}
                </Button>
              }
            >
              {t("cloudsync.tasks.emptyLead")}
            </EmptyState>
          ) : (
            <Table>
              <thead>
                <tr>
                  <Th>{t("cloudsync.tasks.name")}</Th>
                  <Th>{t("cloudsync.tasks.schedule")}</Th>
                  <Th>{t("cloudsync.tasks.lastRun")}</Th>
                  <Th>
                    <span className="sr-only">{t("cloudsync.tasks.actionsCol")}</span>
                  </Th>
                </tr>
              </thead>
              <tbody>
                {list.map((task) => {
                  const Icon = modeIcon[task.spec.mode];
                  const running = task.last_state === "running" || task.last_state === "queued";
                  return (
                    <Tr key={task.id}>
                      <Td>
                        <div className="flex min-w-0 flex-col gap-1">
                          <span className="flex items-center gap-2 font-medium">
                            <Icon className="size-4 shrink-0 text-muted" aria-label={t(`cloudsync.mode.${task.spec.mode}`)} />
                            {task.label}
                            {task.conflicts > 0 && (
                              <Badge tone="accent">
                                <AlertTriangle className="size-3" aria-hidden />
                                {t("cloudsync.tasks.conflicts", { count: task.conflicts })}
                              </Badge>
                            )}
                          </span>
                          <code className="truncate text-xs text-muted">
                            {join(task.spec.dataset, task.spec.path)} {task.spec.mode === "pull" ? "←" : task.spec.mode === "push" ? "→" : "↔"} {remoteName(task.spec.remote)}:/
                            {task.spec.remote_path}
                          </code>
                          {task.disabled_reason === "rollback" && (
                            <span className="flex flex-wrap items-center gap-2">
                              <StatusBadge status="warn">{t("cloudsync.tasks.disabledRollback")}</StatusBadge>
                              <Button size="sm" variant="link" onClick={() => setOpen({ kind: "enable", task })}>
                                {t("cloudsync.enable.open")}
                              </Button>
                            </span>
                          )}
                          {task.last_error && <span className="text-xs text-crit-text">{t(`cloudsync.runError.${task.last_error}`, { defaultValue: task.last_error })}</span>}
                        </div>
                      </Td>
                      <Td>{t(`cloudsync.schedule.${task.schedule_minutes}`, { defaultValue: t("cloudsync.schedule.every", { minutes: task.schedule_minutes }) })}</Td>
                      <Td>
                        {task.last_run_at > 0 ? (
                          <StatusBadge status={statusOf(task)} live={running}>
                            {t(`jobs.state.${task.last_state}`, { defaultValue: task.last_state })} · {relativeTime(task.last_run_at)}
                          </StatusBadge>
                        ) : (
                          <span className="text-[13px] text-subtle">{t("cloudsync.tasks.never")}</span>
                        )}
                      </Td>
                      <Td>
                        <div className="flex items-center justify-end gap-1.5">
                          {running ? (
                            <Button size="sm" onClick={() => void cloud(`/tasks/${task.id}/stop`).catch(reportError)}>
                              <Square />
                              {t("cloudsync.tasks.stop")}
                            </Button>
                          ) : (
                            <>
                              <Button size="sm" onClick={() => void dryrun(task)} disabled={!task.enabled}>
                                <Eye />
                                {t("cloudsync.tasks.preview")}
                              </Button>
                              <Tooltip content={task.dry_run_ok ? t("cloudsync.tasks.runNow") : t("cloudsync.tasks.previewFirst")}>
                                <span>
                                  <Button size="sm" variant="primary" disabled={!task.dry_run_ok || !task.enabled} onClick={() => void run(task.id)}>
                                    <Play />
                                    {t("cloudsync.tasks.run")}
                                  </Button>
                                </span>
                              </Tooltip>
                            </>
                          )}
                          <Menu>
                            <MenuTrigger asChild>
                              <IconButton label={t("cloudsync.tasks.actions", { name: task.label })} size="icon-sm">
                                <MoreHorizontal />
                              </IconButton>
                            </MenuTrigger>
                            <MenuContent>
                              <MenuItem icon={Pencil} disabled={running} onSelect={() => setOpen({ kind: "edit", task })}>
                                {t("cloudsync.tasks.edit")}
                              </MenuItem>
                              <MenuItem icon={FileText} disabled={!task.last_job} onSelect={() => setLog(task.last_job)}>
                                {t("cloudsync.tasks.log")}
                              </MenuItem>
                              {task.spec.mode === "bisync" && (
                                <>
                                  <MenuItem icon={AlertTriangle} onSelect={() => setOpen({ kind: "conflicts", task })}>
                                    {t("cloudsync.conflicts.menu")}
                                  </MenuItem>
                                  <MenuItem icon={RefreshCw} disabled={running} onSelect={() => setOpen({ kind: "resync", task })}>
                                    {t("cloudsync.resync.menu")}
                                  </MenuItem>
                                </>
                              )}
                              <MenuSeparator />
                              <MenuItem icon={Trash2} danger disabled={running} onSelect={() => setOpen({ kind: "delete", task })}>
                                {t("cloudsync.tasks.delete")}
                              </MenuItem>
                            </MenuContent>
                          </Menu>
                        </div>
                      </Td>
                    </Tr>
                  );
                })}
              </tbody>
            </Table>
          )
        }
      </Loaded>

      <Dialog open={open?.kind === "new" || open?.kind === "edit" || open?.kind === "resync" || open?.kind === "enable"} onOpenChange={(o) => !o && close()}>
        {(open?.kind === "new" || open?.kind === "edit") && (
          <TaskDialog
            task={open.kind === "edit" ? open.task : undefined}
            remotes={remotes.data ?? []}
            taken={(tasks.data ?? []).map((x) => x.id)}
            onClose={close}
            onPreview={(p) => {
              close();
              setPreview(p);
            }}
          />
        )}
        {(open?.kind === "resync" || open?.kind === "enable") && <ChoiceDialog task={open.task} kind={open.kind} onClose={close} onJob={(j) => setLog(j.id)} />}
      </Dialog>
      {open?.kind === "conflicts" && <ConflictsDialog task={open.task} share={shareFor(shares.data, open.task.spec.dataset)} onClose={close} />}
      {preview && <PreviewDialog entries={preview} onClose={() => setPreview(null)} onRun={(id) => void run(id)} onResync={(id, mode) => void resync(id, mode)} />}
      <JobDialog id={log} onClose={() => setLog(null)} />
      <ConfirmDialog
        open={open?.kind === "delete"}
        onOpenChange={(o) => !o && close()}
        title={t("cloudsync.tasks.deleteTitle", { name: open?.kind === "delete" ? open.task.label : "" })}
        confirmLabel={t("cloudsync.tasks.delete")}
        danger
        onConfirm={async () => {
          if (open?.kind !== "delete") return;
          try {
            await cloud(`/tasks/${open.task.id}`, undefined, "DELETE");
            toast({ tone: "ok", title: t("cloudsync.tasks.deleted"), description: open.task.label });
            close();
          } catch (e) {
            reportError(e);
          }
        }}
      >
        <p>{t("cloudsync.tasks.deleteLead")}</p>
      </ConfirmDialog>
    </AppSection>
  );
}
