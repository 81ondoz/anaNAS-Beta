// SPDX-License-Identifier: AGPL-3.0-only

// Where a device backs up and what is kept (PUT /backup/ios/devices/{udid}): a NAS pool, the versions kept (0 keeps
// all) and the days without a backup before a warning (0 never). The pool is fixed once the first backup has made
// the dataset <pool>/backup/ios/<udid>.
import { useState } from "react";
import { useTranslation } from "react-i18next";

import { useSystemInfo } from "@/api/client";
import { FormDialog, formDefaults, type FormSpec } from "@/ui/described-form";
import { Banner } from "@/ui/feedback";
import { DetailList } from "@/ui/layout";

import { backupError, saveSettings, type Device } from "./api";

const whole = (v: string, max: number) => /^\d{1,4}$/.test(v.trim()) && Number(v) <= max;

export function SettingsDialog({ device, onClose }: { device: Device; onClose: () => void }) {
  const { t } = useTranslation();
  const pools = useSystemInfo().data?.host?.nas_pools ?? [];
  const [error, setError] = useState<string>();
  const fixed = device.dataset !== "";
  const spec: FormSpec = {
    fields: [
      ...(fixed
        ? []
        : [
            {
              key: "pool",
              level: "basic" as const,
              kind: "select" as const,
              label: t("backup.settings.pool"),
              help: t("backup.settings.poolHelp"),
              default: device.pool || pools[0] || "",
              options: pools.map((p) => ({ value: p, label: p })),
              validate: (v: unknown) => (v === "" ? t("backup.settings.poolNone") : undefined),
            },
          ]),
      {
        key: "keep",
        level: "basic",
        kind: "text",
        label: t("backup.settings.keep"),
        help: t("backup.settings.keepHelp"),
        example: "10",
        default: "10",
        validate: (v) => (whole(String(v), 1000) ? undefined : t("backup.settings.keepRange")),
      },
      {
        key: "stale_days",
        level: "advanced",
        kind: "text",
        label: t("backup.settings.stale"),
        help: t("backup.settings.staleHelp"),
        example: "7",
        default: "7",
        validate: (v) => (whole(String(v), 365) ? undefined : t("backup.settings.staleRange")),
      },
    ],
  };
  // A device never set up starts at the suggested values; one already set up from what is stored.
  const initial = formDefaults(spec, device.pool ? { keep: String(device.keep), stale_days: String(device.stale_days) } : {});
  return (
    <FormDialog
      spec={spec}
      title={t("backup.settings.title", { name: device.name || t("backup.device.unnamed") })}
      description={t("backup.settings.lead")}
      submitLabel={t("common.save")}
      initial={initial}
      error={error}
      onCancel={onClose}
      onSubmit={async (v) => {
        setError(undefined);
        try {
          await saveSettings(device.udid, { pool: fixed ? device.pool : String(v.pool), keep: Number(v.keep), stale_days: Number(v.stale_days) });
          onClose();
        } catch (e) {
          setError(backupError(e));
          throw e;
        }
      }}
    >
      {fixed ? (
        <DetailList items={[{ label: t("backup.settings.where"), value: device.dataset, mono: true }]} />
      ) : (
        pools.length === 0 && <Banner status="warn" title={t("backup.settings.noPools")} />
      )}
    </FormDialog>
  );
}
