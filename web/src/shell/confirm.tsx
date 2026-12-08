// SPDX-License-Identifier: AGPL-3.0-only

// The fresh confirmation of when the server refuses a destructive action because the last sign-in or
// confirmation is more than five minutes old, this dialog asks for the second-factor code (or the password when
// the account has none) and the action is sent again (see `request` in api/client.ts).
import { ShieldCheck } from "lucide-react";
import { useEffect, useRef, useState } from "react";
import { useTranslation } from "react-i18next";

import { confirmIdentity, setConfirmationHandler, useSession } from "@/api/client";
import { errorMessage } from "@/lib/format";
import { Button } from "@/ui/button";
import { Banner } from "@/ui/feedback";
import { Field, OtpInput, PasswordInput } from "@/ui/form";
import { Dialog, DialogContent } from "@/ui/overlay";

export function IdentityConfirmation() {
  const { t } = useTranslation();
  const totp = useSession().data?.user.totp_enabled ?? false;
  const settle = useRef<((ok: boolean) => void) | null>(null);
  const [open, setOpen] = useState(false);
  const [secret, setSecret] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);

  useEffect(() => {
    setConfirmationHandler(
      () =>
        new Promise<boolean>((resolve) => {
          settle.current = resolve;
          setSecret("");
          setError(null);
          setOpen(true);
        }),
    );
    return () => setConfirmationHandler(null);
  }, []);

  const finish = (ok: boolean) => {
    settle.current?.(ok);
    settle.current = null;
    setOpen(false);
  };

  const submit = async (value = secret) => {
    if (!value) return;
    setBusy(true);
    setError(null);
    try {
      await confirmIdentity(totp ? { code: value } : { password: value });
      finish(true);
    } catch (e) {
      setSecret("");
      setError(errorMessage(e));
    } finally {
      setBusy(false);
    }
  };

  return (
    <Dialog open={open} onOpenChange={(next) => !next && finish(false)}>
      <DialogContent
        size="sm"
        title={t("confirm.identityTitle")}
        description={t(totp ? "confirm.identityCode" : "confirm.identityPassword")}
        footer={
          <>
            <Button onClick={() => finish(false)} disabled={busy}>
              {t("common.cancel")}
            </Button>
            <Button variant="primary" loading={busy} disabled={!secret} onClick={() => void submit()}>
              <ShieldCheck />
              {t("confirm.identitySubmit")}
            </Button>
          </>
        }
      >
        <form
          className="flex flex-col gap-4"
          onSubmit={(e) => {
            e.preventDefault();
            void submit();
          }}
        >
          {totp ? (
            <Field label={t("confirm.code")}>
              <OtpInput value={secret} onChange={setSecret} onComplete={(v) => void submit(v)} disabled={busy} autoFocus />
            </Field>
          ) : (
            <Field label={t("confirm.password")}>
              <PasswordInput value={secret} onChange={(e) => setSecret(e.target.value)} autoComplete="current-password" autoFocus />
            </Field>
          )}
          <p className="text-xs text-muted">{t("confirm.identityWhy")}</p>
          {error && <Banner status="crit" title={error} />}
          <button type="submit" hidden />
        </form>
      </DialogContent>
    </Dialog>
  );
}
