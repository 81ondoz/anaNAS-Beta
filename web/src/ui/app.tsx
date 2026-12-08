// SPDX-License-Identifier: AGPL-3.0-only

// The parts every app is drawn with in the workspace: the brand mark, the icon of each app, the header of an app,
// its sections and the title of a section. The shell (web/src/shell/) places them; an app never styles its own frame.
import {
  Bell,
  Camera,
  CloudCog,
  FolderOpen,
  HardDrive,
  LayoutDashboard,
  ScrollText,
  Settings,
  Share2,
  ShieldCheck,
  ShieldHalf,
  Users,
  type LucideIcon,
} from "lucide-react";
import { useId, type ReactNode } from "react";

import { cn } from "./cn";
import { HeadingScope } from "./heading";

// ---- Brand ----

/**
 * The anaNAS mark: a pineapple whose body is a stack of three drive bays. One colour, the accent of the theme
 * unless `className` sets another text colour. The coloured version is `web/public/favicon.svg`.
 */
export function Logo({ size = 28, className }: { size?: number; className?: string }) {
  const id = useId();
  return (
    <svg width={size} height={size} viewBox="0 0 26 26" className={cn("shrink-0 text-accent", className)} role="img" aria-label="anaNAS">
      <defs>
        <clipPath id={`${id}body`}>
          <ellipse cx="13" cy="16.6" rx="7.4" ry="8.4" />
        </clipPath>
        <mask id={`${id}lights`}>
          <rect width="26" height="26" fill="#fff" />
          <circle cx="16.7" cy="10.9" r=".9" fill="#000" />
          <circle cx="17.8" cy="16.65" r=".9" fill="#000" />
          <circle cx="16.7" cy="22.4" r=".9" fill="#000" />
        </mask>
      </defs>
      <g fill="currentColor">
        <path d="M13 8.9c-2.6-2.4-2.5-6.3 0-8.9 2.5 2.6 2.6 6.5 0 8.9z" />
        <path d="M11.9 9c-3.4-.3-6.1-2.7-6.7-6 3.3.3 6 2.6 6.7 6z" />
        <path d="M14.1 9c3.4-.3 6.1-2.7 6.7-6-3.3.3-6 2.6-6.7 6z" />
        <g clipPath={`url(#${id}body)`} mask={`url(#${id}lights)`}>
          <rect x="5" y="8.2" width="16" height="4.9" rx="1.2" />
          <rect x="5" y="14.2" width="16" height="4.9" rx="1.2" />
          <rect x="5" y="20.2" width="16" height="4.9" rx="1.2" />
        </g>
      </g>
    </svg>
  );
}

/** The name beside the mark: "ana" regular and "NAS" semibold in the title font. It is text, never a picture. */
export function Wordmark({ className }: { className?: string }) {
  return (
    <span className={cn("font-display text-[17px] tracking-tight text-fg", className)}>
      <span className="font-normal">ana</span>
      <span className="font-semibold">NAS</span>
    </span>
  );
}

// ---- Apps ----

export type AppId =
  | "overview"
  | "storage"
  | "snapshots"
  | "files"
  | "shares"
  | "users"
  | "backup"
  | "cloudsync"
  | "guard"
  | "notifications"
  | "logs"
  | "system";

/** One line icon per app, the same in the navigation, the tabs, the search and the header of the app. */
export const appIcons: Record<AppId, LucideIcon> = {
  overview: LayoutDashboard,
  storage: HardDrive,
  snapshots: Camera,
  files: FolderOpen,
  shares: Share2,
  users: Users,
  backup: ShieldCheck,
  cloudsync: CloudCog,
  guard: ShieldHalf,
  notifications: Bell,
  logs: ScrollText,
  system: Settings,
};

/** The icon of an app on a soft tile of the accent colour: the search, the header of an app, the kit. */
export function AppIcon({ app, size = 32, className }: { app: AppId; size?: number; className?: string }) {
  const Icon = appIcons[app];
  return (
    <span
      aria-hidden
      className={cn("inline-flex shrink-0 items-center justify-center rounded-md bg-accent-soft text-accent-text", className)}
      style={{ width: size, height: size }}
    >
      <Icon style={{ width: size * 0.55, height: size * 0.55 }} strokeWidth={1.8} />
    </span>
  );
}

/** The top of an app in the workspace: its icon and title, and the main action when it has one. */
export function AppHeader({ app, title, action, id }: { app: AppId; title: ReactNode; action?: ReactNode; id?: string }) {
  return (
    <header className="flex shrink-0 flex-wrap items-center gap-x-4 gap-y-2 px-4 pt-4 pb-3 @2xl:px-6 @2xl:pt-5">
      <AppIcon app={app} size={36} />
      <h1 id={id} className="min-w-0 flex-1 truncate font-display text-xl font-semibold tracking-tight text-fg">
        {title}
      </h1>
      {action && <div className="flex shrink-0 flex-wrap items-center gap-2">{action}</div>}
    </header>
  );
}

/** One entry of an app's sections. */
export function SidebarItem({ icon: Icon, active, children, onClick }: { icon: LucideIcon; active?: boolean; children: ReactNode; onClick?: () => void }) {
  return (
    <button
      type="button"
      onClick={onClick}
      aria-current={active ? "page" : undefined}
      className={cn(
        "flex h-9 items-center gap-2 rounded-full border px-3.5 text-left text-[13px] whitespace-nowrap transition-colors duration-150",
        active ? "border-accent bg-accent-soft font-semibold text-fg" : "border-border bg-surface text-muted hover:border-border-strong hover:text-fg",
      )}
    >
      <Icon className={cn("size-4 shrink-0", active && "text-accent-text")} aria-hidden />
      <span className="truncate">{children}</span>
    </button>
  );
}

interface AppSectionsProps<T extends string> {
  /** Accessible name of the navigation, such as "Storage sections". */
  label: string;
  sections: { id: T; label: string; icon: LucideIcon }[];
  value: T;
  onChange: (id: T) => void;
  children: ReactNode;
}

/** The body of an app with sections: a row of pills under the header of the app, the content below it. */
export function AppSections<T extends string>({ label, sections, value, onChange, children }: AppSectionsProps<T>) {
  return (
    <div className="@container flex h-full min-h-0 flex-col">
      <nav aria-label={label} className="flex shrink-0 gap-2 overflow-x-auto px-4 pb-3 @2xl:px-6 [&>button]:shrink-0">
        {sections.map((s) => (
          <SidebarItem key={s.id} icon={s.icon} active={s.id === value} onClick={() => onChange(s.id)}>
            {s.label}
          </SidebarItem>
        ))}
      </nav>
      {/* The scrolling part takes the focus itself, so the keyboard scrolls a section that has nothing to focus. */}
      <div
        role="group"
        aria-label={sections.find((s) => s.id === value)?.label}
        tabIndex={0}
        className="min-h-0 min-w-0 flex-1 overflow-auto border-t border-border focus-visible:outline-2 focus-visible:-outline-offset-2 focus-visible:outline-accent"
      >
        {children}
      </div>
    </div>
  );
}

/** One section of an app: what it is, its main action, then the content. */
export function AppSection({ title, description, action, children }: { title: ReactNode; description?: ReactNode; action?: ReactNode; children: ReactNode }) {
  return (
    <div className="@container flex flex-col gap-4 p-4 @2xl:px-6 @2xl:py-5">
      <header className="flex flex-wrap items-start justify-between gap-x-4 gap-y-3">
        <div className="min-w-0 flex-1 basis-64">
          <h2 className="text-[15px] font-semibold tracking-tight text-fg">{title}</h2>
          {description && <p className="mt-0.5 max-w-2xl text-[13px] text-muted">{description}</p>}
        </div>
        {action && <div className="flex shrink-0 flex-wrap items-center gap-2">{action}</div>}
      </header>
      <HeadingScope level={3}>{children}</HeadingScope>
    </div>
  );
}
