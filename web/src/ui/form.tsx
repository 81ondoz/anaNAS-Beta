// SPDX-License-Identifier: AGPL-3.0-only

import { Check, ChevronDown, Eye, EyeOff, type LucideIcon } from "lucide-react";
import { Checkbox as CheckboxPrimitive, RadioGroup as RadioGroupPrimitive, Select as SelectPrimitive, Switch as SwitchPrimitive, ToggleGroup } from "radix-ui";
import {
  createContext,
  useContext,
  useId,
  useState,
  type InputHTMLAttributes,
  type ReactNode,
  type Ref,
  type TextareaHTMLAttributes,
} from "react";
import { useTranslation } from "react-i18next";

import { cn } from "./cn";

// ---- Field: label, hint and error wired to the control inside it ----

interface FieldContextValue {
  id: string;
  describedBy?: string;
  invalid: boolean;
}

const FieldContext = createContext<FieldContextValue | null>(null);

function useField(): Partial<FieldContextValue> {
  return useContext(FieldContext) ?? {};
}

interface FieldProps {
  label: ReactNode;
  /** Help shown under the control when there is no error. */
  hint?: ReactNode;
  /** Error message; it replaces the hint and marks the control as invalid. */
  error?: ReactNode;
  /** Shown beside the label, for example "Optional". */
  aside?: ReactNode;
  children: ReactNode;
  className?: string;
}

export function Field({ label, hint, error, aside, children, className }: FieldProps) {
  const id = useId();
  const messageId = `${id}-msg`;
  const message = error ?? hint;
  return (
    <FieldContext.Provider value={{ id, describedBy: message ? messageId : undefined, invalid: Boolean(error) }}>
      <div className={cn("flex flex-col gap-1.5", className)}>
        <div className="flex items-baseline justify-between gap-2">
          <label htmlFor={id} className="text-[13px] font-medium text-fg">
            {label}
          </label>
          {aside && <span className="text-xs text-subtle">{aside}</span>}
        </div>
        {children}
        {message && (
          <p id={messageId} className={cn("text-xs", error ? "text-crit-text" : "text-muted")} role={error ? "alert" : undefined}>
            {message}
          </p>
        )}
      </div>
    </FieldContext.Provider>
  );
}

// ---- Text inputs ----

const controlBase =
  "w-full rounded-md border border-border-strong bg-surface text-sm text-fg shadow-xs transition-[border-color,box-shadow] duration-150 " +
  "placeholder:text-subtle hover:border-subtle focus-visible:border-ring focus-visible:outline-2 focus-visible:outline-offset-0 focus-visible:outline-ring/40 " +
  "disabled:cursor-not-allowed disabled:bg-sunken disabled:opacity-60 aria-invalid:border-crit aria-invalid:focus-visible:outline-crit/30";

export interface InputProps extends InputHTMLAttributes<HTMLInputElement> {
  icon?: LucideIcon;
  /** Unit or action at the right edge, inside the control. */
  suffix?: ReactNode;
  /** Paths, names and other technical values are set in the monospace font. */
  mono?: boolean;
  ref?: Ref<HTMLInputElement>;
}

export function Input({ className, icon: Icon, suffix, mono, ref, id, ...props }: InputProps) {
  const field = useField();
  return (
    <div className="relative">
      {Icon && <Icon className="pointer-events-none absolute top-1/2 left-3 size-4 -translate-y-1/2 text-subtle" aria-hidden />}
      <input
        ref={ref}
        id={id ?? field.id}
        aria-describedby={field.describedBy}
        aria-invalid={field.invalid || undefined}
        className={cn(controlBase, "h-9 px-3", Icon && "pl-9", suffix && "pr-10", mono && "font-mono text-[13px]", className)}
        {...props}
      />
      {suffix && <div className="absolute inset-y-0 right-1 flex items-center text-[13px] text-muted">{suffix}</div>}
    </div>
  );
}

export function PasswordInput(props: Omit<InputProps, "type" | "suffix">) {
  const { t } = useTranslation();
  const [shown, setShown] = useState(false);
  return (
    <Input
      {...props}
      type={shown ? "text" : "password"}
      suffix={
        <button
          type="button"
          onClick={() => setShown((v) => !v)}
          aria-label={shown ? t("form.hidePassword") : t("form.showPassword")}
          aria-pressed={shown}
          className="flex size-7 items-center justify-center rounded-sm text-subtle hover:bg-hover hover:text-fg"
        >
          {shown ? <EyeOff className="size-4" /> : <Eye className="size-4" />}
        </button>
      }
    />
  );
}

export function Textarea({ className, ref, id, ...props }: TextareaHTMLAttributes<HTMLTextAreaElement> & { ref?: Ref<HTMLTextAreaElement> }) {
  const field = useField();
  return (
    <textarea
      ref={ref}
      id={id ?? field.id}
      aria-describedby={field.describedBy}
      aria-invalid={field.invalid || undefined}
      className={cn(controlBase, "min-h-20 px-3 py-2", className)}
      {...props}
    />
  );
}

// ---- One-time code ----

interface OtpInputProps {
  value: string;
  onChange: (value: string) => void;
  /** Called when the last digit is typed, so the form can submit by itself. */
  onComplete?: (value: string) => void;
  length?: number;
  disabled?: boolean;
  autoFocus?: boolean;
}

/**
 * Six boxes drawn over one real input, so paste, autofill from the authenticator ("one-time-code") and screen
 * readers all work as with a normal field.
 */
export function OtpInput({ value, onChange, onComplete, length = 6, disabled, autoFocus }: OtpInputProps) {
  const field = useField();
  const [focused, setFocused] = useState(false);
  const active = Math.min(value.length, length - 1);
  return (
    <div className="relative inline-flex gap-2">
      {Array.from({ length }, (_, i) => (
        <div
          key={i}
          aria-hidden
          className={cn(
            "flex h-12 w-10 items-center justify-center rounded-md border border-border-strong bg-surface font-mono text-xl font-medium text-fg shadow-xs transition-[border-color,box-shadow] duration-150",
            i === length / 2 - 1 && "mr-2",
            focused && i === active && "border-ring outline-2 outline-ring/40",
            field.invalid && "border-crit",
            disabled && "bg-sunken opacity-60",
          )}
        >
          {value[i] ?? ""}
        </div>
      ))}
      <input
        id={field.id}
        aria-describedby={field.describedBy}
        aria-invalid={field.invalid || undefined}
        className="absolute inset-0 size-full cursor-text opacity-0 disabled:cursor-not-allowed"
        inputMode="numeric"
        autoComplete="one-time-code"
        pattern="[0-9]*"
        maxLength={length}
        disabled={disabled}
        autoFocus={autoFocus}
        value={value}
        onFocus={() => setFocused(true)}
        onBlur={() => setFocused(false)}
        onChange={(e) => {
          const next = e.target.value.replace(/\D/g, "").slice(0, length);
          onChange(next);
          if (next.length === length && next !== value) onComplete?.(next);
        }}
      />
    </div>
  );
}

// ---- Choice controls ----

interface ChoiceProps {
  label: ReactNode;
  description?: ReactNode;
  className?: string;
}

function ChoiceText({ id, label, description }: ChoiceProps & { id: string }) {
  return (
    <label htmlFor={id} className="flex min-w-0 cursor-pointer flex-col">
      <span className="text-sm text-fg">{label}</span>
      {description && <span className="text-[13px] text-muted">{description}</span>}
    </label>
  );
}

export function Checkbox({ label, description, className, ...props }: ChoiceProps & Omit<CheckboxPrimitive.CheckboxProps, "children">) {
  const id = useId();
  return (
    <div className={cn("flex items-start gap-2.5", className)}>
      <CheckboxPrimitive.Root
        id={id}
        className="mt-0.5 flex size-4 shrink-0 items-center justify-center rounded-xs border border-border-strong bg-surface shadow-xs transition-colors duration-150 hover:border-subtle data-[state=checked]:border-accent data-[state=checked]:bg-accent data-[state=checked]:text-accent-fg disabled:opacity-50"
        {...props}
      >
        <CheckboxPrimitive.Indicator>
          <Check className="size-3" strokeWidth={3} />
        </CheckboxPrimitive.Indicator>
      </CheckboxPrimitive.Root>
      <ChoiceText id={id} label={label} description={description} />
    </div>
  );
}

export function Switch({ label, description, className, ...props }: ChoiceProps & Omit<SwitchPrimitive.SwitchProps, "children">) {
  const id = useId();
  return (
    <div className={cn("flex items-start justify-between gap-4", className)}>
      <ChoiceText id={id} label={label} description={description} />
      <SwitchPrimitive.Root
        id={id}
        className="relative mt-0.5 h-5 w-9 shrink-0 rounded-full bg-border-strong transition-colors duration-150 data-[state=checked]:bg-accent disabled:opacity-50"
        {...props}
      >
        <SwitchPrimitive.Thumb className="block size-4 translate-x-0.5 rounded-full bg-white shadow-sm transition-transform duration-150 ease-out data-[state=checked]:translate-x-[18px]" />
      </SwitchPrimitive.Root>
    </div>
  );
}

export interface RadioOption<T extends string> {
  value: T;
  label: ReactNode;
  description?: ReactNode;
  disabled?: boolean;
}

interface RadioCardsProps<T extends string> {
  value: T;
  onValueChange: (value: T) => void;
  options: RadioOption<T>[];
  label: string;
  className?: string;
}

/** Radio buttons as selectable cards: the pattern for wizard choices (pool layout, share type). */
export function RadioCards<T extends string>({ value, onValueChange, options, label, className }: RadioCardsProps<T>) {
  return (
    <RadioGroupPrimitive.Root
      value={value}
      onValueChange={(v) => onValueChange(v as T)}
      aria-label={label}
      className={cn("grid gap-2", className)}
    >
      {options.map((o) => (
        <RadioGroupPrimitive.Item
          key={o.value}
          value={o.value}
          disabled={o.disabled}
          className="group flex items-start gap-3 rounded-lg border border-border bg-surface p-3 text-left transition-colors duration-150 hover:border-border-strong data-[state=checked]:border-accent data-[state=checked]:bg-accent-soft disabled:opacity-50"
        >
          <span className="mt-0.5 flex size-4 shrink-0 items-center justify-center rounded-full border border-border-strong bg-surface group-data-[state=checked]:border-accent">
            <RadioGroupPrimitive.Indicator className="size-2 rounded-full bg-accent" />
          </span>
          <span className="flex min-w-0 flex-col">
            <span className="text-sm font-medium text-fg">{o.label}</span>
            {o.description && <span className="text-[13px] text-muted">{o.description}</span>}
          </span>
        </RadioGroupPrimitive.Item>
      ))}
    </RadioGroupPrimitive.Root>
  );
}

interface SegmentedProps<T extends string> {
  value: T;
  onValueChange: (value: T) => void;
  options: { value: T; label: ReactNode; icon?: LucideIcon }[];
  label: string;
  className?: string;
}

/** Two to four mutually exclusive views or ranges (1 h / 24 h / 7 d, list / grid). */
export function Segmented<T extends string>({ value, onValueChange, options, label, className }: SegmentedProps<T>) {
  return (
    <ToggleGroup.Root
      type="single"
      value={value}
      onValueChange={(v) => v && onValueChange(v as T)}
      aria-label={label}
      className={cn("inline-flex h-9 items-center gap-0.5 rounded-md bg-sunken p-0.5", className)}
    >
      {options.map((o) => (
        <ToggleGroup.Item
          key={o.value}
          value={o.value}
          className="inline-flex h-8 items-center gap-1.5 rounded-sm px-3 text-[13px] font-medium text-muted transition-colors duration-150 hover:text-fg data-[state=on]:bg-surface data-[state=on]:text-fg data-[state=on]:shadow-xs"
        >
          {o.icon && <o.icon className="size-4" aria-hidden />}
          {o.label}
        </ToggleGroup.Item>
      ))}
    </ToggleGroup.Root>
  );
}

// ---- Select ----

interface SelectProps<T extends string> {
  value: T;
  onValueChange: (value: T) => void;
  options: { value: T; label: string; disabled?: boolean }[];
  placeholder?: string;
  disabled?: boolean;
  className?: string;
  /** The accessible name when the select is not inside a Field. */
  label?: string;
}

export function Select<T extends string>({ value, onValueChange, options, placeholder, disabled, className, label }: SelectProps<T>) {
  const field = useField();
  return (
    <SelectPrimitive.Root value={value} onValueChange={(v) => onValueChange(v as T)} disabled={disabled}>
      <SelectPrimitive.Trigger
        id={field.id}
        aria-label={label}
        aria-describedby={field.describedBy}
        aria-invalid={field.invalid || undefined}
        className={cn(controlBase, "flex h-9 items-center justify-between gap-2 px-3 text-left data-[placeholder]:text-subtle", className)}
      >
        <SelectPrimitive.Value placeholder={placeholder} />
        <SelectPrimitive.Icon>
          <ChevronDown className="size-4 text-subtle" />
        </SelectPrimitive.Icon>
      </SelectPrimitive.Trigger>
      <SelectPrimitive.Portal>
        <SelectPrimitive.Content
          position="popper"
          sideOffset={4}
          className="z-50 max-h-(--radix-select-content-available-height) min-w-(--radix-select-trigger-width) animate-pop-in overflow-hidden rounded-lg border border-border bg-raised p-1 shadow-md"
        >
          <SelectPrimitive.Viewport>
            {options.map((o) => (
              <SelectPrimitive.Item
                key={o.value}
                value={o.value}
                disabled={o.disabled}
                className="relative flex h-8 cursor-default items-center rounded-sm pr-8 pl-2.5 text-sm text-fg outline-none select-none data-[disabled]:opacity-50 data-[highlighted]:bg-hover"
              >
                <SelectPrimitive.ItemText>{o.label}</SelectPrimitive.ItemText>
                <SelectPrimitive.ItemIndicator className="absolute right-2">
                  <Check className="size-4 text-accent-text" />
                </SelectPrimitive.ItemIndicator>
              </SelectPrimitive.Item>
            ))}
          </SelectPrimitive.Viewport>
        </SelectPrimitive.Content>
      </SelectPrimitive.Portal>
    </SelectPrimitive.Root>
  );
}
