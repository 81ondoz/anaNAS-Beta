// SPDX-License-Identifier: AGPL-3.0-only

// What hangs off the top bar: the job centre, the notification centre and the command palette (Ctrl+K). The
// job and event rows are exported because the Dashboard shows the same things in the same way.
import { useQuery } from "@tanstack/react-query";
import { Command } from "cmdk";
import { AlertTriangle, Bell, CheckCheck, Info, Languages, ListChecks, LogOut, Palette, Play, Search, Settings2, X, XCircle } from "lucide-react";
import { useState } from "react";
import { useTranslation } from "react-i18next";

import { api, logout, write, useJob, useJobs, useSession, type AppEvent, type Job } from "@/api/client";
import type { components } from "@/api/schema";
import { languages } from "@/i18n";
import { clockTime, errorMessage, relativeTime } from "@/lib/format";
import { Button, IconButton } from "@/ui/button";
import { cn } from "@/ui/cn";
import { EmptyState, Kbd, Progress, Skeleton, StatusBadge, type Status } from "@/ui/feedback";
import { DetailList } from "@/ui/layout";
import { Dialog, DialogContent, Popover, PopoverContent, PopoverTrigger, toast, Tooltip } from "@/ui/overlay";
import { themes, useTheme } from "@/ui/theme";
import { AppIcon, type AppId } from "@/ui/app";
import { Heading } from "@/ui/heading";

import { setAppIntent, useActions, useApps, openApp } from "./registry";

// ---- Jobs ----

const jobStatus: Record<Job["state"], Status> = { queued: "idle", running: "info", succeeded: "ok", failed: "crit", cancelled: "idle", interrupted: "warn" };

export const isActive = (job: Job) => job.state === "queued" || job.state === "running";

export function useIsAdmin() {
  return useSession().data?.user.role === "admin";
}

/** What a failed write shows: one toast with the translated reason. */
export const reportError = (e: unknown) => toast({ tone: "crit", title: errorMessage(e) });

/** Starts the job that only reports progress: the way to see the job centre work before real jobs exist. */
export function startTestJob() {
  api("/jobs/dummy", { body: { steps: 12, step_ms: 700 } }).catch((e) => toast({ tone: "crit", title: errorMessage(e) }));
}

export function JobRow({ job, onOpen }: { job: Job; onOpen?: () => void }) {
  const { t } = useTranslation();
  const admin = useIsAdmin();
  const title = t([`jobs.kind.${job.kind}._`, `jobs.kind.${job.kind}`], { defaultValue: job.title });
  return (
    <div className="flex items-center gap-2 rounded-md px-2 py-2 hover:bg-hover">
      <button type="button" onClick={onOpen} className="flex min-w-0 flex-1 flex-col gap-1.5 text-left" disabled={!onOpen}>
        <span className="flex items-center justify-between gap-3">
          <span className="truncate text-[13px] font-medium text-fg">{title}</span>
          {isActive(job) ? (
            <span className="tabular text-xs text-muted">{job.state === "queued" ? t("jobs.state.queued") : `${job.progress}%`}</span>
          ) : (
            <StatusBadge status={jobStatus[job.state]}>{t(`jobs.state.${job.state}`)}</StatusBadge>
          )}
        </span>
        {isActive(job) ? (
          <Progress value={job.state === "queued" ? undefined : job.progress} label={title} />
        ) : (
          <span className="truncate text-xs text-subtle">{job.finished_at ? relativeTime(job.finished_at) : ""}</span>
        )}
      </button>
      {admin && isActive(job) && (
        <Tooltip content={t("jobs.cancel")}>
          <IconButton
            label={t("jobs.cancel")}
            size="icon-sm"
            onClick={() => api(`/jobs/${job.id}/cancel`, { method: "POST" }).catch((e) => toast({ tone: "crit", title: errorMessage(e) }))}
          >
            <X />
          </IconButton>
        </Tooltip>
      )}
    </div>
  );
}

export function JobDialog({ id, onClose }: { id: string | null; onClose: () => void }) {
  const { t } = useTranslation();
  const { data } = useJob(id);
  const job = data?.job;
  return (
    <Dialog open={id !== null} onOpenChange={(open) => !open && onClose()}>
      <DialogContent size="lg" title={job ? t([`jobs.kind.${job.kind}._`, `jobs.kind.${job.kind}`], { defaultValue: job.title }) : t("jobs.title")}>
        {!job ? (
          <Skeleton className="h-40" />
        ) : (
          <div className="flex flex-col gap-4">
            <div className="flex items-center gap-3">
              <StatusBadge status={jobStatus[job.state]} live={job.state === "running"}>
                {t(`jobs.state.${job.state}`)}
              </StatusBadge>
              {isActive(job) && <Progress value={job.progress} label={job.title} className="flex-1" />}
            </div>
            <DetailList
              items={[
                { label: t("jobs.startedBy"), value: job.created_by },
                { label: t("jobs.created"), value: new Date(job.created_at).toLocaleString() },
                ...(job.finished_at ? [{ label: t("jobs.finished"), value: new Date(job.finished_at).toLocaleString() }] : []),
                ...(job.error ? [{ label: t("jobs.error"), value: job.error }] : []),
              ]}
            />
            <div>
              <Heading className="mb-1.5 text-xs font-medium text-muted">{t("jobs.log")}</Heading>
              <ol className="max-h-64 overflow-auto rounded-lg bg-sunken p-3 font-mono text-xs leading-5">
                {data.logs.length === 0 && <li className="text-muted">{t("jobs.logEmpty")}</li>}
                {data.logs.map((line) => (
                  <li key={line.seq} className={cn("flex gap-3", line.level === "error" ? "text-crit-text" : line.level === "warning" ? "text-warn-text" : "text-fg")}>
                    <span className="shrink-0 text-muted">{clockTime(line.time)}</span>
                    <span className="break-all">{line.message}</span>
                  </li>
                ))}
              </ol>
            </div>
          </div>
        )}
      </DialogContent>
    </Dialog>
  );
}

export function JobCentre() {
  const { t } = useTranslation();
  const admin = useIsAdmin();
  const { data: jobs } = useJobs();
  const [detail, setDetail] = useState<string | null>(null);
  const active = jobs?.filter(isActive) ?? [];
  const recent = jobs?.filter((j) => !isActive(j)).slice(0, 5) ?? [];
  return (
    <>
      <Popover>
        <Tooltip content={t("jobs.title")} side="bottom">
          <PopoverTrigger asChild>
            <IconButton label={active.length ? t("jobs.titleCount", { count: active.length }) : t("jobs.title")} className="relative">
              <ListChecks />
              {active.length > 0 && (
                <span className="tabular absolute -top-0.5 -right-0.5 flex size-4 items-center justify-center rounded-full bg-info text-[10px] font-semibold text-white">
                  {active.length}
                </span>
              )}
            </IconButton>
          </PopoverTrigger>
        </Tooltip>
        <PopoverContent className="w-[min(24rem,calc(100vw-1rem))] p-2">
          <h2 className="px-2 pt-1 pb-2 text-sm font-semibold text-fg">{t("jobs.title")}</h2>
          {!jobs ? (
            <Skeleton className="m-2 h-16" />
          ) : jobs.length === 0 ? (
            <EmptyState
              icon={ListChecks}
              title={t("jobs.empty")}
              className="py-6"
              action={
                admin ? (
                  <Button variant="primary" size="sm" onClick={startTestJob}>
                    <Play />
                    {t("jobs.runTest")}
                  </Button>
                ) : null
              }
            >
              {t("jobs.emptyBody")}
            </EmptyState>
          ) : (
            <>
              {active.length === 0 && <p className="px-2 pb-2 text-[13px] text-muted">{t("jobs.noneRunning")}</p>}
              {active.map((j) => (
                <JobRow key={j.id} job={j} onOpen={() => setDetail(j.id)} />
              ))}
              {recent.length > 0 && <h3 className="px-2 pt-3 pb-1 text-xs font-medium text-subtle">{t("jobs.recent")}</h3>}
              {recent.map((j) => (
                <JobRow key={j.id} job={j} onOpen={() => setDetail(j.id)} />
              ))}
              {admin && active.length === 0 && (
                <Button variant="ghost" size="sm" className="mt-1 w-full justify-start" onClick={startTestJob}>
                  <Play />
                  {t("jobs.runTest")}
                </Button>
              )}
            </>
          )}
        </PopoverContent>
      </Popover>
      <JobDialog id={detail} onClose={() => setDetail(null)} />
    </>
  );
}

// ---- Events ----

const levelLook = { info: { icon: Info, className: "text-info" }, warning: { icon: AlertTriangle, className: "text-warn" }, error: { icon: XCircle, className: "text-crit" } };

export function EventRow({ event }: { event: AppEvent }) {
  const { t } = useTranslation();
  const { icon: Icon, className } = levelLook[event.level];
  return (
    <li className="flex gap-2.5 px-2 py-2">
      <Icon className={cn("mt-0.5 size-4 shrink-0", className)} aria-hidden />
      <div className="min-w-0 flex-1">
        {/* The backend's message is English text for logs; the interface says it in the user's language. */}
        <p className="text-[13px] text-fg">{t(`events.${event.kind}`, { actor: event.actor, defaultValue: event.message })}</p>
        <p className="text-xs text-subtle">{relativeTime(event.time)}</p>
      </div>
    </li>
  );
}

// ---- Notifications ----

export type Notification = components["schemas"]["Notification"];

/** The notification centre of the user: loaded once, then again whenever an event arrives on the socket (live.ts). */
export const useNotifications = () =>
  useQuery({ queryKey: ["notifications"], queryFn: () => api<{ items: Notification[]; unread: number }>("/notifications?limit=40"), staleTime: 60_000 });

export const markRead = (body: { ids: number[] } | { all: true }) => write("/notifications/read", { body }, ["notifications"]).catch(reportError);

/** Whether the signed-in user holds a capability. */
export function useCan(capability: string) {
  return useSession().data?.user.capabilities.includes(capability) ?? false;
}

// The app that shows the object of an item; an object of another type has no link.
const objectApp: Record<string, AppId> = {
  pool: "storage",
  disk: "storage",
  dataset: "storage",
  snapshot: "snapshots",
  policy: "snapshots",
  share: "shares",
  user: "users",
  task: "cloudsync",
  remote: "cloudsync",
  backup: "cloudsync",
  incident: "guard",
  ups: "system",
  drift: "system",
  update: "system",
  sensor: "system",
  certificate: "system",
};



export function NotificationCentre() {
  const { t } = useTranslation();
  const { data } = useNotifications();
  const apps = useApps();
  const canSettings = useCan("notifications.write");
  const unread = data?.unread ?? 0;
  const open = (n: Notification) => {
    if (!n.read) void markRead({ ids: [n.id] });
    const app = n.object ? objectApp[n.object.type] : undefined;
    if (n.object?.type === "certificate") setAppIntent("system", "certificate");
    if (app && apps.some((a) => a.id === app)) openApp(app);
  };
  return (
    <Popover>
      <Tooltip content={t("common.notifications")} side="bottom">
        <PopoverTrigger asChild>
          <IconButton label={unread ? t("notify.centre.unread", { count: unread }) : t("common.notifications")} className="relative">
            <Bell />
            {unread > 0 && (
              <span className="tabular absolute -top-0.5 -right-0.5 flex h-4 min-w-4 items-center justify-center rounded-full bg-crit-solid px-1 text-[10px] font-semibold text-white">
                {unread > 99 ? "99+" : unread}
              </span>
            )}
          </IconButton>
        </PopoverTrigger>
      </Tooltip>
      <PopoverContent aria-label={t("common.notifications")} className="w-[min(26rem,calc(100vw-1rem))] p-2">
        <div className="flex items-center justify-between gap-2 px-2 pt-1 pb-2">
          <h2 className="text-sm font-semibold text-fg">{t("common.notifications")}</h2>
          <span className="flex items-center gap-1">
            {unread > 0 && (
              <Button size="sm" variant="ghost" onClick={() => void markRead({ all: true })}>
                <CheckCheck />
                {t("notify.centre.markAll")}
              </Button>
            )}
            {canSettings && (
              <Tooltip content={t("notify.centre.settings")}>
                <IconButton label={t("notify.centre.settings")} size="icon-sm" onClick={() => openApp("notifications")}>
                  <Settings2 />
                </IconButton>
              </Tooltip>
            )}
          </span>
        </div>
        {!data ? (
          <Skeleton className="m-2 h-16" />
        ) : (
          <ul className="max-h-[min(28rem,60dvh)] overflow-auto" aria-label={t("common.notifications")}>
            {data.items.length === 0 && <li className="px-2 pb-2 text-[13px] text-muted">{t("notify.centre.empty")}</li>}
            {data.items.map((n) => {
              const { icon: Icon, className } = levelLook[n.severity];
              return (
                <li key={n.id}>
                  <button type="button" onClick={() => open(n)} className="flex w-full gap-2.5 rounded-md px-2 py-2 text-left hover:bg-hover" data-unread={!n.read || undefined}>
                    <Icon className={cn("mt-0.5 size-4 shrink-0", className)} aria-hidden />
                    <span className="min-w-0 flex-1">
                      {/* The backend's message is English text for logs; the interface says it in the user's language. */}
                      <span className={cn("block text-[13px] text-fg", !n.read && "font-medium")}>
                        {t(`events.${n.type}`, { actor: n.actor, object: n.object?.id ?? "", defaultValue: n.message })}
                      </span>
                      <span className="block text-xs text-subtle">
                        {relativeTime(n.time)}
                        {n.object && ` · ${n.object.id}`}
                      </span>
                    </span>
                    {!n.read && <span className="mt-1.5 size-2 shrink-0 rounded-full bg-accent" aria-label={t("notify.centre.new")} role="img" />}
                  </button>
                </li>
              );
            })}
          </ul>
        )}
      </PopoverContent>
    </Popover>
  );
}

// ---- Command palette ----

const item = "flex h-10 cursor-default items-center gap-3 rounded-md px-3 text-sm text-fg outline-none select-none data-[selected=true]:bg-hover [&_svg]:size-4 [&_svg]:text-muted";

/**
 * Ctrl+K: every app, the actions the apps list in the registry and the common commands, by keyboard. An action
 * opens its app on the dialog of the action. Files, shares, users and settings are searched too.
 */
export function CommandPalette({ open, onOpenChange }: { open: boolean; onOpenChange: (open: boolean) => void }) {
  const { t, i18n } = useTranslation();
  const apps = useApps();
  const actions = useActions();
  const { setChoice } = useTheme();
  const admin = useIsAdmin();
  const run = (fn: () => void) => () => {
    onOpenChange(false);
    fn();
  };
  return (
    <Command.Dialog
      open={open}
      onOpenChange={onOpenChange}
      label={t("palette.label")}
      overlayClassName="fixed inset-0 z-50 animate-fade-in bg-overlay backdrop-blur-[2px]"
      contentClassName="fixed top-[15dvh] left-1/2 z-50 w-[calc(100vw-2rem)] max-w-xl -translate-x-1/2 animate-pop-in overflow-hidden rounded-xl border border-border bg-raised shadow-lg outline-none"
    >
      <div className="flex items-center gap-3 border-b border-border px-4">
        <Search className="size-4 shrink-0 text-subtle" aria-hidden />
        <Command.Input placeholder={t("palette.placeholder")} className="h-12 flex-1 bg-transparent text-sm text-fg outline-none placeholder:text-subtle" />
        <Kbd>Esc</Kbd>
      </div>
      <Command.List className="max-h-[50dvh] overflow-auto p-2 [&_[cmdk-group-heading]]:px-3 [&_[cmdk-group-heading]]:py-1.5 [&_[cmdk-group-heading]]:text-xs [&_[cmdk-group-heading]]:font-medium [&_[cmdk-group-heading]]:text-subtle">
        <Command.Empty className="px-3 py-6 text-center text-[13px] text-muted">{t("palette.empty")}</Command.Empty>
        <Command.Group heading={t("palette.apps")}>
          {apps.map((a) => (
            <Command.Item key={a.id} className={item} onSelect={run(() => openApp(a.id))}>
              <AppIcon app={a.id} size={22} />
              {t(`apps.${a.id}`)}
            </Command.Item>
          ))}
        </Command.Group>
        <Command.Group heading={t("palette.actions")}>
          {actions.map(({ app, action }) => (
            <Command.Item key={`${app}/${action.id}`} className={item} onSelect={run(() => openApp(app, action.id))}>
              <AppIcon app={app} size={22} />
              <span className="min-w-0 flex-1 truncate">{t(action.label)}</span>
              <span className="shrink-0 text-xs text-muted">{t(`apps.${app}`)}</span>
            </Command.Item>
          ))}
          {admin && (
            <Command.Item className={item} onSelect={run(startTestJob)}>
              <Play />
              {t("jobs.runTest")}
            </Command.Item>
          )}
          {(["system", ...themes.map((x) => x.id)] as const).map((id) => (
            <Command.Item key={id} className={item} onSelect={run(() => setChoice(id))}>
              <Palette />
              {t("theme.label")}: {t(id === "system" ? "theme.system" : `theme.names.${id}`)}
            </Command.Item>
          ))}
          {languages.map((l) => (
            <Command.Item key={l.code} className={item} onSelect={run(() => void i18n.changeLanguage(l.code))}>
              <Languages />
              {t("language.label")}: {l.name}
            </Command.Item>
          ))}
          <Command.Item className={item} onSelect={run(() => void logout())}>
            <LogOut />
            {t("auth.signOut")}
          </Command.Item>
        </Command.Group>
      </Command.List>
    </Command.Dialog>
  );
}
