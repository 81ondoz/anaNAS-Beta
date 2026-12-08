// SPDX-License-Identifier: AGPL-3.0-only

// The rules of the guard: detection on or off, the canaries, the thresholds per NAS account within a
// time window, the extra ransomware endings, and the exclusions. The rules are one document: every section sends
// all of it again with its own part changed (PUT /guard/rules, fresh confirmation), and the host takes it at once.
import { useState, type ReactNode } from "react";
import { useTranslation } from "react-i18next";

import { errorMessage } from "@/lib/format";
import { useCan } from "@/shell/centres";
import { Button } from "@/ui/button";
import { Banner } from "@/ui/feedback";
import { Checkbox, Field, Input, Switch, Textarea } from "@/ui/form";
import { Card } from "@/ui/layout";
import { Loaded } from "@/ui/loaded";
import { toast } from "@/ui/overlay";
import { AppSection } from "@/ui/app";

import { lines, saveRules, useGuard, type GuardRules, type GuardState } from "./api";

/** Saves the rules and says whether the host took them. */
export function useSaveRules() {
  const { t } = useTranslation();
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string>();
  const save = async (rules: GuardRules) => {
    setBusy(true);
    setError(undefined);
    try {
      const s = await saveRules(rules);
      if (s.applied.error) toast({ tone: "warn", title: t("guard.rules.savedNotApplied"), description: s.applied.error });
      else toast({ tone: "ok", title: t("guard.rules.saved") });
      return true;
    } catch (e) {
      setError(errorMessage(e));
      return false;
    } finally {
      setBusy(false);
    }
  };
  return { busy, error, save };
}

/** The section's content once the state is read: drafts start from the saved rules. */
function WithRules({ children }: { children: (s: GuardState) => ReactNode }) {
  const state = useGuard();
  return <Loaded query={state}>{children}</Loaded>;
}

const limits = {
  rate_files: [5, 100000],
  rate_seconds: [10, 3600],
  delete_files: [5, 1000000],
  extension_files: [1, 1000],
} as const;
type Limit = keyof typeof limits;

const extensionOk = (e: string) => /^\.[A-Za-z0-9_!.-]{1,24}$/.test(e);

function ThresholdsForm({ rules }: { rules: GuardRules }) {
  const { t } = useTranslation();
  const canWrite = useCan("guard.write");
  const { busy, error, save } = useSaveRules();
  const [enabled, setEnabled] = useState(rules.enabled);
  const [canaries, setCanaries] = useState(rules.canaries);
  const [nums, setNums] = useState<Record<Limit, string>>({
    rate_files: String(rules.rate_files),
    rate_seconds: String(rules.rate_seconds),
    delete_files: String(rules.delete_files),
    extension_files: String(rules.extension_files),
  });
  const [extensions, setExtensions] = useState(rules.extensions.join("\n"));
  const [shown, setShown] = useState(false);

  const numError = (k: Limit) => {
    const v = Number(nums[k]);
    const [min, max] = limits[k];
    return Number.isInteger(v) && v >= min && v <= max ? undefined : t("guard.rules.range", { min, max });
  };
  const ext = lines(extensions).map((e) => (e.startsWith(".") ? e : `.${e}`).toLowerCase());
  const badExt = ext.filter((e) => !extensionOk(e));
  const extError = badExt.length ? t("guard.rules.badExtensions", { list: badExt.join(", ") }) : ext.length > 200 ? t("guard.rules.tooMany", { max: 200 }) : undefined;
  const invalid = (Object.keys(limits) as Limit[]).some((k) => numError(k)) || !!extError;

  const submit = () => {
    setShown(true);
    if (invalid) return;
    void save({
      ...rules,
      enabled,
      canaries,
      rate_files: Number(nums.rate_files),
      rate_seconds: Number(nums.rate_seconds),
      delete_files: Number(nums.delete_files),
      extension_files: Number(nums.extension_files),
      extensions: ext,
    });
  };

  const num = (k: Limit, unit: string) => (
    <Field label={t(`guard.rules.${k}`)} hint={t(`guard.rules.${k}Help`)} error={shown ? numError(k) : undefined}>
      <Input type="number" inputMode="numeric" min={limits[k][0]} max={limits[k][1]} value={nums[k]} disabled={!canWrite} onChange={(e) => setNums({ ...nums, [k]: e.target.value })} suffix={unit} />
    </Field>
  );

  return (
    <>
      {!enabled && <Banner status="warn" title={t("guard.status.off")}>{t("guard.rules.offLead")}</Banner>}
      <Card title={t("guard.rules.detection")}>
        <div className="flex flex-col gap-4">
          <Switch checked={enabled} onCheckedChange={setEnabled} disabled={!canWrite} label={t("guard.rules.enabled")} description={t("guard.rules.enabledHelp")} />
          <Switch checked={canaries} onCheckedChange={setCanaries} disabled={!canWrite} label={t("guard.rules.canaries")} description={t("guard.rules.canariesHelp")} />
        </div>
      </Card>
      <Card title={t("guard.rules.thresholds")}>
        <div className="grid gap-4 @xl:grid-cols-2">
          {num("rate_files", t("guard.rules.files"))}
          {num("rate_seconds", t("guard.rules.seconds"))}
          {num("delete_files", t("guard.rules.files"))}
          {num("extension_files", t("guard.rules.files"))}
        </div>
        <p className="mt-3 text-[13px] text-muted">{t("guard.rules.created")}</p>
      </Card>
      <Card title={t("guard.rules.extensions")}>
        <Field label={t("guard.rules.extensionsLabel")} hint={t("guard.rules.extensionsHelp")} error={shown ? extError : undefined}>
          <Textarea rows={4} className="font-mono text-[13px]" value={extensions} disabled={!canWrite} onChange={(e) => setExtensions(e.target.value)} placeholder=".locked" spellCheck={false} />
        </Field>
      </Card>
      {error && <Banner status="crit" title={error} />}
      {canWrite && (
        <div className="flex justify-end">
          <Button variant="primary" loading={busy} onClick={submit}>
            {t("guard.rules.save")}
          </Button>
        </div>
      )}
    </>
  );
}

export function Thresholds() {
  const { t } = useTranslation();
  return (
    <AppSection title={t("guard.rules.title")} description={t("guard.rules.lead")}>
      <WithRules>{(s) => <ThresholdsForm rules={s.rules} />}</WithRules>
    </AppSection>
  );
}

/** An IPv4 or IPv6 address, optionally with a prefix length; the backend checks it properly. */
const addressOk = (a: string) => /^[0-9a-fA-F:.]+(\/\d{1,3})?$/.test(a) && (a.includes(".") || a.includes(":"));

function ExclusionsForm({ state }: { state: GuardState }) {
  const { t } = useTranslation();
  const canWrite = useCan("guard.write");
  const { busy, error, save } = useSaveRules();
  const ex = state.rules.exclusions;
  const [accounts, setAccounts] = useState(ex.accounts.join("\n"));
  const [addresses, setAddresses] = useState(ex.addresses.join("\n"));
  const [shares, setShares] = useState(new Set(ex.shares));
  const [shown, setShown] = useState(false);

  const badAddresses = lines(addresses).filter((a) => !addressOk(a));
  const addrError = badAddresses.length ? t("guard.exclusions.badAddresses", { list: badAddresses.join(", ") }) : undefined;
  // A share excluded earlier and gone since is kept, so saving does not drop it silently.
  const shareNames = [...new Set([...state.shares.map((s) => s.name), ...ex.shares])].sort();

  const submit = () => {
    setShown(true);
    if (addrError) return;
    void save({ ...state.rules, exclusions: { accounts: lines(accounts), addresses: lines(addresses), shares: [...shares] } });
  };

  return (
    <>
      <Banner status="info" title={t("guard.exclusions.warn")}>{t("guard.exclusions.warnLead")}</Banner>
      <Card title={t("guard.exclusions.who")}>
        <div className="grid gap-4 @xl:grid-cols-2">
          <Field label={t("guard.exclusions.accounts")} hint={t("guard.exclusions.accountsHelp")}>
            <Textarea rows={4} className="font-mono text-[13px]" value={accounts} disabled={!canWrite} onChange={(e) => setAccounts(e.target.value)} spellCheck={false} />
          </Field>
          <Field label={t("guard.exclusions.addresses")} hint={t("guard.exclusions.addressesHelp")} error={shown ? addrError : undefined}>
            <Textarea rows={4} className="font-mono text-[13px]" value={addresses} disabled={!canWrite} onChange={(e) => setAddresses(e.target.value)} placeholder="192.168.1.20&#10;10.0.0.0/24" spellCheck={false} />
          </Field>
        </div>
      </Card>
      <Card title={t("guard.exclusions.shares")}>
        {shareNames.length === 0 ? (
          <p className="text-[13px] text-muted">{t("guard.status.noShares")}</p>
        ) : (
          <div className="flex flex-col gap-2.5">
            {shareNames.map((n) => (
              <Checkbox
                key={n}
                label={n}
                disabled={!canWrite}
                checked={shares.has(n)}
                onCheckedChange={(v) => {
                  const next = new Set(shares);
                  if (v === true) next.add(n);
                  else next.delete(n);
                  setShares(next);
                }}
              />
            ))}
          </div>
        )}
      </Card>
      {error && <Banner status="crit" title={error} />}
      {canWrite && (
        <div className="flex justify-end">
          <Button variant="primary" loading={busy} onClick={submit}>
            {t("guard.exclusions.save")}
          </Button>
        </div>
      )}
    </>
  );
}

export function Exclusions() {
  const { t } = useTranslation();
  return (
    <AppSection title={t("guard.exclusions.title")} description={t("guard.exclusions.lead")}>
      <WithRules>{(s) => <ExclusionsForm state={s} />}</WithRules>
    </AppSection>
  );
}
