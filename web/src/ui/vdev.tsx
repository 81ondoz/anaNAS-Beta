// SPDX-License-Identifier: AGPL-3.0-only

// The layout of a pool as a diagram: groups (mirror, RAID-Z) drawn as frames that hold their disks, each disk
// drawn as a drive bay with a status light. The same bay is the card of a disk in the disk list.
import type { ReactNode } from "react";

import { cn } from "./cn";
import { Progress, StatusDot, statusClasses, type Status } from "./feedback";

interface DiskBayProps {
  /** Colour of the light on the left edge. */
  status: Status;
  /** What the light means, for screen readers ("Online", "Rebuilding"). */
  statusLabel: string;
  /** First line: the device or the model. */
  name: ReactNode;
  /** Under the name: the state in words, size, serial. */
  children?: ReactNode;
  /** Right side: a menu or a badge. Not together with onClick. */
  action?: ReactNode;
  /** 0–100 while data is being copied onto this disk; the light pulses and a bar shows how far it is. */
  progress?: number;
  /** Makes the whole bay a button, for lists where a disk can be chosen. */
  onClick?: () => void;
  selected?: boolean;
  className?: string;
}

export function DiskBay({ status, statusLabel, name, children, action, progress, onClick, selected, className }: DiskBayProps) {
  const s = statusClasses(status);
  const Comp = onClick ? "button" : "div";
  return (
    <Comp
      {...(onClick ? { type: "button" as const, onClick, "aria-pressed": selected } : {})}
      className={cn(
        "relative flex min-w-0 items-start gap-2 overflow-hidden rounded-lg border bg-surface py-2.5 pr-2 pl-4 text-left shadow-xs transition-colors duration-150",
        progress !== undefined ? "border-info/50" : selected ? "border-accent bg-accent-soft" : "border-border",
        onClick && !selected && "hover:border-border-strong hover:bg-hover",
        className,
      )}
    >
      <span role="img" aria-label={statusLabel} className={cn("absolute inset-y-0 left-0 w-1", s.solid, progress !== undefined && "animate-pulse")} />
      <span className="flex min-w-0 flex-1 flex-col gap-1">
        <span className="block truncate text-[13px] font-medium text-fg">{name}</span>
        {children}
        {progress !== undefined && <Progress value={progress} label={statusLabel} className="mt-1" />}
      </span>
      {action && <span className="-my-1 shrink-0">{action}</span>}
    </Comp>
  );
}

interface VdevGroupProps {
  /** The kind of group in words: "Mirror", "RAID-Z1", "Single disk". */
  label: ReactNode;
  /** The ZFS name of the group, shown in monospace: "mirror-0". */
  caption?: ReactNode;
  /** What the group gives: "survives 1 disk failure". */
  note?: ReactNode;
  status: Status;
  statusLabel: string;
  /** DiskBays, or another VdevGroup for a disk that is being replaced. */
  children: ReactNode;
  className?: string;
}

/** A frame around the disks that protect each other. */
export function VdevGroup({ label, caption, note, status, statusLabel, children, className }: VdevGroupProps) {
  return (
    <div role="group" className={cn("col-span-full rounded-xl border border-dashed border-border-strong bg-sunken/60 p-2.5", className)}>
      <div className="mb-2 flex flex-wrap items-center gap-x-2 gap-y-0.5 px-1 text-xs">
        <span className="font-semibold text-fg">{label}</span>
        {caption && <code className="text-[11px] text-subtle">{caption}</code>}
        {note && <span className="text-muted">· {note}</span>}
        <span className="ml-auto inline-flex items-center gap-1.5 text-muted">
          <StatusDot status={status} label={statusLabel} />
          <span aria-hidden>{statusLabel}</span>
        </span>
      </div>
      <div className="grid grid-cols-[repeat(auto-fill,minmax(min(100%,13rem),1fr))] gap-2">{children}</div>
    </div>
  );
}
