// SPDX-License-Identifier: AGPL-3.0-only

// Disks: every physical disk as a drive bay, with its health and whether ZFS may take it. Proxmox knows the
// health (SMART); the agent knows whether a disk is free. The two lists are joined on the device path only: a
// disk has several names under /dev/disk/by-id, and the path is the one both sides agree on.
import { HardDrive, X } from "lucide-react";
import { useEffect, useRef, useState } from "react";
import { useTranslation } from "react-i18next";

import { useDisks, useFreeDisks, useSmart, type Disk, type FreeDisk } from "@/api/client";
import { formatBytes } from "@/lib/format";
import { diskStatus, temperatureStatus } from "@/lib/health";
import { useIsAdmin } from "@/shell/centres";
import { IconButton } from "@/ui/button";
import { Badge, EmptyState, StatusBadge, StatusDot } from "@/ui/feedback";
import { Card, DetailList, Table, Td, Th, Tr } from "@/ui/layout";
import { Loaded } from "@/ui/loaded";
import { DiskBay } from "@/ui/vdev";
import { AppSection } from "@/ui/app";
import { Heading } from "@/ui/heading";

import { DiskContents, WipeButton, WipeDialog } from "./wipe";

interface Row {
  devpath: string;
  disk?: Disk;
  zfs?: FreeDisk;
}

/** Proxmox's list, plus any disk only the agent sees. */
function join(disks: Disk[], free: FreeDisk[] | undefined): Row[] {
  const rows: Row[] = disks.map((d) => ({ devpath: d.devpath, disk: d, zfs: free?.find((f) => f.dev === d.devpath) }));
  for (const f of free ?? []) if (!disks.some((d) => d.devpath === f.dev)) rows.push({ devpath: f.dev, zfs: f });
  return rows.sort((a, b) => a.devpath.localeCompare(b.devpath, undefined, { numeric: true }));
}

function useLabels() {
  const { t } = useTranslation();
  return {
    model: (r: Row) => r.disk?.model.trim() || r.zfs?.model?.trim() || t("storage.disk.unknownModel"),
    health: (r: Row) => t(`storage.disk.health.${diskStatus({ health: r.disk?.health ?? "UNKNOWN" })}`),
    use: (r: Row) => (r.zfs ? (r.zfs.free ? t("storage.disk.free") : t(`storage.disk.reason.${r.zfs.reason ?? "in_use"}`)) : null),
    type: (r: Row) => (r.disk ? t(`storage.disk.type.${r.disk.type}`, { defaultValue: r.disk.type }) : null),
  };
}

function DiskCard({ row, selected, onSelect }: { row: Row; selected: boolean; onSelect: () => void }) {
  const { t } = useTranslation();
  const l = useLabels();
  const d = row.disk;
  const status = diskStatus({ health: d?.health ?? "UNKNOWN" });
  const size = d?.size ?? row.zfs?.size_bytes;
  return (
    <DiskBay status={status} statusLabel={l.health(row)} name={l.model(row)} onClick={onSelect} selected={selected} className="w-full">
      <span className="flex flex-wrap items-baseline gap-x-2 text-xs text-muted">
        <code>{row.devpath}</code>
        {size != null && <span className="tabular">{formatBytes(size)}</span>}
        {l.type(row) && <span>{l.type(row)}</span>}
      </span>
      <code className="truncate text-[11px] text-muted">{d?.serial || row.zfs?.serial || "—"}</code>
      <span className="mt-1.5 flex flex-wrap items-center gap-x-3 gap-y-1.5">
        <StatusBadge status={status}>{l.health(row)}</StatusBadge>
        {d?.temperature_c != null && (
          <span className="tabular inline-flex items-center gap-1.5 text-xs text-fg">
            <StatusDot status={temperatureStatus(d)} />
            {d.temperature_c} °C
          </span>
        )}
        {d?.wearout != null && <span className="tabular text-xs text-muted">{t("storage.disk.life", { percent: d.wearout })}</span>}
      </span>
      <span className="mt-1.5 flex flex-wrap items-center gap-1.5 text-xs text-muted">
        {row.zfs?.free ? <Badge tone="accent">{t("storage.disk.free")}</Badge> : l.use(row)}
        {row.zfs && !row.zfs.free && row.zfs.wipe_blocker === null && <Badge>{t("storage.wipe.canWipe")}</Badge>}
        {d?.used && <Badge>{d.used}</Badge>}
      </span>
    </DiskBay>
  );
}

function Details({ row, onClose, onWipe }: { row: Row; onClose: () => void; onWipe: (d: FreeDisk) => void }) {
  const { t } = useTranslation();
  const admin = useIsAdmin();
  const l = useLabels();
  // SMART comes from Proxmox: a disk only the agent sees has no report to ask for.
  const smart = useSmart(row.disk ? row.devpath : null);
  const ref = useRef<HTMLDivElement>(null);
  const d = row.disk;
  // In a narrow window the details sit above the list: bring them into view when a disk is chosen.
  // Braces: scrollIntoView returns a promise in new browsers, and React would take it for a cleanup function.
  useEffect(() => {
    ref.current?.scrollIntoView({ block: "nearest" });
  }, [row.devpath]);
  const size = d?.size ?? row.zfs?.size_bytes;
  return (
    <div ref={ref}>
    <Card
      title={l.model(row)}
      aria-label={t("storage.disk.details", { name: row.devpath })}
      aside={
        <IconButton label={t("storage.disk.closeDetails")} size="icon-sm" onClick={onClose}>
          <X />
        </IconButton>
      }
    >
      <div className="flex flex-col gap-4">
        <DetailList
          items={[
            { label: t("storage.disk.device"), value: row.devpath, mono: true },
            ...(row.zfs ? [{ label: t("storage.disk.stableId"), value: <span title={row.zfs.id}>{row.zfs.id}</span>, mono: true }] : []),
            { label: t("storage.disk.serial"), value: d?.serial || row.zfs?.serial || "—", mono: true },
            ...(size != null ? [{ label: t("storage.disk.size"), value: formatBytes(size) }] : []),
            ...(d ? [{ label: t("storage.disk.kind"), value: [l.type(row), d.rpm ? t("storage.disk.rpm", { rpm: d.rpm }) : null].filter(Boolean).join(" · ") }] : []),
            { label: t("storage.disk.healthLabel"), value: l.health(row) },
            ...(d?.temperature_c != null ? [{ label: t("storage.disk.temperature"), value: `${d.temperature_c} °C` }] : []),
            ...(d?.wearout != null ? [{ label: t("storage.disk.lifeLabel"), value: `${d.wearout}%` }] : []),
            ...(l.use(row) || d?.used ? [{ label: t("storage.disk.use"), value: [l.use(row), d?.used].filter(Boolean).join(" · ") }] : []),
          ]}
        />
        {row.zfs && !row.zfs.free && row.zfs.contents && (
          <div>
            <Heading className="mb-1.5 flex items-center justify-between gap-2 text-xs font-medium text-muted">
              {t("storage.wipe.onDisk")}
              {admin && <WipeButton disk={row.zfs} onWipe={onWipe} />}
            </Heading>
            <DiskContents disk={row.zfs} />
          </div>
        )}
        <div>
          <Heading className="mb-1 text-xs font-medium text-muted">{t("storage.disk.smart")}</Heading>
          <p className="mb-2 text-xs text-subtle">{t("storage.disk.smartWhat")}</p>
          {!row.disk ? (
            <p className="text-[13px] text-muted">{t("storage.disk.smartNone")}</p>
          ) : (
          <Loaded query={smart}>
            {(s) =>
              s.type === "ata" && s.attributes?.length ? (
                <div className="-mx-4 [&_td]:px-2 [&_td:first-child]:pl-4 [&_td:last-child]:pr-4 [&_th]:px-2 [&_th:first-child]:pl-4 [&_th:last-child]:pr-4">
                  <Table>
                    <thead>
                      <tr>
                        <Th>{t("storage.disk.attr")}</Th>
                        <Th numeric>{t("storage.disk.attrValue")}</Th>
                        <Th numeric>{t("storage.disk.attrWorst")}</Th>
                        <Th numeric>{t("storage.disk.attrThreshold")}</Th>
                        <Th numeric>{t("storage.disk.attrRaw")}</Th>
                      </tr>
                    </thead>
                    <tbody>
                      {s.attributes.map((a, i) => (
                        <Tr key={a.id ?? i}>
                          <Td className={a.fail && a.fail !== "-" ? "h-8 font-medium text-crit-text" : "h-8"}>{a.name?.replace(/_/g, " ")}</Td>
                          <Td numeric className="h-8">{a.value ?? "—"}</Td>
                          <Td numeric className="h-8">{a.worst ?? "—"}</Td>
                          <Td numeric className="h-8">{a.threshold ?? "—"}</Td>
                          <Td numeric mono className="h-8">{a.raw ?? "—"}</Td>
                        </Tr>
                      ))}
                    </tbody>
                  </Table>
                </div>
              ) : (
                <pre className="max-h-72 overflow-auto rounded-lg bg-sunken p-3 text-xs leading-5 whitespace-pre-wrap text-fg">{s.text?.trim() || t("storage.disk.smartNone")}</pre>
              )
            }
          </Loaded>
          )}
        </div>
      </div>
    </Card>
    </div>
  );
}

export function Disks() {
  const { t } = useTranslation();
  const disks = useDisks();
  const free = useFreeDisks().data;
  const [selected, setSelected] = useState<string | null>(null);
  const [wiping, setWiping] = useState<FreeDisk | null>(null);

  return (
    <AppSection title={t("storage.disk.title")} description={t("storage.disk.lead")}>
      <Loaded query={disks}>
        {(list) => {
          const rows = join(list, free);
          const current = rows.find((r) => r.devpath === selected);
          if (rows.length === 0)
            return (
              <Card flush>
                <EmptyState icon={HardDrive} title={t("storage.disk.none")} action={<span className="text-xs text-subtle">{t("storage.disk.noneBody")}</span>} />
              </Card>
            );
          return (
            <div className="flex flex-col gap-4 @3xl:flex-row @3xl:items-start">
              {current && (
                <div className="@3xl:order-2 @3xl:w-[23rem] @3xl:shrink-0">
                  <Details row={current} onClose={() => setSelected(null)} onWipe={setWiping} />
                </div>
              )}
              <ul className="grid min-w-0 flex-1 grid-cols-[repeat(auto-fill,minmax(min(100%,15rem),1fr))] gap-3" aria-label={t("storage.disk.title")}>
                {rows.map((r) => (
                  <li key={r.devpath} className="flex">
                    <DiskCard row={r} selected={r.devpath === selected} onSelect={() => setSelected(r.devpath === selected ? null : r.devpath)} />
                  </li>
                ))}
              </ul>
            </div>
          );
        }}
      </Loaded>
      <WipeDialog disk={wiping} onClose={() => setWiping(null)} />
    </AppSection>
  );
}
