// SPDX-License-Identifier: AGPL-3.0-only

// The guided restore of one version of a device's backup (POST …/restore). Everything on the
// phone is replaced by the version, so the wizard says so plainly, lists what to do on the phone first, offers the
// options of idevicebackup2 with their defaults, asks for the password of an encrypted backup and for the device's
// name typed, and then follows the job to its end (last_kind/last_state/last_reason of the device).
import { AlertTriangle, CheckCircle2, History, LockKeyhole, Plug, RotateCcw, Smartphone, Square, XCircle } from "lucide-react";
import { useEffect, useState } from "react";
import { useTranslation } from "react-i18next";

import { queryClient, useJob } from "@/api/client";
import { formatBytes, relativeTime } from "@/lib/format";
import { Button } from "@/ui/button";
import { Banner, Progress, Skeleton } from "@/ui/feedback";
import { Checkbox, Field, Input, RadioCards, Switch } from "@/ui/form";
import { Heading } from "@/ui/heading";
import { Stepper } from "@/ui/layout";
import { DialogContent } from "@/ui/overlay";

import { backupError, confirmName, startRestore, stop, useDevices, useVersions, versionDate, type Device, type RestoreOptions } from "./api";
import { PasswordFields, passwordProblem } from "./password";

const DEFAULTS: RestoreOptions = { settings: false, system: false, remove: false, skip_apps: false, reboot: true };
const OPTION_KEYS: (keyof RestoreOptions)[] = ["settings", "system", "remove", "skip_apps", "reboot"];

type Phase = "wizard" | "running";

/** Put it inside a Dialog that mounts it only while open: the password state lives and dies with it. */
export function RestoreWizard({ device: initial, version: preselected, onClose }: { device: Device; version?: string; onClose: () => void }) {
  const { t } = useTranslation();
  const devices = useDevices();
  const device = devices.data?.devices.find((d) => d.udid === initial.udid) ?? initial;
  const versions = useVersions(device.udid);
  const newestFirst = [...(versions.data?.versions ?? [])].reverse();

  const [step, setStep] = useState(0);
  const [version, setVersion] = useState(preselected ?? "");
  const [options, setOptions] = useState<RestoreOptions>(DEFAULTS);
  const [encrypted, setEncrypted] = useState(device.encryption === "on");
  const [password, setPassword] = useState("");
  const [typed, setTyped] = useState("");
  const [tried, setTried] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string>();
  const [phase, setPhase] = useState<Phase>("wizard");
  const [jobId, setJobId] = useState<string | null>(null);

  const name = device.name || t("backup.device.unnamed");
  const expected = confirmName(device);
  const chosen = newestFirst.find((v) => v.snapshot === version) ?? (version ? undefined : newestFirst[0]);
  const chosenSnapshot = chosen?.snapshot ?? "";
  const steps = [t("backup.restore.stepVersion"), t("backup.restore.stepBefore"), t("backup.restore.stepOptions"), t("backup.restore.stepConfirm")];

  const stepOk = (i: number) => {
    if (i === 0) return chosenSnapshot !== "";
    if (i === 2) return !encrypted || passwordProblem(password, t) === undefined;
    if (i === 3) return typed === expected;
    return true;
  };

  const submit = async () => {
    setTried(true);
    if (![0, 2, 3].every(stepOk)) return;
    const secret = encrypted ? password : undefined;
    // Cleared on submit, whatever the answer: a refused password is typed again.
    setPassword("");
    setTried(false);
    setBusy(true);
    setError(undefined);
    try {
      const job = await startRestore(device.udid, { version: chosenSnapshot, confirm_name: typed, ...options, ...(secret ? { password: secret } : {}) });
      setJobId(job.id);
      setPhase("running");
    } catch (e) {
      setError(backupError(e));
      const code = (e as { code?: string }).code;
      if (code === "invalid_password") setStep(2);
      if (code === "confirm_mismatch") setTyped("");
    } finally {
      setBusy(false);
    }
  };

  const next = () => {
    setTried(true);
    if (!stepOk(step)) return;
    setTried(false);
    setError(undefined);
    if (step < steps.length - 1) setStep(step + 1);
    else void submit();
  };

  /** Back to the wizard after a failed restore, at the step that fixes it. */
  const again = (at: number) => {
    setPhase("wizard");
    setJobId(null);
    setTyped("");
    setError(undefined);
    setStep(at);
  };

  if (phase !== "wizard") {
    return <RestoreProgress device={device} jobId={jobId!} reboot={options.reboot} onClose={onClose} onAgain={again} />;
  }

  return (
    <DialogContent
      size="lg"
      title={t("backup.restore.title", { name })}
      description={t("backup.restore.lead")}
      onInteractOutside={(e) => e.preventDefault()}
      footer={
        <>
          {step > 0 ? (
            <Button onClick={() => setStep(step - 1)} disabled={busy}>
              {t("common.back")}
            </Button>
          ) : (
            <Button onClick={onClose} disabled={busy}>
              {t("common.cancel")}
            </Button>
          )}
          <Button variant={step === steps.length - 1 ? "danger" : "primary"} loading={busy} disabled={step === steps.length - 1 && typed !== expected} onClick={next}>
            {step === steps.length - 1 ? (
              <>
                <RotateCcw />
                {t("backup.restore.start")}
              </>
            ) : (
              t("common.next")
            )}
          </Button>
        </>
      }
    >
      <form
        className="flex flex-col gap-5"
        onSubmit={(e) => {
          e.preventDefault();
          next();
        }}
      >
        <Stepper steps={steps} current={step} label={t("backup.restore.steps")} />

        {step === 0 &&
          (versions.isPending ? (
            <Skeleton className="h-32" />
          ) : newestFirst.length === 0 ? (
            <Banner status="warn" title={t("backup.errors.no_backup")} />
          ) : (
            <div className="flex flex-col gap-3">
              <p className="text-[13px] text-muted">{t("backup.restore.chooseVersion")}</p>
              <div className="max-h-72 overflow-y-auto">
                <RadioCards
                  label={t("backup.restore.version")}
                  value={chosenSnapshot}
                  onValueChange={setVersion}
                  options={newestFirst.map((v, i) => ({
                    value: v.snapshot,
                    label: `${versionDate(v).toLocaleString()}${i === 0 ? ` · ${t("backup.versions.newest")}` : ""}`,
                    description: `${relativeTime(versionDate(v))} · ${t("backup.versions.backupSize", { size: formatBytes(v.referenced_bytes) })}`,
                  }))}
                />
              </div>
            </div>
          ))}

        {step === 1 && (
          <div className="flex flex-col gap-4">
            <Banner status="crit" title={t("backup.restore.replaced", { name })}>
              {chosen && t("backup.restore.replacedBody", { date: versionDate(chosen).toLocaleString() })}
            </Banner>
            <div>
              <Heading className="mb-2 text-[13px] font-semibold text-fg">{t("backup.restore.beforeTitle")}</Heading>
              <ol className="flex flex-col gap-2.5 text-sm text-fg">
                <li className="flex gap-2.5">
                  <Smartphone className="mt-0.5 size-4 shrink-0 text-muted" aria-hidden />
                  <span>
                    <span className="font-medium">{t("backup.restore.findMy")}</span>
                    <span className="block text-[13px] text-muted">{t("backup.restore.findMyHow")}</span>
                  </span>
                </li>
                <li className="flex gap-2.5">
                  <LockKeyhole className="mt-0.5 size-4 shrink-0 text-muted" aria-hidden />
                  <span>
                    <span className="font-medium">{t("backup.restore.unlock")}</span>
                    <span className="block text-[13px] text-muted">{t("backup.restore.unlockHow")}</span>
                  </span>
                </li>
                <li className="flex gap-2.5">
                  <Plug className="mt-0.5 size-4 shrink-0 text-muted" aria-hidden />
                  <span>
                    <span className="font-medium">{t("backup.restore.plugged")}</span>
                    <span className="block text-[13px] text-muted">{t("backup.restore.pluggedHow")}</span>
                  </span>
                </li>
              </ol>
            </div>
            {!device.connected && <Banner status="warn" title={t("backup.errors.not_connected")} />}
          </div>
        )}

        {step === 2 && (
          <div className="flex flex-col gap-5">
            <div className="flex flex-col gap-3">
              {OPTION_KEYS.map((k) => (
                <Switch
                  key={k}
                  label={t(`backup.restore.option.${k}`)}
                  description={`${t(`backup.restore.option.${k}Help`)} ${t("backup.restore.defaultIs", { value: t(DEFAULTS[k] ? "form.on" : "form.off") })}`}
                  checked={options[k]}
                  onCheckedChange={(v) => setOptions({ ...options, [k]: v })}
                />
              ))}
            </div>
            <div className="flex flex-col gap-3 rounded-lg border border-border p-4">
              {device.encryption === "on" ? (
                <p className="text-[13px] text-muted">{t("backup.restore.encryptedKnown")}</p>
              ) : (
                <Checkbox
                  label={t("backup.restore.encryptedAsk")}
                  description={t("backup.restore.encryptedAskHelp")}
                  checked={encrypted}
                  onCheckedChange={(v) => {
                    setEncrypted(v === true);
                    setPassword("");
                  }}
                />
              )}
              {encrypted && (
                <PasswordFields
                  purpose="current"
                  value={password}
                  onChange={setPassword}
                  showErrors={tried}
                  label={t("backup.restore.password")}
                  hint={t("backup.restore.passwordHint")}
                />
              )}
            </div>
          </div>
        )}

        {step === 3 && (
          <div className="flex flex-col gap-4">
            <Banner status="crit" title={t("backup.restore.replaced", { name })}>
              {chosen && t("backup.restore.replacedBody", { date: versionDate(chosen).toLocaleString() })}
            </Banner>
            <ul className="flex flex-col gap-1 text-[13px] text-fg">
              {OPTION_KEYS.filter((k) => options[k]).map((k) => (
                <li key={k}>· {t(`backup.restore.option.${k}`)}</li>
              ))}
              {OPTION_KEYS.every((k) => !options[k]) && <li>· {t("backup.restore.noOptions")}</li>}
              <li>· {t(encrypted ? "backup.restore.withPassword" : "backup.restore.withoutPassword")}</li>
            </ul>
            <Field label={t("backup.restore.typeName", { name: expected })} hint={device.name ? undefined : t("backup.restore.typeUdid")}>
              <Input mono value={typed} onChange={(e) => setTyped(e.target.value)} autoComplete="off" spellCheck={false} placeholder={expected} autoFocus />
            </Field>
            <p className="text-xs text-muted">{t("backup.restore.fresh")}</p>
          </div>
        )}

        {tried && !stepOk(step) && step === 0 && <Banner status="warn" title={t("backup.restore.pickVersion")} />}
        {error && <Banner status="crit" title={error} />}
        <button type="submit" hidden />
      </form>
    </DialogContent>
  );
}

const ended = (s: string) => s === "succeeded" || s === "failed" || s === "cancelled" || s === "interrupted";

interface ProgressProps {
  device: Device;
  jobId: string;
  reboot: boolean;
  onClose: () => void;
  onAgain: (step: number) => void;
}

/** The running restore and how it ended, with what to do next. */
function RestoreProgress({ device, jobId, reboot, onClose, onAgain }: ProgressProps) {
  const { t } = useTranslation();
  const job = useJob(jobId).data?.job;
  const [stopping, setStopping] = useState(false);
  const [error, setError] = useState<string>();
  const name = device.name || t("backup.device.unnamed");
  // The device row says how the restore ended once the backend has recorded it.
  const mine = device.last_job === jobId && device.last_kind === "restore";
  const state = mine ? device.last_state : "";
  const done = ended(state);
  // The job ends on the socket first: read the device again so its end shows at once.
  const jobEnded = !!job && ended(job.state);
  useEffect(() => {
    if (jobEnded) void queryClient.invalidateQueries({ queryKey: ["backup"] });
  }, [jobEnded]);

  const stopNow = async () => {
    setStopping(true);
    setError(undefined);
    try {
      await stop(device.udid);
    } catch (e) {
      setError(backupError(e));
    } finally {
      setStopping(false);
    }
  };

  const reason = device.last_reason;
  const againAt = reason === "password" ? 2 : 1;

  return (
    <DialogContent
      size="md"
      title={t("backup.restore.title", { name })}
      footer={
        done ? (
          <>
            <Button onClick={onClose}>{t("common.close")}</Button>
            {state !== "succeeded" && (
              <Button variant="primary" onClick={() => onAgain(againAt)}>
                <RotateCcw />
                {t("backup.restore.again")}
              </Button>
            )}
          </>
        ) : (
          <>
            <Button onClick={onClose}>{t("backup.restore.hide")}</Button>
            <Button variant="danger" loading={stopping} onClick={() => void stopNow()}>
              <Square />
              {t("backup.stop")}
            </Button>
          </>
        )
      }
    >
      <div className="flex flex-col gap-4" data-restore-state={state || "running"}>
        {!done && (
          <div className="flex flex-col gap-2">
            <p className="flex items-center gap-2 text-sm font-medium text-fg">
              <History className="size-4 text-info-text" aria-hidden />
              {t("backup.restore.running", { name })}
            </p>
            <Progress value={job && job.state === "running" ? job.progress : undefined} label={t("backup.restore.running", { name })} />
            <p className="text-[13px] text-muted">{t("backup.restore.runningBody")}</p>
          </div>
        )}
        {state === "succeeded" && (
          <div className="flex items-start gap-3 rounded-lg bg-ok-soft p-4" role="status">
            <CheckCircle2 className="mt-0.5 size-5 shrink-0 text-ok-text" aria-hidden />
            <div className="text-sm text-fg">
              <p className="font-medium">{t("backup.restore.succeeded")}</p>
              <p className="text-[13px] text-muted">{t(reboot ? "backup.restore.succeededReboot" : "backup.restore.succeededNoReboot")}</p>
            </div>
          </div>
        )}
        {state === "failed" && (
          <Banner status="crit" title={reason ? t(`backup.reason.${reason}`) : t("backup.restore.failed")}>
            {reason ? t(`backup.reason.${reason}Do`) : device.last_error}
          </Banner>
        )}
        {(state === "cancelled" || state === "interrupted") && (
          <div className="flex items-start gap-3 rounded-lg bg-warn-soft p-4" role="status">
            {state === "cancelled" ? <XCircle className="mt-0.5 size-5 shrink-0 text-warn-text" aria-hidden /> : <AlertTriangle className="mt-0.5 size-5 shrink-0 text-warn-text" aria-hidden />}
            <p className="text-sm text-fg">{t(`backup.restore.${state}`)}</p>
          </div>
        )}
        {error && <Banner status="crit" title={error} />}
      </div>
    </DialogContent>
  );
}
