// SPDX-License-Identifier: AGPL-3.0-only

// One description of a form, two ways to draw it. Guided mode is a step-by-step assistant that shows
// only the essential fields, each with an explanation, an example and a suggested value; advanced mode is one
// form with every field, each marked with its default, a "changed" marker and a reset. A screen is written once,
// as a FormSpec, and never twice.
import { RotateCcw, SlidersHorizontal, Wand2 } from "lucide-react";
import { useState, type ReactNode } from "react";
import { useTranslation } from "react-i18next";

import { setPrefs, usePrefs } from "@/api/client";

import { Button, IconButton } from "./button";
import { cn } from "./cn";
import { Badge, Banner } from "./feedback";
import { Field, Input, PasswordInput, Segmented, Select, Switch } from "./form";
import { Stepper } from "./layout";
import { DialogContent } from "./overlay";

/** A list (disks, clients, who may read) is kept as strings, compared by content. */
export type FieldValue = string | boolean | string[];
export type FormValues = Record<string, FieldValue>;

export interface FormField {
  key: string;
  /** `basic` fields are what guided mode asks; `advanced` ones keep their default unless someone changes them. */
  level: "basic" | "advanced";
  /** `custom` draws `render`: a control the shared ones cannot be (a list of disks, a table of access). */
  kind: "text" | "password" | "switch" | "select" | "custom";
  label: string;
  /** What the field is for and what changes with it. */
  help: string;
  /** A realistic value, shown in guided mode ("Example: Photos 2024"). */
  example?: string;
  /** The value guided mode uses and suggests; what "reset to default" goes back to. */
  default: FieldValue;
  options?: { value: string; label: string }[];
  /** Paths and names are set in the monospace font. */
  mono?: boolean;
  placeholder?: string;
  /** The id of the guided step that asks it; the first step when left out. */
  step?: string;
  /** A problem with the value, in words that say how to fix it; undefined when it is fine. */
  validate?: (value: FieldValue, values: FormValues) => string | undefined;
  /** A control drawn beside a text field that fills it, such as a folder picker: `set` replaces the value. */
  picker?: (value: string, values: FormValues, set: (value: string) => void) => ReactNode;
  /** Draws a `custom` field; `set` replaces the value. The label and the help are drawn around it. */
  render?: (value: FieldValue, values: FormValues, set: (value: FieldValue) => void) => ReactNode;
  /** How a custom value is told in words ("2 disks"); for "default: …" and the guided suggestion. */
  describe?: (value: FieldValue) => string;
  /** The field exists only when this holds (for example a limit that only makes sense with its switch on). */
  when?: (values: FormValues) => boolean;
}

export interface FormSpec {
  /** Steps of the guided assistant; one implicit step when left out. Advanced mode ignores them. */
  steps?: { id: string; title: string; description?: string }[];
  fields: FormField[];
  /** What the values will do, drawn under the fields of the last guided step and of the advanced form. */
  summary?: (values: FormValues) => ReactNode;
}

export type FormMode = "guided" | "advanced";

/** The mode of the signed-in user, stored with the preferences so it follows them across browsers. */
export function useFormMode(): [FormMode, (mode: FormMode) => void] {
  const prefs = usePrefs();
  return [prefs.data?.formMode === "advanced" ? "advanced" : "guided", (formMode) => setPrefs({ formMode })];
}

/** Every field at its default, or at the value given in `initial` (an edit starts from what is stored). */
export function formDefaults(spec: FormSpec, initial: FormValues = {}): FormValues {
  return Object.fromEntries(spec.fields.map((f) => [f.key, initial[f.key] ?? f.default]));
}

const shown = (f: FormField, values: FormValues) => !f.when || f.when(values);

/** Two values are the same when equal, a list when it holds the same items in the same order. */
export function sameValue(a: FieldValue | undefined, b: FieldValue | undefined): boolean {
  if (Array.isArray(a) || Array.isArray(b)) return Array.isArray(a) && Array.isArray(b) && a.length === b.length && a.every((x, i) => x === b[i]);
  return a === b;
}

/** The problems of the fields that exist now, by key. A hidden field is never in the way. */
export function formErrors(spec: FormSpec, values: FormValues): Record<string, string> {
  const out: Record<string, string> = {};
  for (const f of spec.fields) {
    const problem = shown(f, values) ? f.validate?.(values[f.key] ?? f.default, values) : undefined;
    if (problem) out[f.key] = problem;
  }
  return out;
}

/** Advanced fields whose value is not the default: what guided mode reports as "N advanced options changed". */
export function changedAdvanced(spec: FormSpec, values: FormValues): FormField[] {
  return spec.fields.filter((f) => f.level === "advanced" && shown(f, values) && !sameValue(values[f.key], f.default));
}

const describe = (f: FormField, v: FieldValue, t: (k: string) => string): string =>
  f.describe
    ? f.describe(v)
    : typeof v === "boolean"
      ? t(v ? "form.on" : "form.off")
      : Array.isArray(v)
        ? v.length === 0
          ? t("form.empty")
          : v.join(", ")
        : (f.options?.find((o) => o.value === v)?.label ?? (v === "" ? t("form.empty") : v));

interface ControlProps {
  field: FormField;
  value: FieldValue;
  values: FormValues;
  onChange: (value: FieldValue) => void;
  error?: string;
  hint?: ReactNode;
  aside?: ReactNode;
  autoFocus?: boolean;
}

/** One field drawn with the shared controls; the label, the hint and the error are wired by Field. */
function Control({ field: f, value, values, onChange, error, hint, aside, autoFocus }: ControlProps) {
  if (f.kind === "custom") {
    // A group of controls, not one input: a fieldset names it for assistive technology.
    return (
      <fieldset className="flex min-w-0 flex-col gap-1.5" data-field={f.key}>
        <div className="flex items-baseline justify-between gap-3">
          <legend className="text-[13px] font-medium text-fg">{f.label}</legend>
          {aside}
        </div>
        {hint && <div className="text-xs text-muted">{hint}</div>}
        {f.render?.(value, values, onChange)}
        {error && (
          <p className="text-xs text-crit-text" role="alert">
            {error}
          </p>
        )}
      </fieldset>
    );
  }
  if (f.kind === "switch") {
    return (
      <div className="flex flex-col gap-1">
        <div className="flex items-start gap-3">
          <Switch className="flex-1" label={f.label} description={hint} checked={value === true} onCheckedChange={onChange} />
          {aside && <span className="mt-0.5 flex shrink-0 items-center gap-1">{aside}</span>}
        </div>
        {error && (
          <p className="text-xs text-crit-text" role="alert">
            {error}
          </p>
        )}
      </div>
    );
  }
  const text = typeof value === "string" ? value : "";
  return (
    <Field label={f.label} hint={hint} error={error} aside={aside}>
      {f.kind === "select" ? (
        <Select value={text} onValueChange={onChange} options={f.options ?? []} placeholder={f.placeholder} />
      ) : f.kind === "password" ? (
        <PasswordInput value={text} onChange={(e) => onChange(e.target.value)} autoComplete="new-password" autoFocus={autoFocus} />
      ) : (
        <div className="flex gap-2">
          <Input
            mono={f.mono}
            value={text}
            onChange={(e) => onChange(e.target.value)}
            placeholder={f.placeholder ?? f.example}
            autoComplete="off"
            spellCheck={false}
            autoFocus={autoFocus}
          />
          {f.picker?.(text, values, onChange)}
        </div>
      )}
    </Field>
  );
}

interface RendererProps {
  spec: FormSpec;
  values: FormValues;
  onChange: (values: FormValues) => void;
  /** Errors are shown only after the user tried to go on, so an empty form does not open in red. */
  showErrors?: boolean;
}

/** A field of advanced mode: its default beside the label, a marker when changed, and reset to default. */
function AdvancedField({ field: f, values, onChange, error }: { field: FormField; values: FormValues; onChange: RendererProps["onChange"]; error?: string }) {
  const { t } = useTranslation();
  const value = values[f.key] ?? f.default;
  const changed = !sameValue(value, f.default);
  const aside = (
    <>
      {changed ? <Badge tone="accent">{t("form.changed")}</Badge> : <span>{t("form.default", { value: describe(f, f.default, t) })}</span>}
      {changed && (
        <IconButton label={t("form.reset", { field: f.label })} size="icon-sm" className="-my-1.5 size-6" onClick={() => onChange({ ...values, [f.key]: f.default })}>
          <RotateCcw className="size-3.5" />
        </IconButton>
      )}
    </>
  );
  return (
    <Control
      field={f}
      value={value}
      values={values}
      onChange={(v) => onChange({ ...values, [f.key]: v })}
      error={error}
      hint={f.help}
      aside={<span className="flex items-center gap-1.5 text-xs text-subtle">{aside}</span>}
    />
  );
}

/** Advanced mode: every field in one form. */
export function AdvancedForm({ spec, values, onChange, showErrors }: RendererProps) {
  const errors = showErrors ? formErrors(spec, values) : {};
  return (
    <div className="flex flex-col gap-4" data-form-mode="advanced">
      {spec.fields
        .filter((f) => shown(f, values))
        .map((f) => (
          <AdvancedField key={f.key} field={f} values={values} onChange={onChange} error={errors[f.key]} />
        ))}
      {spec.summary?.(values)}
    </div>
  );
}

interface GuidedProps extends RendererProps {
  /** Index of the current step. */
  step: number;
}

/**
 * Guided mode, one step: the basic fields of that step with their explanation, example and suggested value. On
 * the last step it says how many advanced options differ from their defaults and can show them once, without
 * changing the mode of the user.
 */
export function GuidedForm({ spec, values, onChange, showErrors, step }: GuidedProps) {
  const { t } = useTranslation();
  const [reveal, setReveal] = useState(false);
  const steps = spec.steps?.length ? spec.steps : [{ id: "", title: "", description: undefined }];
  const current = steps[Math.min(step, steps.length - 1)]!;
  const last = step === steps.length - 1;
  const errors = showErrors ? formErrors(spec, values) : {};
  // Without steps every basic field is on the one step, whatever its `step` says (a form reused with fewer steps).
  const fields = spec.fields.filter((f) => f.level === "basic" && shown(f, values) && (!spec.steps?.length || (f.step ?? steps[0]!.id) === current.id));
  const advanced = spec.fields.filter((f) => f.level === "advanced" && shown(f, values));
  const changed = changedAdvanced(spec, values);

  return (
    <div className="flex flex-col gap-5" data-form-mode="guided">
      {steps.length > 1 && <Stepper steps={steps.map((s) => s.title)} current={step} label={t("form.steps")} />}
      {current.description && <p className="text-[13px] text-muted">{current.description}</p>}
      {fields.map((f, i) => {
        const value = values[f.key] ?? f.default;
        const suggest = f.kind !== "password" && f.kind !== "custom" && f.default !== "" && !sameValue(value, f.default);
        const hint = (
          <span className="flex flex-col gap-0.5">
            <span>{f.help}</span>
            {f.example && <span className="text-subtle">{t("form.example", { value: f.example })}</span>}
            {suggest && (
              <span>
                {t("form.suggested", { value: describe(f, f.default, t) })}{" "}
                <Button variant="link" size="sm" className="text-xs" onClick={() => onChange({ ...values, [f.key]: f.default })}>
                  {t("form.useSuggested")}
                </Button>
              </span>
            )}
          </span>
        );
        return <Control key={f.key} field={f} value={value} values={values} onChange={(v) => onChange({ ...values, [f.key]: v })} error={errors[f.key]} hint={hint} autoFocus={i === 0} />;
      })}
      {last && spec.summary?.(values)}
      {last && advanced.length > 0 && (
        <div className="flex flex-col gap-3 rounded-lg border border-border bg-sunken/50 p-3">
          <div className="flex flex-wrap items-center justify-between gap-2">
            <span className="text-[13px] text-muted">
              {changed.length > 0 ? t("form.advancedChanged", { count: changed.length }) : t("form.advancedDefault", { count: advanced.length })}
            </span>
            <Button size="sm" variant="ghost" aria-expanded={reveal} onClick={() => setReveal((v) => !v)}>
              <SlidersHorizontal />
              {reveal ? t("form.hideAdvanced") : t("form.showAdvanced")}
            </Button>
          </div>
          {reveal && (
            <div className="flex flex-col gap-4 border-t border-border pt-3">
              {advanced.map((f) => (
                <AdvancedField key={f.key} field={f} values={values} onChange={onChange} error={errors[f.key]} />
              ))}
            </div>
          )}
        </div>
      )}
      {/* A problem in a field the user cannot see right now must still be told. */}
      {showErrors && Object.keys(errors).some((k) => !fields.some((f) => f.key === k) && !(reveal && advanced.some((f) => f.key === k))) && (
        <Banner status="crit" title={t("form.hiddenProblem")} />
      )}
    </div>
  );
}

/** Guided or advanced, as one control: the place where a user switches mode at any time. */
export function FormModeSwitch({ className }: { className?: string }) {
  const { t } = useTranslation();
  const [mode, setMode] = useFormMode();
  return (
    <Segmented<FormMode>
      label={t("form.mode")}
      value={mode}
      onValueChange={setMode}
      className={cn("h-8 [&>button]:h-7 [&>button]:px-2.5", className)}
      options={[
        { value: "guided", label: t("form.guided"), icon: Wand2 },
        { value: "advanced", label: t("form.advanced"), icon: SlidersHorizontal },
      ]}
    />
  );
}

interface FormDialogProps {
  spec: FormSpec;
  title: ReactNode;
  description?: ReactNode;
  submitLabel: ReactNode;
  /** The starting values; formDefaults(spec) for a new object. */
  initial: FormValues;
  /** Throw to keep the dialog open; `error` says why. */
  onSubmit: (values: FormValues) => Promise<void>;
  onCancel: () => void;
  /** Why the last submit was refused, shown above the buttons. */
  error?: ReactNode;
  /** Something said above the fields in both modes: the impact of the action, a warning. */
  children?: ReactNode;
  danger?: boolean;
  /** Wider for forms with tables or lists of disks. */
  size?: "md" | "lg";
}

/**
 * A dialog drawn from a FormSpec in the mode of the user: guided goes step by step (Next is refused while the
 * step has a problem), advanced is one form. Values survive a change of mode. Put it inside a Dialog.
 */
export function FormDialog({ spec, title, description, submitLabel, initial, onSubmit, onCancel, error, children, danger, size = "md" }: FormDialogProps) {
  const { t } = useTranslation();
  const [mode] = useFormMode();
  const [values, setValues] = useState(initial);
  const [step, setStep] = useState(0);
  const [tried, setTried] = useState(false);
  const [busy, setBusy] = useState(false);
  const steps = spec.steps?.length ?? 1;
  const guided = mode === "guided";
  const last = !guided || step >= steps - 1;
  const errors = formErrors(spec, values);

  // A step goes on only when its own fields are fine; the submit needs every field to be.
  const inStep = (f: FormField) => !spec.steps?.length || (f.step ?? spec.steps[0]!.id) === spec.steps[step]?.id;
  const stepOk = !guided || spec.fields.every((f) => !inStep(f) || !errors[f.key]);

  const next = async () => {
    setTried(true);
    if (!last) {
      if (stepOk) {
        setStep(step + 1);
        setTried(false);
      }
      return;
    }
    if (Object.keys(errors).length > 0) return;
    setBusy(true);
    try {
      await onSubmit(values);
    } catch {
      // The caller sets `error`; the dialog stays open.
    } finally {
      setBusy(false);
    }
  };

  return (
    <DialogContent
      size={size}
      title={title}
      description={description}
      footer={
        <>
          <FormModeSwitch className="mr-auto" />
          {guided && step > 0 ? (
            <Button onClick={() => setStep(step - 1)} disabled={busy}>
              {t("common.back")}
            </Button>
          ) : (
            <Button onClick={onCancel} disabled={busy}>
              {t("common.cancel")}
            </Button>
          )}
          <Button variant={last && danger ? "danger" : "primary"} loading={busy} onClick={next}>
            {last ? submitLabel : t("common.next")}
          </Button>
        </>
      }
    >
      <form
        className="flex flex-col gap-5"
        onSubmit={(e) => {
          e.preventDefault();
          void next();
        }}
      >
        {children}
        {guided ? (
          <GuidedForm spec={spec} values={values} onChange={setValues} showErrors={tried} step={Math.min(step, steps - 1)} />
        ) : (
          <AdvancedForm spec={spec} values={values} onChange={setValues} showErrors={tried} />
        )}
        {error && <Banner status="crit" title={error} />}
        {/* Enter submits from any text field. */}
        <button type="submit" hidden />
      </form>
    </DialogContent>
  );
}
