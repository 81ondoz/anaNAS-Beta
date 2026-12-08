// SPDX-License-Identifier: AGPL-3.0-only

// The guided pairing: the phone must trust the host before it can be backed up. Listing never pairs; this dialog
// asks the device (POST …/pair), which then shows "Trust this computer?" and its passcode, and looks again
// (GET …/pair) until it trusts the host or refused.
import { CheckCircle2, Smartphone } from "lucide-react";
import { useEffect, useState } from "react";
import { useTranslation } from "react-i18next";

import { queryClient } from "@/api/client";
import { Button } from "@/ui/button";
import { Banner, Spinner } from "@/ui/feedback";
import { Stepper } from "@/ui/layout";
import { DialogContent } from "@/ui/overlay";

import { backupError, pairStatus, startPair, type Device } from "./api";

type Phase = "prepare" | "waiting" | "paired" | "denied";

const POLL_MS = 1500;
/** The passcode prompt of the phone does not wait for ever: after this the dialog offers to ask again. */
const GIVE_UP_MS = 120_000;

export function PairDialog({ device, onClose }: { device: Device; onClose: () => void }) {
  const { t } = useTranslation();
  const [phase, setPhase] = useState<Phase>("prepare");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string>();
  const [slow, setSlow] = useState(false);
  const name = device.name || t("backup.device.unnamed");

  const ask = async () => {
    setBusy(true);
    setError(undefined);
    setSlow(false);
    try {
      const r = await startPair(device.udid);
      setPhase(r.state === "paired" ? "paired" : r.state === "denied" ? "denied" : "waiting");
    } catch (e) {
      setError(backupError(e));
    } finally {
      setBusy(false);
    }
  };

  useEffect(() => {
    if (phase !== "waiting") return;
    let stopped = false;
    const started = Date.now();
    const tick = async () => {
      if (stopped) return;
      try {
        const r = await pairStatus(device.udid);
        if (stopped) return;
        if (r.paired) {
          setPhase("paired");
          void queryClient.invalidateQueries({ queryKey: ["backup"] });
          return;
        }
      } catch (e) {
        if (stopped) return;
        setError(backupError(e));
      }
      if (Date.now() - started > GIVE_UP_MS) setSlow(true);
      timer = setTimeout(() => void tick(), POLL_MS);
    };
    let timer = setTimeout(() => void tick(), POLL_MS);
    return () => {
      stopped = true;
      clearTimeout(timer);
    };
  }, [phase, device.udid]);

  const steps = [t("backup.pair.stepPrepare"), t("backup.pair.stepTrust"), t("backup.pair.stepDone")];
  const current = phase === "prepare" ? 0 : phase === "paired" ? 2 : 1;

  return (
    <DialogContent
      size="md"
      title={t("backup.pair.title", { name })}
      footer={
        phase === "paired" ? (
          <Button variant="primary" onClick={onClose}>
            {t("backup.done")}
          </Button>
        ) : (
          <>
            <Button onClick={onClose}>{t("common.cancel")}</Button>
            {phase === "prepare" && (
              <Button variant="primary" loading={busy} onClick={() => void ask()}>
                <Smartphone />
                {t("backup.pair.ask")}
              </Button>
            )}
            {(phase === "denied" || (phase === "waiting" && slow)) && (
              <Button variant="primary" loading={busy} onClick={() => void ask()}>
                {t("backup.pair.again")}
              </Button>
            )}
          </>
        )
      }
    >
      <div className="flex flex-col gap-5">
        <Stepper steps={steps} current={current} label={t("backup.pair.steps")} />
        {phase === "prepare" && (
          <ol className="flex list-decimal flex-col gap-2 pl-5 text-sm text-fg">
            <li>{t("backup.pair.plug")}</li>
            <li>{t("backup.pair.unlock")}</li>
            <li>{t("backup.pair.then")}</li>
          </ol>
        )}
        {phase === "waiting" && (
          <div className="flex flex-col gap-3">
            <div className="flex items-center gap-3 rounded-lg bg-sunken p-4">
              <Spinner label={t("backup.pair.waiting")} />
              <div className="text-sm text-fg">
                <p className="font-medium">{t("backup.pair.waiting")}</p>
                <p className="text-[13px] text-muted">{t("backup.pair.waitingBody")}</p>
              </div>
            </div>
            {slow && <Banner status="warn" title={t("backup.pair.slow")} />}
          </div>
        )}
        {phase === "denied" && (
          <Banner status="crit" title={t("backup.pair.denied")}>
            {t("backup.pair.deniedBody")}
          </Banner>
        )}
        {phase === "paired" && (
          <div className="flex items-center gap-3 rounded-lg bg-ok-soft p-4" role="status">
            <CheckCircle2 className="size-5 shrink-0 text-ok-text" aria-hidden />
            <p className="text-sm text-fg">{t("backup.pair.paired", { name })}</p>
          </div>
        )}
        {error && <Banner status="crit" title={error} />}
      </div>
    </DialogContent>
  );
}
