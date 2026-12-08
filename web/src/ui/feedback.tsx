// SPDX-License-Identifier: AGPL-3.0-only

import { AlertTriangle, CheckCircle2, CircleDashed, Info, LoaderCircle, XCircle, type LucideIcon } from "lucide-react";
import type { HTMLAttributes, ReactNode } from "react";
import { useTranslation } from "react-i18next";

import { cn } from "./cn";
import { Heading } from "./heading";

/** The five states every pool, disk, service and job maps to. */
export type Status = "ok" | "warn" | "crit" | "info" | "idle";

const statusStyle: Record<Status, { soft: string; dot: string; text: string; solid: string; icon: LucideIcon }> = {
  ok: { soft: "bg-ok-soft", dot: "bg-ok", text: "text-ok-text", solid: "bg-ok", icon: CheckCircle2 },
  warn: { soft: "bg-warn-soft", dot: "bg-warn", text: "text-warn-text", solid: "bg-warn", icon: AlertTriangle },
  crit: { soft: "bg-crit-soft", dot: "bg-crit", text: "text-crit-text", solid: "bg-crit", icon: XCircle },
  info: { soft: "bg-info-soft", dot: "bg-info", text: "text-info-text", solid: "bg-info", icon: Info },
  idle: { soft: "bg-idle-soft", dot: "bg-idle", text: "text-idle-text", solid: "bg-idle", icon: CircleDashed },
};

export function statusClasses(status: Status) {
  return statusStyle[status];
}

export function Spinner({ className, label }: { className?: string; label?: string }) {
  const { t } = useTranslation();
  return (
    <LoaderCircle
      role="status"
      aria-label={label ?? t("common.loading")}
      className={cn("size-4 animate-spin-slow text-current", className)}
    />
  );
}

interface StatusBadgeProps {
  status: Status;
  /** Text of the badge; defaults to the translated name of the status. */
  children?: ReactNode;
  /** A pulsing dot for something happening right now (a running job, a resilver). */
  live?: boolean;
  className?: string;
}

/** The one badge used for the state of anything: same colour, same shape, everywhere. */
export function StatusBadge({ status, children, live, className }: StatusBadgeProps) {
  const { t } = useTranslation();
  const s = statusStyle[status];
  return (
    <span
      className={cn(
        "inline-flex h-6 max-w-full items-center gap-1.5 rounded-full px-2.5 text-xs font-medium whitespace-nowrap",
        s.soft,
        s.text,
        className,
      )}
    >
      <span className="relative flex size-1.5 shrink-0">
        {live && <span className={cn("absolute inline-flex size-full animate-ping rounded-full opacity-70", s.dot)} />}
        <span className={cn("relative inline-flex size-1.5 rounded-full", s.dot)} />
      </span>
      {/* A long text (a path, a name) is cut where the badge has no room, never drawn outside it. */}
      <span className="truncate">{children ?? t(`status.${status}`)}</span>
    </span>
  );
}

/** A small coloured dot with an accessible name, for dense lists where a badge would be too heavy. */
export function StatusDot({ status, label, className }: { status: Status; label?: string; className?: string }) {
  const { t } = useTranslation();
  return (
    <span
      role="img"
      aria-label={label ?? t(`status.${status}`)}
      className={cn("inline-block size-2 shrink-0 rounded-full", statusStyle[status].dot, className)}
    />
  );
}

/** A neutral label: a count, a role, a protocol. Not for states (use StatusBadge). */
export function Badge({ className, tone = "neutral", ...props }: HTMLAttributes<HTMLSpanElement> & { tone?: "neutral" | "accent" }) {
  return (
    <span
      className={cn(
        "inline-flex h-5 items-center rounded-sm px-1.5 text-[11px] font-medium tracking-wide whitespace-nowrap",
        tone === "accent" ? "bg-accent-soft text-accent-text" : "bg-idle-soft text-muted",
        className,
      )}
      {...props}
    />
  );
}

export function Kbd({ children, className }: { children: ReactNode; className?: string }) {
  return (
    <kbd
      className={cn(
        "inline-flex h-5 min-w-5 items-center justify-center rounded-xs border border-border bg-sunken px-1 font-sans text-[11px] font-medium text-muted",
        className,
      )}
    >
      {children}
    </kbd>
  );
}

interface ProgressProps {
  /** 0–100; omit for an indeterminate bar. */
  value?: number;
  status?: Status;
  label: string;
  className?: string;
}

export function Progress({ value, status = "info", label, className }: ProgressProps) {
  const pct = value === undefined ? undefined : Math.max(0, Math.min(100, value));
  return (
    <div
      role="progressbar"
      aria-label={label}
      aria-valuemin={0}
      aria-valuemax={100}
      aria-valuenow={pct}
      className={cn("relative h-1.5 w-full overflow-hidden rounded-full bg-idle-soft", className)}
    >
      {pct === undefined ? (
        <span className={cn("absolute inset-y-0 w-2/5 animate-indeterminate rounded-full", statusStyle[status].solid)} />
      ) : (
        <span
          className={cn("absolute inset-y-0 left-0 rounded-full transition-[width] duration-300 ease-out", statusStyle[status].solid)}
          style={{ width: `${pct}%` }}
        />
      )}
    </div>
  );
}

/** Placeholder with the shape of the content that is loading. */
export function Skeleton({ className }: { className?: string }) {
  return (
    <div
      aria-hidden
      className={cn(
        "animate-shimmer rounded-md bg-[linear-gradient(90deg,var(--idle-soft)_25%,var(--hover)_50%,var(--idle-soft)_75%)] bg-[length:200%_100%]",
        className,
      )}
    />
  );
}

interface BannerProps {
  status: Exclude<Status, "idle">;
  title: ReactNode;
  children?: ReactNode;
  /** Buttons or links; a banner about a problem should always offer the way out. */
  action?: ReactNode;
  className?: string;
}

/** An inline message that stays in the page: a warning about a pool, an explanation, a failed request. */
export function Banner({ status, title, children, action, className }: BannerProps) {
  const s = statusStyle[status];
  const Icon = s.icon;
  return (
    <div
      role={status === "crit" || status === "warn" ? "alert" : "status"}
      className={cn("flex gap-3 rounded-lg border border-transparent p-3.5", s.soft, className)}
    >
      <Icon className={cn("mt-0.5 size-4 shrink-0", s.text)} aria-hidden />
      <div className="min-w-0 flex-1">
        <p className={cn("text-sm font-medium", s.text)}>{title}</p>
        {children && <div className="mt-0.5 text-[13px] text-fg/80">{children}</div>}
      </div>
      {action && <div className="flex shrink-0 items-start gap-2">{action}</div>}
    </div>
  );
}

interface EmptyStateProps {
  icon: LucideIcon;
  title: ReactNode;
  children?: ReactNode;
  /** The next step. An empty state without one is a dead end, so this is required. */
  action: ReactNode;
  className?: string;
}

export function EmptyState({ icon: Icon, title, children, action, className }: EmptyStateProps) {
  return (
    <div className={cn("flex flex-col items-center justify-center px-6 py-10 text-center", className)}>
      <div className="mb-4 flex size-12 items-center justify-center rounded-xl bg-accent-soft text-accent-text">
        <Icon className="size-6" aria-hidden />
      </div>
      <Heading className="text-[15px] font-semibold text-fg">{title}</Heading>
      {children && <p className="mt-1 max-w-sm text-[13px] text-muted">{children}</p>}
      <div className="mt-5 flex flex-wrap items-center justify-center gap-2">{action}</div>
    </div>
  );
}
