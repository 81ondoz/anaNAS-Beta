// SPDX-License-Identifier: AGPL-3.0-only

// Disk wipe: a disk in a new installation is rarely empty. Before a pool can use it, the interface shows
// what is on it (partitions, file systems, labels, the pool an old ZFS label names, the guests that name it), and
// either says why it cannot be cleared or asks for the serial number printed on the disk before clearing it.
import { Eraser } from "lucide-react";
import { useTranslation } from "react-i18next";

import { ApiError, write, type FreeDisk } from "@/api/client";
import { formatBytes } from "@/lib/format";
import { reportError } from "@/shell/centres";
import { Button } from "@/ui/button";
import { Banner, Badge } from "@/ui/feedback";
import { Heading } from "@/ui/heading";
import { ConfirmDialog, toast } from "@/ui/overlay";

/** What zfs.disk.list found on a disk, one line per device; a short line when nothing was found. */
export function DiskContents({ disk }: { disk: FreeDisk }) {
  const { t } = useTranslation();
  const parts = disk.contents ?? [];
  const guests = disk.guests ?? [];
  if (parts.length === 0 && guests.length === 0) return <p className="text-[13px] text-muted">{t("storage.wipe.nothing")}</p>;
  return (
    <div className="flex flex-col gap-2">
      {parts.length > 0 && (
        <ul aria-label={t("storage.wipe.contents", { dev: disk.dev })} className="flex flex-col divide-y divide-border rounded-lg border border-border text-[13px]">
          {parts.map((p) => (
            <li key={p.dev} className="flex flex-col gap-0.5 px-3 py-2">
              <span className="flex flex-wrap items-baseline justify-between gap-x-3">
                <code className="text-xs">{p.dev}</code>
                <span className="tabular text-xs text-muted">{formatBytes(p.size_bytes)}</span>
              </span>
              <span className="flex flex-wrap items-center gap-1.5 text-xs text-muted">
                <Badge>{t(`storage.wipe.type.${p.type}`, { defaultValue: p.type })}</Badge>
                {p.fstype && <Badge tone="accent">{p.fstype}</Badge>}
                {p.fstype === "zfs_member" && p.label ? (
                  <span>{t("storage.wipe.zfsPool", { pool: p.label })}</span>
                ) : (
                  p.label && <span>{t("storage.wipe.label", { label: p.label })}</span>
                )}
                {p.mountpoints.length > 0 && <span>{t("storage.wipe.mountedAt", { paths: p.mountpoints.join(", ") })}</span>}
              </span>
            </li>
          ))}
        </ul>
      )}
      {guests.length > 0 && <p className="text-[13px] text-fg">{t("storage.wipe.guests", { count: guests.length, ids: guests.join(", ") })}</p>}
    </div>
  );
}

/** What the user types to confirm: the serial number, or the stable id when the disk reports none. */
export const wipeConfirmation = (d: FreeDisk) => d.serial?.trim() || d.id;

/**
 * The destructive dialog: refused with the reason when the agent would refuse, else the contents and the serial
 * to type. The backend asks for a fresh confirmation; `request` opens that dialog and sends it again.
 */
export function WipeDialog({ disk, onClose }: { disk: FreeDisk | null; onClose: () => void }) {
  const { t } = useTranslation();
  const blocker = disk?.wipe_blocker ?? null;
  const confirm = disk ? wipeConfirmation(disk) : "";

  const wipe = async () => {
    if (!disk) return;
    try {
      await write(`/storage/disks/${encodeURIComponent(disk.id)}/wipe`, { body: { confirm } }, ["free-disks", "disks", "assistant"]);
      toast({ tone: "ok", title: t("storage.wipe.done"), description: disk.dev });
    } catch (e) {
      if (e instanceof ApiError && e.code === "confirm_mismatch") toast({ tone: "crit", title: t("storage.wipe.mismatch") });
      else reportError(e);
      throw e;
    }
  };

  return (
    <ConfirmDialog
      open={disk !== null}
      onOpenChange={(open) => !open && onClose()}
      title={t("storage.wipe.title", { dev: disk?.dev ?? "" })}
      confirmLabel={t("storage.wipe.submit")}
      danger
      requireName={blocker ? undefined : confirm}
      blocked={blocker !== null}
      onConfirm={wipe}
    >
      {disk && (
        <>
          <p className="text-[13px] text-muted">
            {[disk.model?.trim(), formatBytes(disk.size_bytes)].filter(Boolean).join(" · ")} · <code className="text-xs break-all">{disk.id}</code>
          </p>
          <div>
            <Heading className="mb-1.5 text-xs font-medium text-muted">{t("storage.wipe.onDisk")}</Heading>
            <DiskContents disk={disk} />
          </div>
          {blocker ? (
            <Banner status="crit" title={t("storage.wipe.refused")}>
              {t(`storage.wipe.blocker.${blocker}`, { ids: (disk.guests ?? []).join(", ") })}
            </Banner>
          ) : (
            <>
              <Banner status="crit" title={t("storage.wipe.warn")}>
                {t("storage.wipe.warnBody")}
              </Banner>
              <p className="text-[13px]">{disk.serial?.trim() ? t("storage.wipe.typeSerial") : t("storage.wipe.typeId")}</p>
            </>
          )}
        </>
      )}
    </ConfirmDialog>
  );
}

/** The button that opens the wipe dialog, for a disk that is not free; it says why when it cannot be wiped. */
export function WipeButton({ disk, onWipe }: { disk: FreeDisk; onWipe: (d: FreeDisk) => void }) {
  const { t } = useTranslation();
  if (disk.free || disk.wipe_blocker === undefined) return null;
  return (
    <Button variant="link" size="sm" className="text-xs" onClick={() => onWipe(disk)} aria-label={t(disk.wipe_blocker ? "storage.wipe.whyNot" : "storage.wipe.open", { dev: disk.dev })}>
      <Eraser aria-hidden />
      {t(disk.wipe_blocker ? "storage.wipe.whyNotShort" : "storage.wipe.openShort")}
    </Button>
  );
}
