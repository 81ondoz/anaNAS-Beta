// SPDX-License-Identifier: AGPL-3.0-only

// The account panel, opened from the user menu: who is signed in, the second factor of that account, its passkeys and
// the phones that approve its sign-ins (credentials.tsx). The second factor is optional and any role may
// turn it on or off for itself.
import { ShieldCheck, ShieldOff } from "lucide-react";
import { useState } from "react";
import { useTranslation } from "react-i18next";

import { api, queryClient, useSession } from "@/api/client";
import { RecoveryCodes, TotpSecret } from "@/auth/auth";
import { errorMessage } from "@/lib/format";
import { Button } from "@/ui/button";
import { Banner, StatusBadge } from "@/ui/feedback";
import { Checkbox, Field, OtpInput, PasswordInput } from "@/ui/form";
import { Heading } from "@/ui/heading";
import { DetailList, Separator } from "@/ui/layout";
import { Dialog, DialogContent, toast } from "@/ui/overlay";

import { Passkeys, Phones } from "./credentials";

type View = "home" | "enrol" | "codes" | "disable";

export function AccountDialog({ open, onOpenChange }: { open: boolean; onOpenChange: (open: boolean) => void }) {
  const { t } = useTranslation();
  const user = useSession().data?.user;
  const [view, setView] = useState<View>("home");
  const [enrolment, setEnrolment] = useState<{ totp_secret: string; totp_uri: string } | null>(null);
  const [code, setCode] = useState("");
  const [password, setPassword] = useState("");
  const [codes, setCodes] = useState<string[]>([]);
  const [saved, setSaved] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);

  const home = () => {
    setView("home");
    setEnrolment(null);
    setCode("");
    setPassword("");
    setCodes([]);
    setSaved(false);
    setError(null);
  };

  const run = async (fn: () => Promise<void>) => {
    setBusy(true);
    setError(null);
    try {
      await fn();
    } catch (e) {
      setError(errorMessage(e));
      setCode(""); // a code is good for one attempt
    } finally {
      setBusy(false);
    }
  };
  // The session says whether the second factor is on: ask again, so the warning of the workspace follows.
  const refresh = () => queryClient.invalidateQueries({ queryKey: ["session"] });

  const start = () =>
    void run(async () => {
      setEnrolment(await api("/me/totp/start", { method: "POST" }));
      setView("enrol");
    });
  const confirm = (value: string) =>
    void run(async () => {
      setCodes((await api<{ recovery_codes: string[] }>("/me/totp/confirm", { body: { code: value } })).recovery_codes);
      setView("codes");
      await refresh();
    });
  const disable = (value: string) =>
    void run(async () => {
      await api("/me/totp/disable", { body: { password, code: value } });
      await refresh();
      toast({ tone: "warn", title: t("account.turnedOff") });
      home();
    });

  if (!user) return null;
  const on = user.totp_enabled;
  return (
    <Dialog
      open={open}
      onOpenChange={(next) => {
        // The recovery codes are shown only here: the panel does not close before they are saved.
        if (!next && view === "codes" && !saved) return;
        if (!next) home();
        onOpenChange(next);
      }}
    >
      <DialogContent title={t("account.title")} description={t("account.lead")}>
        <div className="flex flex-col gap-4">
          {view === "home" && (
            <>
              <DetailList
                items={[
                  { label: t("auth.username"), value: user.username },
                  { label: t("account.role"), value: t(`roles.${user.role}`) },
                ]}
              />
              <Separator />
              <div className="flex flex-wrap items-center justify-between gap-2">
                <Heading className="text-sm font-semibold text-fg">{t("account.totp")}</Heading>
                <StatusBadge status={on ? "ok" : user.role === "admin" ? "warn" : "idle"}>{t(on ? "account.on" : "account.off")}</StatusBadge>
              </div>
              <p className="text-[13px] text-muted">{t(on ? "account.onBody" : "account.offBody")}</p>
              {!on && user.role === "admin" && <Banner status="warn" title={t("account.adminWarn")} />}
              {error && <Banner status="crit" title={error} />}
              {on ? (
                <Button variant="danger-outline" className="self-start" onClick={() => setView("disable")}>
                  <ShieldOff />
                  {t("account.turnOff")}
                </Button>
              ) : (
                <Button variant="primary" className="self-start" loading={busy} onClick={start}>
                  <ShieldCheck />
                  {t("account.turnOn")}
                </Button>
              )}
              <Separator />
              <Passkeys onLeave={() => onOpenChange(false)} />
              {on && <Separator />}
              <Phones />
            </>
          )}

          {view === "enrol" && enrolment && (
            <>
              <p className="text-[13px] text-muted">{t("account.scan")}</p>
              <TotpSecret secret={enrolment.totp_secret} uri={enrolment.totp_uri} />
              <Field label={t("auth.code")} hint={t("auth.codeHint")} error={error ?? undefined}>
                <OtpInput value={code} onChange={setCode} onComplete={confirm} disabled={busy} autoFocus />
              </Field>
              <div className="flex justify-between gap-2">
                <Button variant="ghost" onClick={home} disabled={busy}>
                  {t("common.cancel")}
                </Button>
                <Button variant="primary" loading={busy} disabled={code.length !== 6} onClick={() => confirm(code)}>
                  {t("account.turnOn")}
                </Button>
              </div>
            </>
          )}

          {view === "codes" && (
            <>
              <Banner status="ok" title={t("account.turnedOn")} />
              <RecoveryCodes codes={codes} username={user.username} />
              <Checkbox label={t("setup.codesSaved")} checked={saved} onCheckedChange={(v) => setSaved(v === true)} />
              <Button variant="primary" className="self-end" disabled={!saved} onClick={home}>
                {t("dashboard.done")}
              </Button>
            </>
          )}

          {view === "disable" && (
            <>
              <Banner status="warn" title={t("account.disableTitle")}>
                {t("account.disableBody")}
              </Banner>
              <Field label={t("auth.password")}>
                <PasswordInput value={password} onChange={(e) => setPassword(e.target.value)} autoComplete="current-password" autoFocus />
              </Field>
              <Field label={t("auth.code")} hint={t("account.disableCodeHint")} error={error ?? undefined}>
                <OtpInput value={code} onChange={setCode} disabled={busy} />
              </Field>
              <div className="flex justify-between gap-2">
                <Button variant="ghost" onClick={home} disabled={busy}>
                  {t("common.cancel")}
                </Button>
                <Button variant="danger" loading={busy} disabled={!password || code.length !== 6} onClick={() => disable(code)}>
                  {t("account.turnOff")}
                </Button>
              </div>
            </>
          )}
        </div>
      </DialogContent>
    </Dialog>
  );
}
