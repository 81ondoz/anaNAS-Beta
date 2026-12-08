// SPDX-License-Identifier: AGPL-3.0-only

import { Check } from "lucide-react";
import { Tabs as TabsPrimitive } from "radix-ui";
import { useEffect, useRef, type HTMLAttributes, type ReactNode, type TdHTMLAttributes, type ThHTMLAttributes } from "react";

import { cn } from "./cn";
import { Heading, HeadingScope } from "./heading";

// ---- Card ----

interface CardProps extends Omit<HTMLAttributes<HTMLDivElement>, "title"> {
  title?: ReactNode;
  /** Right side of the header: a badge, a range selector, a menu. */
  aside?: ReactNode;
  /** Remove the body padding, for tables and charts that reach the edges. */
  flush?: boolean;
  /** Level of the title, where it must differ from the one of the place the card is drawn in (`Heading`). */
  level?: 2 | 3;
}

/** The surface of every widget and panel. */
export function Card({ title, aside, flush, level, className, children, ...props }: CardProps) {
  return (
    <section className={cn("flex flex-col rounded-lg border border-border bg-surface shadow-sm", className)} {...props}>
      {(title || aside) && (
        <header className="flex min-h-11 items-center justify-between gap-3 px-4 pt-3 pb-1">
          {title ? (
            <HeadingScope level={level}>
              <Heading className="min-w-0 truncate text-[13px] font-semibold text-fg">{title}</Heading>
            </HeadingScope>
          ) : (
            <span />
          )}
          {aside && <div className="flex shrink-0 items-center gap-2">{aside}</div>}
        </header>
      )}
      <div className={cn("min-h-0 flex-1", !flush && "p-4", !flush && (title || aside) && "pt-2")}>
        {title ? (
          <HeadingScope level={level && level + 1} below>
            {children}
          </HeadingScope>
        ) : (
          children
        )}
      </div>
    </section>
  );
}

/** One figure with its label: the building block of dashboards. */
export function Stat({ label, value, unit, hint, className }: { label: ReactNode; value: ReactNode; unit?: ReactNode; hint?: ReactNode; className?: string }) {
  return (
    <div className={cn("flex min-w-0 flex-col", className)}>
      <span className="truncate text-xs text-muted">{label}</span>
      <span className="tabular text-2xl leading-8 font-semibold tracking-tight text-fg">
        {value}
        {unit && <span className="ml-1 text-sm font-medium text-muted">{unit}</span>}
      </span>
      {hint && <span className="truncate text-xs text-subtle">{hint}</span>}
    </div>
  );
}

export function Separator({ className }: { className?: string }) {
  return <hr className={cn("border-0 border-t border-border", className)} />;
}

/** Label–value pairs for a details panel. */
export function DetailList({ items, className }: { items: { label: ReactNode; value: ReactNode; mono?: boolean }[]; className?: string }) {
  return (
    <dl className={cn("grid grid-cols-[auto_1fr] gap-x-6 gap-y-2 text-[13px]", className)}>
      {items.map((item, i) => (
        <div key={i} className="contents">
          <dt className="text-muted">{item.label}</dt>
          <dd className={cn("min-w-0 truncate text-right text-fg", item.mono && "font-mono text-xs leading-5")}>{item.value}</dd>
        </div>
      ))}
    </dl>
  );
}

// ---- Tabs ----

export const Tabs = TabsPrimitive.Root;

export function TabsList({ className, ...props }: TabsPrimitive.TabsListProps) {
  return <TabsPrimitive.List className={cn("flex gap-5 border-b border-border", className)} {...props} />;
}

export function TabsTrigger({ className, ...props }: TabsPrimitive.TabsTriggerProps) {
  return (
    <TabsPrimitive.Trigger
      className={cn(
        "relative -mb-px h-9 border-b-2 border-transparent text-sm font-medium text-muted transition-colors duration-150 hover:text-fg data-[state=active]:border-accent data-[state=active]:text-fg",
        className,
      )}
      {...props}
    />
  );
}

export function TabsContent({ className, ...props }: TabsPrimitive.TabsContentProps) {
  return <TabsPrimitive.Content className={cn("pt-4 outline-none", className)} {...props} />;
}

// ---- Table ----

// Where a table has less than 36rem (a phone, a narrow panel) it is drawn as cards: one per row, each value on a
// line of its own after the name of its column, the first column as the title of the card. Written once here, as
// rules on what is inside the table, so every table of every app follows.
const cards = [
  "@max-[36rem]/table:block",
  "@max-[36rem]/table:[&>thead]:hidden",
  "@max-[36rem]/table:[&>tbody]:flex @max-[36rem]/table:[&>tbody]:flex-col @max-[36rem]/table:[&>tbody]:gap-2 @max-[36rem]/table:[&>tbody]:p-3",
  "@max-[36rem]/table:[&>tbody>tr]:block @max-[36rem]/table:[&>tbody>tr]:rounded-lg @max-[36rem]/table:[&>tbody>tr]:border @max-[36rem]/table:[&>tbody>tr]:border-border @max-[36rem]/table:[&>tbody>tr]:px-3 @max-[36rem]/table:[&>tbody>tr]:py-1.5 @max-[36rem]/table:[&>tbody>tr:last-child]:border",
  "@max-[36rem]/table:[&>tbody>tr>td]:flex @max-[36rem]/table:[&>tbody>tr>td]:h-auto @max-[36rem]/table:[&>tbody>tr>td]:min-h-8 @max-[36rem]/table:[&>tbody>tr>td]:w-auto @max-[36rem]/table:[&>tbody>tr>td]:flex-wrap @max-[36rem]/table:[&>tbody>tr>td]:items-center @max-[36rem]/table:[&>tbody>tr>td]:justify-end @max-[36rem]/table:[&>tbody>tr>td]:gap-x-3 @max-[36rem]/table:[&>tbody>tr>td]:px-0 @max-[36rem]/table:[&>tbody>tr>td]:py-1 @max-[36rem]/table:[&>tbody>tr>td]:text-right @max-[36rem]/table:[&>tbody>tr>td]:break-words @max-[36rem]/table:[&>tbody>tr>td]:whitespace-normal",
  "@max-[36rem]/table:[&>tbody>tr>td[data-label]]:before:mr-auto @max-[36rem]/table:[&>tbody>tr>td[data-label]]:before:font-sans @max-[36rem]/table:[&>tbody>tr>td[data-label]]:before:text-xs @max-[36rem]/table:[&>tbody>tr>td[data-label]]:before:font-normal @max-[36rem]/table:[&>tbody>tr>td[data-label]]:before:text-muted @max-[36rem]/table:[&>tbody>tr>td[data-label]]:before:content-[attr(data-label)]",
  "@max-[36rem]/table:[&>tbody>tr>td:first-child]:justify-start @max-[36rem]/table:[&>tbody>tr>td:first-child]:text-left @max-[36rem]/table:[&>tbody>tr>td:first-child]:font-semibold @max-[36rem]/table:[&>tbody>tr>td:first-child]:before:hidden",
  "@max-[36rem]/table:[&>tbody>tr>td[colspan]]:block @max-[36rem]/table:[&>tbody>tr>td[colspan]]:text-left",
  "@max-[36rem]/table:[&>tbody>tr>td>*]:max-w-full",
].join(" ");

/** Writes on every cell the name of its column (`data-label`), which the cards show before the value. */
function useColumnLabels(ref: { current: HTMLTableElement | null }) {
  useEffect(() => {
    const table = ref.current;
    if (!table) return;
    const label = () => {
      const heads = [...table.querySelectorAll<HTMLElement>(":scope > thead > tr:last-child > th")].map((th) =>
        // A column named only for screen readers (the actions) has nothing to show before its buttons.
        th.children.length === 1 && th.firstElementChild!.classList.contains("sr-only") ? "" : (th.textContent ?? "").trim(),
      );
      for (const row of table.querySelectorAll(":scope > tbody > tr")) {
        let column = 0;
        for (const cell of row.children as HTMLCollectionOf<HTMLTableCellElement>) {
          const span = cell.colSpan || 1;
          const text = span === 1 ? (heads[column] ?? "") : "";
          if (cell.tagName === "TD" && (cell.dataset.label ?? "") !== text) {
            if (text) cell.dataset.label = text;
            else delete cell.dataset.label;
          }
          column += span;
        }
      }
    };
    label();
    // Rows come and go with the data; attributes are not watched, so writing the labels does not call this again.
    const watch = new MutationObserver(label);
    watch.observe(table, { childList: true, subtree: true, characterData: true });
    return () => watch.disconnect();
  }, [ref]);
}

/** A table scrolls sideways inside its own box, never the page; where it is narrow it is drawn as cards. */
export function Table({ className, ...props }: HTMLAttributes<HTMLTableElement>) {
  const ref = useRef<HTMLTableElement>(null);
  useColumnLabels(ref);
  return (
    <div className="@container/table w-full overflow-x-auto">
      <table ref={ref} className={cn("w-full border-collapse text-left text-[13px]", cards, className)} {...props} />
    </div>
  );
}

export function Th({ className, numeric, ...props }: ThHTMLAttributes<HTMLTableCellElement> & { numeric?: boolean }) {
  return (
    <th
      scope="col"
      className={cn("h-9 border-b border-border px-4 text-xs font-medium whitespace-nowrap text-muted", numeric && "text-right", className)}
      {...props}
    />
  );
}

export function Tr({ className, selected, ...props }: HTMLAttributes<HTMLTableRowElement> & { selected?: boolean }) {
  return (
    <tr
      aria-selected={selected}
      className={cn("border-b border-border transition-colors duration-150 last:border-0 hover:bg-hover", selected && "bg-accent-soft hover:bg-accent-soft", className)}
      {...props}
    />
  );
}

export function Td({ className, numeric, mono, ...props }: TdHTMLAttributes<HTMLTableCellElement> & { numeric?: boolean; mono?: boolean }) {
  return (
    <td
      className={cn("h-11 px-4 whitespace-nowrap text-fg", numeric && "tabular text-right", mono && "font-mono text-xs", className)}
      {...props}
    />
  );
}

// ---- Wizard steps ----

interface StepperProps {
  steps: string[];
  /** Index of the current step. */
  current: number;
  label: string;
  className?: string;
}

/** The progress header of every wizard (first run, create pool, new share, replace disk). */
export function Stepper({ steps, current, label, className }: StepperProps) {
  return (
    <ol aria-label={label} className={cn("flex items-center gap-2", className)}>
      {steps.map((step, i) => {
        const done = i < current;
        const active = i === current;
        return (
          <li key={step} aria-current={active ? "step" : undefined} className="flex min-w-0 flex-1 items-center gap-2 last:flex-none">
            <span
              className={cn(
                "tabular flex size-6 shrink-0 items-center justify-center rounded-full text-xs font-semibold transition-colors duration-200",
                done && "bg-accent text-accent-fg",
                active && "bg-accent-soft text-accent-text ring-2 ring-accent",
                !done && !active && "bg-idle-soft text-muted",
              )}
            >
              {done ? <Check className="size-3.5" strokeWidth={3} aria-hidden /> : i + 1}
            </span>
            <span className={cn("hidden truncate text-[13px] sm:block", active ? "font-medium text-fg" : "text-muted")}>{step}</span>
            {i < steps.length - 1 && <span aria-hidden className={cn("h-px min-w-3 flex-1 transition-colors duration-200", done ? "bg-accent" : "bg-border-strong")} />}
          </li>
        );
      })}
    </ol>
  );
}
