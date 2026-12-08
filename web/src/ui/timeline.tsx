// SPDX-License-Identifier: AGPL-3.0-only

// A vertical time rail: days as headings on the rail, one dot per moment, the newest at the top.
import type { ReactNode } from "react";

import { cn } from "./cn";
import { Heading } from "./heading";

/** The list of days. Give it a name ("Snapshots of tank/media"). */
export function Timeline({ label, children, className }: { label: string; children: ReactNode; className?: string }) {
  return (
    <ol aria-label={label} className={cn("flex flex-col", className)}>
      {children}
    </ol>
  );
}

/** One day of the rail: its name, then its moments. */
export function TimelineDay({ label, aside, children }: { label: ReactNode; aside?: ReactNode; children: ReactNode }) {
  return (
    <li className="relative pb-4 last:pb-0">
      {/* The rail runs behind the heading and the dots, from this day to the next. */}
      <span aria-hidden className="absolute top-8 bottom-0 left-[calc(5.0625rem-0.5px)] w-px bg-border-strong" />
      <Heading className="relative flex items-center gap-3 pb-1.5">
        <span className="rounded-full border border-border bg-surface px-3 py-1 text-xs font-semibold text-fg shadow-xs first-letter:uppercase">{label}</span>
        {aside && <span className="text-xs font-normal text-subtle">{aside}</span>}
      </Heading>
      <ol className="flex flex-col">{children}</ol>
    </li>
  );
}

interface TimelineItemProps {
  /** Clock time, shown left of the rail. */
  time: ReactNode;
  /** The filled dot marks the moments made by a schedule; the hollow one, those made by hand. */
  tone?: "accent" | "neutral";
  title: ReactNode;
  /** Beside the title: the kind of moment. */
  badge?: ReactNode;
  /** Under the title: size, origin, notes. */
  children?: ReactNode;
  /** Right side: a menu. */
  action?: ReactNode;
}

export function TimelineItem({ time, tone = "neutral", title, badge, children, action }: TimelineItemProps) {
  return (
    <li className="group relative flex items-start gap-3 rounded-lg py-2 pr-1 transition-colors duration-150 hover:bg-hover">
      <span className="tabular w-16 shrink-0 pt-0.5 text-right text-xs whitespace-nowrap text-muted">{time}</span>
      <span
        aria-hidden
        className={cn(
          "relative mt-1 size-2.5 shrink-0 rounded-full",
          tone === "accent" ? "bg-accent" : "border-2 border-border-strong bg-surface",
        )}
      />
      <div className="flex min-w-0 flex-1 flex-col gap-0.5 pl-1">
        <div className="flex flex-wrap items-center gap-x-2 gap-y-1">
          <span className="min-w-0 text-[13px] font-medium break-all text-fg">{title}</span>
          {badge}
        </div>
        {children && <div className="flex flex-wrap items-center gap-x-3 gap-y-0.5 text-xs text-muted">{children}</div>}
      </div>
      {action && <div className="shrink-0">{action}</div>}
    </li>
  );
}
