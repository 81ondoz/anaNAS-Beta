// SPDX-License-Identifier: AGPL-3.0-only

// The backup password fields of the encryption dialog and the restore. The value lives only
// in the state of the dialog that shows them: never in the query cache, the URL, storage, a log or a toast; the
// dialog clears it when it submits and when it closes. The rule is the backend's: 1 to 255 printable ASCII
// characters (space to tilde). A problem is described by the kinds of characters refused, never by the value.
import type { TFunction } from "i18next";
import { useTranslation } from "react-i18next";

import { Field, PasswordInput } from "@/ui/form";

export const MAX_PASSWORD = 255;

type Kind = "breaks" | "control" | "letters" | "emoji" | "other";

/** The kinds of refused characters in a value, in a fixed order; empty when every character is accepted. */
export function refusedKinds(value: string): Kind[] {
  const found = new Set<Kind>();
  for (const ch of value) {
    const c = ch.codePointAt(0)!;
    if (c >= 0x20 && c <= 0x7e) continue;
    if (ch === "\t" || ch === "\n" || ch === "\r") found.add("breaks");
    else if (c < 0x20 || c === 0x7f || (c >= 0x80 && c < 0xa0)) found.add("control");
    else if (/\p{Extended_Pictographic}/u.test(ch) || (c >= 0xfe00 && c <= 0xfe0f) || c === 0x200d) found.add("emoji");
    else if (/\p{L}|\p{M}/u.test(ch)) found.add("letters");
    else found.add("other");
  }
  return (["breaks", "control", "letters", "emoji", "other"] as Kind[]).filter((k) => found.has(k));
}

/** What is wrong with a backup password, or undefined when the backend will accept it. */
export function passwordProblem(value: string, t: TFunction): string | undefined {
  if (value.length === 0) return t("backup.password.empty");
  const kinds = refusedKinds(value);
  if (kinds.length > 0) return t("backup.password.refused", { kinds: kinds.map((k) => t(`backup.password.kind.${k}`)).join(", ") });
  // Every character is ASCII now, so the length in characters is the length in bytes the host counts.
  if (value.length > MAX_PASSWORD) return t("backup.password.long", { max: MAX_PASSWORD, count: value.length });
  return undefined;
}

interface PasswordFieldsProps {
  /** `new` asks for a new password twice; `current` asks for an existing one once. */
  purpose: "new" | "current";
  value: string;
  repeat?: string;
  onChange: (value: string) => void;
  onRepeatChange?: (value: string) => void;
  /** Show the problems even before the user typed (after a refused submit). */
  showErrors: boolean;
  label?: string;
  hint?: string;
  autoFocus?: boolean;
}

/** One or two password inputs with the rule checked as the user types. */
export function PasswordFields({ purpose, value, repeat = "", onChange, onRepeatChange, showErrors, label, hint, autoFocus }: PasswordFieldsProps) {
  const { t } = useTranslation();
  const problem = passwordProblem(value, t);
  // An empty field is not an error until the user tries to go on.
  const shown = value.length > 0 || showErrors ? problem : undefined;
  const mismatch = purpose === "new" && (repeat.length > 0 || showErrors) && !problem && repeat !== value ? t("backup.password.mismatch") : undefined;
  return (
    <div className="flex flex-col gap-4">
      <Field label={label ?? t(purpose === "new" ? "backup.password.new" : "backup.password.current")} hint={hint ?? t("backup.password.rule")} error={shown}>
        <PasswordInput
          value={value}
          onChange={(e) => onChange(e.target.value)}
          autoComplete={purpose === "new" ? "new-password" : "current-password"}
          spellCheck={false}
          autoCapitalize="off"
          autoCorrect="off"
          autoFocus={autoFocus}
          data-backup-password
        />
      </Field>
      {purpose === "new" && (
        <Field label={t("backup.password.repeat")} error={mismatch}>
          <PasswordInput
            value={repeat}
            onChange={(e) => onRepeatChange?.(e.target.value)}
            autoComplete="new-password"
            spellCheck={false}
            autoCapitalize="off"
            autoCorrect="off"
            data-backup-password
          />
        </Field>
      )}
    </div>
  );
}

/** Whether the fields can be sent. */
export const passwordsOk = (purpose: "new" | "current", value: string, repeat: string, t: TFunction) =>
  passwordProblem(value, t) === undefined && (purpose === "current" || repeat === value);
