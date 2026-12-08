// SPDX-License-Identifier: AGPL-3.0-only

// A checklist of steps, each a disclosure: number, title and status on one line, the body below when opened. Used
// by the setup assistant and anything else that leads through steps that can be done in any order.
import type { LucideIcon } from "lucide-react";
import type { ReactNode } from "react";

import { cn } from "./cn";
import { StatusBadge, type Status } from "./feedback";
import { Heading } from "./heading";

export interface ChecklistItem {
  id: string;
  title: ReactNode;
  icon?: LucideIcon;
  status: Status;
  statusLabel: string;
  children: ReactNode;
}

interface ChecklistProps {
  items: ChecklistItem[];
  /** The id of the open step; null keeps every step folded. */
  open: string | null;
  onOpenChange: (id: string | null) => void;
  className?: string;
}

/** An ordered list of steps; one is open at a time and every header is a button that opens or folds it. */
export function Checklist({ items, open, onOpenChange, className }: ChecklistProps) {
  return (
    <ol className={cn("flex flex-col gap-1", className)}>
      {items.map((item, i) => {
        const Icon = item.icon;
        const expanded = open === item.id;
        return (
          <li key={item.id} className={cn("rounded-lg transition-colors duration-150", expanded && "bg-sunken/60")}>
            <Heading>
              <button
                type="button"
                aria-expanded={expanded}
                aria-controls={`checklist-${item.id}`}
                onClick={() => onOpenChange(expanded ? null : item.id)}
                className="flex w-full items-center gap-3 rounded-lg px-2.5 py-2 text-left hover:bg-hover focus-visible:outline-2 focus-visible:outline-accent"
              >
                {Icon && <Icon className="size-4 shrink-0 text-muted" aria-hidden />}
                <span className="min-w-0 flex-1 text-[13px] font-medium text-fg">
                  {i + 1}. {item.title}
                </span>
                <StatusBadge status={item.status}>{item.statusLabel}</StatusBadge>
              </button>
            </Heading>
            {expanded && (
              <div id={`checklist-${item.id}`} className="px-2.5 pt-1 pb-3 text-[13px] text-fg">
                {item.children}
              </div>
            )}
          </li>
        );
      })}
    </ol>
  );
}
