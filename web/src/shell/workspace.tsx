// SPDX-License-Identifier: AGPL-3.0-only

// The workspace: top bar, navigation in groups, the tabs of the open apps, one app in view, the status bar.
// Nothing floats and nothing has to be arranged; the open tabs follow the user (preferences `tabs`).
import { Check, CircleUser, Languages, LogOut, Menu as MenuIcon, Monitor, Palette, PanelLeftClose, PanelLeftOpen, Search, X } from "lucide-react";
import { lazy, Suspense, useEffect, useMemo, useRef, useState } from "react";
import { useTranslation } from "react-i18next";

import { logout, setPrefs, usePrefs, useSession } from "@/api/client";
import { setLive, useLive } from "@/api/live";
import { languages } from "@/i18n";
import { AppHeader, appIcons, Logo, Wordmark, type AppId } from "@/ui/app";
import { Button, IconButton } from "@/ui/button";
import { cn } from "@/ui/cn";
import { Banner, Kbd, Skeleton, Spinner, StatusBadge } from "@/ui/feedback";
import { Menu, MenuContent, MenuItem, MenuLabel, MenuSeparator, MenuTrigger } from "@/ui/overlay";
import { isThemeChoice, themeAttributes, themes, useTheme, type ThemeId } from "@/ui/theme";

import { AccountDialog } from "./account";
import { CommandPalette, JobCentre, NotificationCentre } from "./centres";
import { IdentityConfirmation } from "./confirm";
import { apps, closeApp, navGroups, openApp, resetTabs, restoreTabs, useApps, useDeepLinks, useTabs } from "./registry";
import { StatusBar } from "./statusbar";

// Loaded only for administrators: everyone else never needs its code (it draws the pool wizard and the disk wipe).
const SetupAssistant = lazy(() => import("./assistant"));

/** Keeps language, theme and the folded navigation in the user's preferences, so they follow the user. */
function usePreferenceSync() {
  const { i18n } = useTranslation();
  const { choice, setChoice } = useTheme();
  const { data: prefs } = usePrefs();
  const applied = useRef(false);
  useEffect(() => {
    if (!prefs) return;
    if (!applied.current) {
      applied.current = true;
      if (isThemeChoice(prefs.theme)) setChoice(prefs.theme);
      if (prefs.language && languages.some((l) => l.code === prefs.language)) void i18n.changeLanguage(prefs.language);
      return;
    }
    if (prefs.theme !== choice || prefs.language !== i18n.language) setPrefs({ theme: choice, language: i18n.language });
  }, [prefs, choice, i18n, i18n.language, setChoice]);
}

/** Three dots of a theme: page, panel, accent. Drawn in the theme itself, so the picker shows what it chooses. */
function Swatch({ theme }: { theme: ThemeId }) {
  return (
    <span {...themeAttributes(theme)} aria-hidden className="flex shrink-0 -space-x-1">
      {["bg-bg", "bg-surface", "bg-accent"].map((c) => (
        <span key={c} className={cn("size-3.5 rounded-full border border-border", c)} />
      ))}
    </span>
  );
}

function ThemePicker() {
  const { t } = useTranslation();
  const { choice, setChoice, preview } = useTheme();
  const tick = (on: boolean) => (on ? <Check className="size-4 text-accent-text" aria-label={t("common.selected")} /> : undefined);
  return (
    <Menu onOpenChange={(open) => !open && preview(null)}>
      <MenuTrigger asChild>
        <IconButton label={t("theme.label")}>
          <Palette />
        </IconButton>
      </MenuTrigger>
      <MenuContent className="min-w-60">
        <MenuLabel>{t("theme.label")}</MenuLabel>
        <MenuItem icon={Monitor} onFocus={() => preview("system")} onSelect={() => setChoice("system")} shortcut={tick(choice === "system")}>
          {t("theme.system")}
        </MenuItem>
        <MenuSeparator />
        {themes.map(({ id }) => (
          <MenuItem key={id} onFocus={() => preview(id)} onSelect={() => setChoice(id)} shortcut={tick(choice === id)}>
            <Swatch theme={id} />
            {t(`theme.names.${id}`)}
          </MenuItem>
        ))}
      </MenuContent>
    </Menu>
  );
}

function UserMenu({ onAccount }: { onAccount: () => void }) {
  const { t, i18n } = useTranslation();
  const user = useSession().data?.user;
  return (
    <Menu>
      <MenuTrigger className="flex size-9 shrink-0 items-center justify-center rounded-full bg-selected text-xs font-semibold text-fg uppercase ring-1 ring-border">
        <span aria-hidden>{user?.username.slice(0, 2)}</span>
        <span className="sr-only">{t("shell.userMenu")}</span>
      </MenuTrigger>
      <MenuContent className="min-w-56">
        <MenuLabel>
          <span className="block text-sm font-medium text-fg">{user?.username}</span>
          {t(`roles.${user?.role ?? "user"}`)}
        </MenuLabel>
        <MenuItem icon={CircleUser} onSelect={onAccount}>
          {t("account.menu")}
        </MenuItem>
        <MenuSeparator />
        <MenuLabel>{t("language.label")}</MenuLabel>
        {languages.map((l) => (
          <MenuItem
            key={l.code}
            icon={Languages}
            onSelect={() => void i18n.changeLanguage(l.code)}
            shortcut={i18n.language === l.code ? <Check className="size-4 text-accent-text" aria-label={t("common.selected")} /> : undefined}
          >
            {l.name}
          </MenuItem>
        ))}
        <MenuSeparator />
        <MenuItem icon={LogOut} onSelect={() => void logout()}>
          {t("auth.signOut")}
        </MenuItem>
      </MenuContent>
    </Menu>
  );
}

function TopBar({ onSearch, onAccount, onMenu, menuOpen }: { onSearch: () => void; onAccount: () => void; onMenu: () => void; menuOpen: boolean }) {
  const { t } = useTranslation();
  const { online } = useLive();
  return (
    <header className="z-40 flex h-14 shrink-0 items-center gap-2 border-b border-border bg-surface px-2 sm:px-4">
      <IconButton label={t(menuOpen ? "shell.closeMenu" : "shell.openMenu")} className="md:hidden" onClick={onMenu} aria-expanded={menuOpen}>
        {menuOpen ? <X /> : <MenuIcon />}
      </IconButton>
      <div className="flex shrink-0 items-center gap-2.5 pr-2">
        <Logo size={28} />
        <Wordmark className="hidden sm:block" />
      </div>
      <button
        type="button"
        onClick={onSearch}
        className="mx-auto flex h-10 w-full max-w-md min-w-0 items-center gap-2.5 rounded-md border border-border bg-bg px-3 text-[13px] text-muted transition-colors duration-150 hover:border-border-strong"
      >
        <Search className="size-4 shrink-0" aria-hidden />
        <span className="min-w-0 flex-1 truncate text-left">{t("palette.placeholder")}</span>
        <span className="hidden gap-1 sm:flex">
          <Kbd>Ctrl</Kbd>
          <Kbd>K</Kbd>
        </span>
      </button>
      {!online && (
        <StatusBadge status="warn" className="hidden sm:inline-flex">
          {t("shell.reconnecting")}
        </StatusBadge>
      )}
      <div className="flex shrink-0 items-center gap-0.5">
        <JobCentre />
        <NotificationCentre />
        <ThemePicker />
        <UserMenu onAccount={onAccount} />
      </div>
    </header>
  );
}

/** The apps of the user in their groups. Folded to icons on request; a drawer over the content on a phone. */
function Navigation({ collapsed, onCollapse, drawer, onPick }: { collapsed: boolean; onCollapse: () => void; drawer: boolean; onPick: () => void }) {
  const { t } = useTranslation();
  const mine = useApps();
  const { active } = useTabs();
  const folded = collapsed && !drawer;
  return (
    <nav
      aria-label={t("shell.apps")}
      className={cn(
        "z-30 flex-col gap-4 overflow-y-auto border-r border-border bg-surface p-3",
        drawer ? "absolute inset-y-0 left-0 flex w-72 shadow-lg md:hidden" : "hidden md:flex",
        !drawer && (folded ? "w-[4.25rem]" : "w-60"),
      )}
    >
      {navGroups.map((g) => {
        const list = mine.filter((a) => a.group === g);
        if (!list.length) return null;
        return (
          <div key={g} className="flex flex-col gap-0.5">
            {g !== "home" && !folded && <h2 className="px-3 pb-1 text-[11px] font-medium tracking-[0.08em] text-muted uppercase">{t(`shell.groups.${g}`)}</h2>}
            {list.map((a) => {
              const Icon = appIcons[a.id];
              const on = a.id === active;
              return (
                <button
                  key={a.id}
                  type="button"
                  aria-current={on ? "page" : undefined}
                  aria-label={folded ? t(`apps.${a.id}`) : undefined}
                  title={folded ? t(`apps.${a.id}`) : undefined}
                  onClick={() => {
                    openApp(a.id);
                    onPick();
                  }}
                  className={cn(
                    "flex h-10 shrink-0 items-center gap-3 rounded-md px-3 text-left text-sm transition-colors duration-150",
                    on ? "bg-selected font-semibold text-fg" : "text-muted hover:bg-hover hover:text-fg",
                    folded && "justify-center px-0",
                  )}
                >
                  <Icon className={cn("size-[18px] shrink-0", on && "text-accent-text")} strokeWidth={1.8} aria-hidden />
                  {!folded && <span className="truncate">{t(`apps.${a.id}`)}</span>}
                </button>
              );
            })}
          </div>
        );
      })}
      {!drawer && (
        <IconButton label={t(collapsed ? "shell.expandNav" : "shell.collapseNav")} className="mt-auto self-start" onClick={onCollapse}>
          {collapsed ? <PanelLeftOpen /> : <PanelLeftClose />}
        </IconButton>
      )}
    </nav>
  );
}

function TabBar() {
  const { t } = useTranslation();
  const { open, active } = useTabs();
  return (
    <nav aria-label={t("shell.tabs")} className="flex shrink-0 items-end gap-1 overflow-x-auto border-b border-border bg-surface px-2 pt-2 sm:px-4">
      {open.map((id) => {
        const Icon = appIcons[id];
        const on = id === active;
        return (
          <div
            key={id}
            className={cn(
              "-mb-px flex shrink-0 items-center rounded-t-md border border-b-0 text-[13px] transition-colors duration-150",
              on ? "border-border bg-bg font-semibold text-fg" : "border-transparent text-muted hover:text-fg",
            )}
          >
            <button type="button" aria-current={on ? "page" : undefined} onClick={() => openApp(id)} className="flex h-10 items-center gap-2 pr-1 pl-3 whitespace-nowrap">
              <Icon className={cn("size-4", on && "text-accent-text")} aria-hidden />
              {t(`apps.${id}`)}
            </button>
            <button
              type="button"
              aria-label={t("shell.closeTab", { app: t(`apps.${id}`) })}
              onClick={() => closeApp(id)}
              className="mr-1 flex size-7 items-center justify-center rounded-sm text-muted transition-colors duration-150 hover:bg-hover hover:text-fg"
            >
              <X className="size-3.5" aria-hidden />
            </button>
          </div>
        );
      })}
    </nav>
  );
}

/** One open app. Tabs out of view stay drawn but hidden, so selection, filters and scroll survive a switch. */
function AppPane({ app, active }: { app: AppId; active: boolean }) {
  const { t } = useTranslation();
  const App = apps.find((d) => d.id === app)!.component;
  return (
    <section data-app={app} hidden={!active} aria-labelledby={`app-${app}-title`} className="@container flex h-full min-h-0 flex-col">
      <AppHeader app={app} title={t(`apps.${app}`)} id={`app-${app}-title`} />
      <div className="min-h-0 flex-1 overflow-auto">
        <Suspense
          fallback={
            <div className="grid gap-3 p-4 sm:grid-cols-2">
              <Skeleton className="h-40" />
              <Skeleton className="h-40" />
            </div>
          }
        >
          <App />
        </Suspense>
      </div>
    </section>
  );
}

function Panes() {
  const { open, active } = useTabs();
  return (
    <div className="relative min-h-0 flex-1 bg-bg">
      {open.map((id) => (
        <AppPane key={id} app={id} active={id === active} />
      ))}
    </div>
  );
}

function Shell() {
  const { t } = useTranslation();
  const prefs = usePrefs();
  const [palette, setPalette] = useState(false);
  const [account, setAccount] = useState(false);
  const [drawer, setDrawer] = useState(false);
  const user = useSession().data?.user;
  const mine = useApps();
  const allowed = useMemo(() => mine.map((a) => a.id), [mine]);
  const collapsed = prefs.data?.navCollapsed === true;
  useDeepLinks(allowed);

  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if ((e.ctrlKey || e.metaKey) && e.key.toLowerCase() === "k") {
        e.preventDefault();
        setPalette((v) => !v);
      }
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, []);

  return (
    <div className="flex h-dvh flex-col overflow-hidden bg-bg">
      <TopBar onSearch={() => setPalette(true)} onAccount={() => setAccount(true)} onMenu={() => setDrawer((v) => !v)} menuOpen={drawer} />
      {/* Stays until the second factor is on: an administrator with a password alone is the weakest point. */}
      {user?.role === "admin" && !user.totp_enabled && (
        <div className="z-30 shrink-0 bg-surface">
          <Banner
            status="warn"
            title={t("account.bannerTitle")}
            className="items-center rounded-none py-2"
            action={
              <Button size="sm" onClick={() => setAccount(true)}>
                {t("account.bannerAction")}
              </Button>
            }
          />
        </div>
      )}
      {/* The setup assistant sits beside the app on a wide screen and above it on a phone. */}
      <div className="relative flex min-h-0 flex-1 flex-col md:flex-row">
        <Navigation collapsed={collapsed} onCollapse={() => setPrefs({ navCollapsed: !collapsed })} drawer={false} onPick={() => undefined} />
        {drawer && <Navigation collapsed={false} onCollapse={() => undefined} drawer onPick={() => setDrawer(false)} />}
        <main className="order-last flex min-h-0 min-w-0 flex-1 flex-col md:order-none">
          <TabBar />
          <Panes />
        </main>
        {user?.role === "admin" && (
          <Suspense fallback={null}>
            <SetupAssistant />
          </Suspense>
        )}
      </div>
      <StatusBar />
      <CommandPalette open={palette} onOpenChange={setPalette} />
      <AccountDialog open={account} onOpenChange={setAccount} />
      <IdentityConfirmation />
    </div>
  );
}

export function Workspace() {
  const prefs = usePrefs();
  const mine = useApps();
  const [ready, setReady] = useState(false);
  usePreferenceSync();

  useEffect(() => {
    setLive(true);
    return () => {
      setLive(false);
      resetTabs();
    };
  }, []);

  // The open tabs come from the preferences: wait for them, or the first paint would be the default layout.
  useEffect(() => {
    if (ready || prefs.isPending) return;
    restoreTabs(prefs.data?.tabs, mine.map((a) => a.id));
    setReady(true);
  }, [ready, prefs.isPending, prefs.data, mine]);

  if (!ready) {
    return (
      <div className="flex h-dvh items-center justify-center text-accent-text" style={{ background: "var(--backdrop)" }}>
        <Spinner className="size-6" />
      </div>
    );
  }
  return <Shell />;
}
