// SPDX-License-Identifier: AGPL-3.0-only

// Turning the encryption of a device's backups on or off (PUT …/encryption). An encrypted backup also holds the
// saved passwords, Wi-Fi networks and Health data. The password stays with the user: anaNAS never stores it, so a
// lost password means a backup that cannot be restored.
import { Lock, LockOpen, Smartphone } from "lucide-react";
import { useState } from "react";
import { useTranslation } from "react-i18next";

import { Button } from "@/ui/button";
import { Banner } from "@/ui/feedback";
import { Segmented } from "@/ui/form";
import { DialogContent } from "@/ui/overlay";

import { backupError, setEncryption, type Device } from "./api";
import { PasswordFields, passwordsOk } from "./password";

/** Put it inside a Dialog that mounts it only while open, so the password state dies with the dialog. */
export function EncryptionDialog({ device, onDone }: { device: Device; onDone: (turnedOn?: boolean) => void }) {
  const { t } = useTranslation();
  const [enable, setEnable] = useState(device.encryption !== "on");
  const [password, setPassword] = useState("");
  const [repeat, setRepeat] = useState("");
  const [tried, setTried] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string>();
  const purpose = enable ? "new" : "current";
  const name = device.name || device.udid;

  const clear = () => {
    setPassword("");
    setRepeat("");
  };

  const submit = async () => {
    setTried(true);
    if (!passwordsOk(purpose, password, repeat, t)) return;
    const value = password;
    // Cleared on submit: a refused password is typed again, never kept in the form.
    clear();
    setTried(false);
    setBusy(true);
    setError(undefined);
    try {
      await setEncryption(device.udid, enable, value);
      onDone(enable);
    } catch (e) {
      setError(backupError(e));
    } finally {
      setBusy(false);
    }
  };

  return (
    <DialogContent
      size="md"
      title={t("backup.encryption.title", { name })}
      description={t("backup.encryption.lead")}
      onInteractOutside={(e) => busy && e.preventDefault()}
      onEscapeKeyDown={(e) => busy && e.preventDefault()}
      footer={
        <>
          <Button onClick={() => onDone()} disabled={busy}>
            {t("common.cancel")}
          </Button>
          <Button variant="primary" loading={busy} onClick={() => void submit()}>
            {enable ? <Lock /> : <LockOpen />}
            {t(enable ? "backup.encryption.turnOn" : "backup.encryption.turnOff")}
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
        <Segmented
          label={t("backup.encryption.choice")}
          value={enable ? "on" : "off"}
          onValueChange={(v) => {
            setEnable(v === "on");
            clear();
            setTried(false);
            setError(undefined);
          }}
          options={[
            { value: "on", label: t("backup.encryption.on"), icon: Lock },
            { value: "off", label: t("backup.encryption.off"), icon: LockOpen },
          ]}
        />
        <p className="text-[13px] text-muted">{t(enable ? "backup.encryption.onBody" : "backup.encryption.offBody")}</p>
        {device.encryption === "" && <p className="text-[13px] text-muted">{t("backup.encryption.unknown")}</p>}
        <PasswordFields
          purpose={purpose}
          value={password}
          repeat={repeat}
          onChange={setPassword}
          onRepeatChange={setRepeat}
          showErrors={tried}
          hint={enable ? t("backup.encryption.newHint") : t("backup.encryption.currentHint")}
          autoFocus
        />
        {enable && <Banner status="warn" title={t("backup.encryption.keep")} />}
        {busy && (
          <Banner status="info" title={t("backup.encryption.onPhone")}>
            <span className="inline-flex items-center gap-1.5">
              <Smartphone className="size-3.5" aria-hidden />
              {t("backup.encryption.onPhoneBody")}
            </span>
          </Banner>
        )}
        {error && <Banner status="crit" title={error} />}
        <button type="submit" hidden />
      </form>
    </DialogContent>
  );
}
