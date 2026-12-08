// SPDX-License-Identifier: AGPL-3.0-only

// The app registry and the state of the workspace. An app is one entry in `apps`: the navigation, the tabs, the
// search and the deep links all read it, so a new app is one more entry. The open tabs are kept
// in the preferences of the user (`tabs`), so they follow the user to another browser.
import { lazy, useEffect, useRef, useSyncExternalStore, type ComponentType, type LazyExoticComponent } from "react";

import { setPrefs, useSession } from "@/api/client";
import type { AppId } from "@/ui/app";

/** The groups of the navigation, in order. `home` has no heading. */
export const navGroups = ["home", "data", "sharing", "safety", "system"] as const;
export type NavGroup = (typeof navGroups)[number];

/**
 * An action of an app the search can run. Running it opens the app with the intent `id`: the app shows the
 * dialog of the action, so what it asks and confirms is the same as from its own button.
 */
export interface AppAction {
  /** The intent the app acts on (`useIntent`). */
  id: string;
  /** The i18n key of its name: the text of its button in the app. */
  label: string;
  /** Only for administrators. */
  admin?: boolean;
  /** Only for users holding it. */
  capability?: string;
}

export interface AppDef {
  id: AppId;
  group: NavGroup;
  component: LazyExoticComponent<ComponentType>;
  /** Shown only to users holding it; an app without one is for everyone signed in. */
  capability?: string;
  /** What the search can run in this app. */
  actions?: AppAction[];
}

export const apps: AppDef[] = [
  { id: "overview", group: "home", component: lazy(() => import("@/apps/dashboard/dashboard")) },
  {
    id: "storage",
    group: "data",
    component: lazy(() => import("@/apps/storage/storage")),
    actions: [
      { id: "create-pool", label: "storage.pool.create", admin: true },
      { id: "new-dataset", label: "storage.dataset.new", admin: true },
    ],
  },
  {
    id: "snapshots",
    group: "data",
    component: lazy(() => import("@/apps/snapshots/snapshots")),
    actions: [{ id: "new-policy", label: "snapshots.policy.add", admin: true }],
  },
  { id: "files", group: "data", component: lazy(() => import("@/apps/files/files")), capability: "files.read" },
  {
    id: "shares",
    group: "sharing",
    component: lazy(() => import("@/apps/shares/shares")),
    actions: [{ id: "new-share", label: "shares.smb.new", admin: true }],
  },
  {
    id: "users",
    group: "sharing",
    component: lazy(() => import("@/apps/users/users")),
    capability: "users.read",
    actions: [{ id: "new-user", label: "users.new", admin: true }],
  },
  { id: "backup", group: "safety", component: lazy(() => import("@/apps/backup/backup")), capability: "backup.read" },
  {
    id: "cloudsync",
    group: "safety",
    component: lazy(() => import("@/apps/cloudsync/cloudsync")),
    capability: "cloudsync.read",
    actions: [{ id: "passphrase", label: "cloudsync.backup.setPassphrase", admin: true }],
  },
  { id: "guard", group: "safety", component: lazy(() => import("@/apps/guard/guard")), capability: "guard.read" },
  { id: "notifications", group: "system", component: lazy(() => import("@/apps/notifications/notifications")), capability: "notifications.write" },
  { id: "logs", group: "system", component: lazy(() => import("@/apps/logs/logs")), capability: "logs.read" },
  { id: "system", group: "system", component: lazy(() => import("@/apps/system/system")), capability: "system.read" },
];

const isApp = (id: unknown): id is AppId => apps.some((a) => a.id === id);

/** The apps the signed-in user may open. */
export function useApps(): AppDef[] {
  const caps = useSession().data?.user.capabilities;
  return apps.filter((a) => !a.capability || caps?.includes(a.capability));
}

/** The actions the signed-in user may run from the search, each with its app. */
export function useActions(): { app: AppId; action: AppAction }[] {
  const user = useSession().data?.user;
  return useApps().flatMap((a) =>
    (a.actions ?? [])
      .filter((x) => (!x.admin || user?.role === "admin") && (!x.capability || user?.capabilities.includes(x.capability)))
      .map((action) => ({ app: a.id, action })),
  );
}

// ---- Intents: what an app should show when it is opened from somewhere else ----

const intents = new Map<AppId, unknown>();
const intentListeners = new Set<() => void>();

export function setAppIntent(app: AppId, intent: unknown) {
  intents.set(app, intent);
  for (const l of intentListeners) l();
}

/** The pending intent of an app, or undefined; `take` removes it so it is acted on once. */
export function useAppIntent<T>(app: AppId): [T | undefined, () => void] {
  const intent = useSyncExternalStore(
    (cb) => {
      intentListeners.add(cb);
      return () => intentListeners.delete(cb);
    },
    () => intents.get(app) as T | undefined,
  );
  return [intent, () => setAppIntent(app, undefined)];
}

/**
 * Acts on the intents of `app` that `accept` takes, once each: the app root moves to the right section, the
 * section opens its dialog and removes the intent (the setup assistant opens "create a pool" this way).
 */
export function useIntent(app: AppId, accept: readonly string[], act: (intent: string) => void, take = true) {
  const [intent, takeIntent] = useAppIntent<string>(app);
  const run = useRef(act);
  run.current = act;
  useEffect(() => {
    if (typeof intent !== "string" || !accept.includes(intent)) return;
    run.current(intent);
    if (take) takeIntent();
  }, [intent, take]);
}

// ---- Tabs ----

export interface Tabs {
  /** In the order they were opened. */
  open: AppId[];
  /** The tab in view; always one of `open`. */
  active: AppId;
}

const firstVisit: Tabs = { open: ["overview"], active: "overview" };
let tabs: Tabs = firstVisit;
let restored = false;
const tabListeners = new Set<() => void>();
// The open tabs in the order they were last in view, the latest at the end. Kept for this visit only: closing the
// tab in view hands the view back to the one the user came from.
let viewed: AppId[] = [firstVisit.active];

function noteViewed() {
  viewed = [...viewed.filter((a) => a !== tabs.active && tabs.open.includes(a)), tabs.active];
}

function setTabs(next: Tabs) {
  if (next === tabs) return;
  tabs = next;
  noteViewed();
  for (const l of tabListeners) l();
  if (restored) setPrefs({ tabs });
  writeHash(next.active);
}

/** The open tabs and the one in view. */
export function useTabs(): Tabs {
  return useSyncExternalStore(
    (cb) => {
      tabListeners.add(cb);
      return () => tabListeners.delete(cb);
    },
    () => tabs,
  );
}

/**
 * Brings an app into view, opening its tab when it has none. With an intent, the app shows what the intent says
 * (a section, a dialog, an object) as soon as it is drawn.
 */
export function openApp(app: AppId, intent?: unknown) {
  if (intent !== undefined) setAppIntent(app, intent);
  setTabs(tabs.open.includes(app) ? (tabs.active === app ? tabs : { ...tabs, active: app }) : { open: [...tabs.open, app], active: app });
}

/**
 * Closes a tab. When it was the one in view, the tab the user came from comes back into view (the one beside it
 * when none was viewed in this visit). The last tab cannot be closed: Overview takes its place.
 */
export function closeApp(app: AppId) {
  const at = tabs.open.indexOf(app);
  if (at < 0) return;
  const open = tabs.open.filter((a) => a !== app);
  if (!open.length) return setTabs(firstVisit);
  if (tabs.active !== app) return setTabs({ open, active: tabs.active });
  const before = viewed.filter((a) => a !== app && open.includes(a)).at(-1);
  setTabs({ open, active: before ?? open[Math.min(at, open.length - 1)]! });
}

/**
 * The tabs saved in the preferences, minus apps that do not exist or the user may not open, then the deep link
 * of the address on top. Called once when the workspace is drawn; anything unknown is ignored.
 */
export function restoreTabs(saved: unknown, allowed: AppId[]) {
  const ok = (id: unknown): id is AppId => isApp(id) && allowed.includes(id);
  const s = saved as Partial<Tabs> | undefined;
  const open = Array.isArray(s?.open) ? [...new Set(s.open.filter(ok))] : [];
  const fallback = allowed.includes("overview") ? "overview" : allowed[0];
  tabs = open.length ? { open, active: ok(s?.active) && open.includes(s.active) ? s.active : open[0]! } : fallback ? { open: [fallback], active: fallback } : firstVisit;
  restored = true;
  viewed = [tabs.active];
  const link = readHash();
  if (link && ok(link.app)) openApp(link.app, link.intent);
  else writeHash(tabs.active);
  for (const l of tabListeners) l();
}

/** Forgets the tabs of the user who signed out. */
export function resetTabs() {
  restored = false;
  tabs = firstVisit;
  viewed = [tabs.active];
}

// ---- Deep links: #/<app> or #/<app>/<intent> ----

function readHash(): { app: string; intent?: string } | null {
  const m = /^#\/([a-z]+)(?:\/(.+))?$/.exec(location.hash);
  if (!m) return null;
  return { app: m[1]!, intent: m[2] ? decodeURIComponent(m[2]) : undefined };
}

function writeHash(app: AppId) {
  if (!restored || readHash()?.app === app) return;
  history.replaceState(history.state, "", `#/${app}`);
}

/** Follows a link to `#/<app>[/<intent>]` typed or clicked while the workspace is open. */
export function useDeepLinks(allowed: AppId[]) {
  useEffect(() => {
    const onHash = () => {
      const link = readHash();
      if (link && isApp(link.app) && allowed.includes(link.app)) openApp(link.app, link.intent);
    };
    window.addEventListener("hashchange", onHash);
    return () => window.removeEventListener("hashchange", onHash);
  }, [allowed]);
}
