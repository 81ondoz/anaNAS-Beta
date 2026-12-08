// SPDX-License-Identifier: AGPL-3.0-only

import { AlertTriangle, CheckCircle2, Info, X, XCircle, type LucideIcon } from "lucide-react";
import { Dialog as DialogPrimitive, DropdownMenu as MenuPrimitive, Popover as PopoverPrimitive, Toast as ToastPrimitive, Tooltip as TooltipPrimitive } from "radix-ui";
import { useState, useSyncExternalStore, type ReactNode } from "react";
import { useTranslation } from "react-i18next";

import { Button } from "./button";
import { cn } from "./cn";
import { Field, Input } from "./form";
import { HeadingScope } from "./heading";

// ---- Tooltip ----

export const TooltipProvider = TooltipPrimitive.Provider;

export function Tooltip({ content, children, side = "top" }: { content: ReactNode; children: ReactNode; side?: "top" | "right" | "bottom" | "left" }) {
  return (
    <TooltipPrimitive.Root>
      <TooltipPrimitive.Trigger asChild>{children}</TooltipPrimitive.Trigger>
      <TooltipPrimitive.Portal>
        <TooltipPrimitive.Content
          side={side}
          sideOffset={6}
          className="z-[60] max-w-64 animate-fade-in rounded-sm bg-fg px-2 py-1 text-xs font-medium text-bg shadow-md"
        >
          {content}
        </TooltipPrimitive.Content>
      </TooltipPrimitive.Portal>
    </TooltipPrimitive.Root>
  );
}

// ---- Popover ----

export const Popover = PopoverPrimitive.Root;
export const PopoverTrigger = PopoverPrimitive.Trigger;

export function PopoverContent({ className, align = "end", ...props }: PopoverPrimitive.PopoverContentProps) {
  return (
    <PopoverPrimitive.Portal>
      <PopoverPrimitive.Content
        align={align}
        sideOffset={8}
        className={cn("z-50 w-80 animate-pop-in rounded-xl border border-border bg-raised shadow-md outline-none", className)}
        {...props}
      />
    </PopoverPrimitive.Portal>
  );
}

// ---- Dropdown menu ----

export const Menu = MenuPrimitive.Root;
export const MenuTrigger = MenuPrimitive.Trigger;

export function MenuContent({ className, align = "end", ...props }: MenuPrimitive.DropdownMenuContentProps) {
  return (
    <MenuPrimitive.Portal>
      <MenuPrimitive.Content
        align={align}
        sideOffset={6}
        className={cn("z-50 min-w-48 animate-pop-in rounded-lg border border-border bg-raised p-1 shadow-md", className)}
        {...props}
      />
    </MenuPrimitive.Portal>
  );
}

interface MenuItemProps extends MenuPrimitive.DropdownMenuItemProps {
  icon?: LucideIcon;
  danger?: boolean;
  shortcut?: ReactNode;
}

export function MenuItem({ className, icon: Icon, danger, shortcut, children, ...props }: MenuItemProps) {
  return (
    <MenuPrimitive.Item
      className={cn(
        "flex h-8 cursor-default items-center gap-2.5 rounded-sm px-2.5 text-sm outline-none select-none data-[disabled]:opacity-50 data-[highlighted]:bg-hover",
        danger ? "text-crit-text" : "text-fg",
        className,
      )}
      {...props}
    >
      {Icon && <Icon className={cn("size-4", danger ? "text-crit-text" : "text-muted")} aria-hidden />}
      <span className="flex-1">{children}</span>
      {shortcut && <span className="text-xs text-subtle">{shortcut}</span>}
    </MenuPrimitive.Item>
  );
}

export function MenuLabel({ className, ...props }: MenuPrimitive.DropdownMenuLabelProps) {
  return <MenuPrimitive.Label className={cn("px-2.5 py-1.5 text-xs font-medium text-subtle", className)} {...props} />;
}

export function MenuSeparator() {
  return <MenuPrimitive.Separator className="-mx-1 my-1 h-px bg-border" />;
}

// ---- Dialog ----

export const Dialog = DialogPrimitive.Root;
export const DialogTrigger = DialogPrimitive.Trigger;
export const DialogClose = DialogPrimitive.Close;

interface DialogContentProps extends Omit<DialogPrimitive.DialogContentProps, "title"> {
  title: ReactNode;
  description?: ReactNode;
  /** Buttons, right-aligned; the primary action comes last. */
  footer?: ReactNode;
  size?: "sm" | "md" | "lg";
}

const dialogSize = { sm: "max-w-md", md: "max-w-lg", lg: "max-w-2xl" };

export function DialogContent({ title, description, footer, size = "md", className, children, ...props }: DialogContentProps) {
  const { t } = useTranslation();
  return (
    <DialogPrimitive.Portal>
      <DialogPrimitive.Overlay className="fixed inset-0 z-50 animate-fade-in bg-overlay backdrop-blur-[2px]" />
      <DialogPrimitive.Content
        className={cn(
          "fixed top-1/2 left-1/2 z-50 flex max-h-[calc(100dvh-2rem)] w-[calc(100vw-2rem)] -translate-x-1/2 -translate-y-1/2 animate-pop-in flex-col rounded-xl border border-border bg-raised shadow-lg outline-none",
          dialogSize[size],
          className,
        )}
        {...(description ? {} : { "aria-describedby": undefined })}
        {...props}
      >
        <header className="flex items-start gap-4 px-6 pt-5 pb-1">
          <div className="min-w-0 flex-1">
            <DialogPrimitive.Title className="text-base font-semibold text-fg">{title}</DialogPrimitive.Title>
            {description && <DialogPrimitive.Description className="mt-1 text-[13px] text-muted">{description}</DialogPrimitive.Description>}
          </div>
          <DialogPrimitive.Close
            aria-label={t("common.close")}
            className="-mt-1 -mr-2 flex size-8 shrink-0 items-center justify-center rounded-md text-subtle hover:bg-hover hover:text-fg"
          >
            <X className="size-4" />
          </DialogPrimitive.Close>
        </header>
        {children && (
          <div className="min-h-0 flex-1 overflow-y-auto px-6 py-4">
            <HeadingScope level={3}>{children}</HeadingScope>
          </div>
        )}
        {footer && <footer className="flex flex-wrap justify-end gap-2 rounded-b-xl border-t border-border bg-sunken/60 px-6 py-3.5">{footer}</footer>}
      </DialogPrimitive.Content>
    </DialogPrimitive.Portal>
  );
}

interface ConfirmDialogProps {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  title: ReactNode;
  /** What will happen, in plain words, with its impact. */
  children: ReactNode;
  confirmLabel: ReactNode;
  onConfirm: () => void | Promise<void>;
  /** Red button, for anything that removes data or interrupts a service. */
  danger?: boolean;
  /**
   * For destructive actions on named things (a dataset, a pool, a share): the user must type this name before
   * the confirm button is enabled.
   */
  requireName?: string;
  /** Something must be done elsewhere first (the children say what): the action cannot be confirmed. */
  blocked?: boolean;
}

/** The single confirmation pattern of the product: say what will happen, then ask; type the name to destroy. */
export function ConfirmDialog({ open, onOpenChange, title, children, confirmLabel, onConfirm, danger, requireName, blocked }: ConfirmDialogProps) {
  const { t } = useTranslation();
  const [typed, setTyped] = useState("");
  const [busy, setBusy] = useState(false);
  const allowed = !blocked && (!requireName || typed === requireName);

  const confirm = async () => {
    setBusy(true);
    try {
      await onConfirm();
      onOpenChange(false);
    } catch {
      // The caller has told the user why; the dialog stays open so they can try again or cancel.
    } finally {
      setBusy(false);
    }
  };

  return (
    <Dialog
      open={open}
      onOpenChange={(next) => {
        if (!next) setTyped("");
        onOpenChange(next);
      }}
    >
      <DialogContent
        size="sm"
        title={title}
        footer={
          <>
            <Button onClick={() => onOpenChange(false)} disabled={busy}>
              {t("common.cancel")}
            </Button>
            <Button variant={danger ? "danger" : "primary"} disabled={!allowed} loading={busy} onClick={confirm}>
              {confirmLabel}
            </Button>
          </>
        }
      >
        <div className="flex flex-col gap-4 text-sm text-fg">
          <div className="flex flex-col gap-3">{children}</div>
          {requireName && !blocked && (
            <Field label={t("confirm.typeName", { name: requireName })}>
              <Input mono value={typed} onChange={(e) => setTyped(e.target.value)} autoComplete="off" spellCheck={false} placeholder={requireName} />
            </Field>
          )}
        </div>
      </DialogContent>
    </Dialog>
  );
}

// ---- Toasts ----

export type ToastTone = "ok" | "warn" | "crit" | "info";

interface ToastItem {
  id: number;
  tone: ToastTone;
  title: string;
  description?: string;
  action?: { label: string; onClick: () => void };
}

let toasts: ToastItem[] = [];
let nextToastId = 1;
const listeners = new Set<() => void>();

function emit() {
  for (const l of listeners) l();
}

/** Shows a short confirmation or error at the corner of the screen. Lasting information belongs in a Banner. */
export function toast(item: Omit<ToastItem, "id">) {
  toasts = [...toasts, { ...item, id: nextToastId++ }];
  emit();
}

function dismiss(id: number) {
  toasts = toasts.filter((t) => t.id !== id);
  emit();
}

const toastIcon: Record<ToastTone, { icon: LucideIcon; className: string }> = {
  ok: { icon: CheckCircle2, className: "text-ok" },
  warn: { icon: AlertTriangle, className: "text-warn" },
  crit: { icon: XCircle, className: "text-crit" },
  info: { icon: Info, className: "text-info" },
};

/** Mount once, near the root. */
export function Toaster() {
  const { t } = useTranslation();
  const items = useSyncExternalStore(
    (cb) => {
      listeners.add(cb);
      return () => listeners.delete(cb);
    },
    () => toasts,
  );
  return (
    <ToastPrimitive.Provider swipeDirection="right" duration={6000} label={t("common.notifications")}>
      {items.map((item) => {
        const { icon: Icon, className } = toastIcon[item.tone];
        return (
          <ToastPrimitive.Root
            key={item.id}
            type={item.tone === "crit" ? "foreground" : "background"}
            onOpenChange={(open) => !open && dismiss(item.id)}
            className="flex animate-pop-in items-start gap-3 rounded-lg border border-border bg-raised p-3.5 shadow-md data-[swipe=move]:translate-x-(--radix-toast-swipe-move-x)"
          >
            <Icon className={cn("mt-0.5 size-4 shrink-0", className)} aria-hidden />
            <div className="min-w-0 flex-1">
              <ToastPrimitive.Title className="text-sm font-medium text-fg">{item.title}</ToastPrimitive.Title>
              {item.description && <ToastPrimitive.Description className="mt-0.5 text-[13px] text-muted">{item.description}</ToastPrimitive.Description>}
              {item.action && (
                <ToastPrimitive.Action altText={item.action.label} asChild>
                  <Button variant="link" size="sm" className="mt-1.5" onClick={item.action.onClick}>
                    {item.action.label}
                  </Button>
                </ToastPrimitive.Action>
              )}
            </div>
            <ToastPrimitive.Close
              aria-label={t("common.dismiss")}
              className="-mt-1 -mr-1 flex size-7 shrink-0 items-center justify-center rounded-sm text-subtle hover:bg-hover hover:text-fg"
            >
              <X className="size-3.5" />
            </ToastPrimitive.Close>
          </ToastPrimitive.Root>
        );
      })}
      <ToastPrimitive.Viewport className="fixed right-0 bottom-0 z-[70] flex w-full max-w-sm flex-col gap-2 p-4 outline-none" />
    </ToastPrimitive.Provider>
  );
}
