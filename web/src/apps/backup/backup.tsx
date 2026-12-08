// SPDX-License-Identifier: AGPL-3.0-only

// The Backup app: full backups of iPhones and iPads plugged into the server over USB (idevicebackup2 on the host,
//). One card per device with its state and actions, the guided pairing, where it backs up and
// what is kept, backups as jobs with their progress, the version history and the guided restore.
import {
  FileText,
  History,
  Lock,
  LockOpen,
  MoreHorizontal,
  Play,
  RefreshCw,
  RotateCcw,
  Settings2,
  ShieldCheck,
  Smartphone,
  Square,
  Tablet,
  Trash2,
  Usb,
} from "lucide-react";
import { useEffect, useState } from "react";
import { useTranslation } from "react-i18next";

import { queryClient, useJob, useSystemInfo } from "@/api/client";
import { formatBytes, formatNumber, relativeTime } from "@/lib/format";
import { JobDialog, useCan } from "@/shell/centres";
import { Button, IconButton } from "@/ui/button";
import { cn } from "@/ui/cn";
import { Badge, Banner, EmptyState, Progress, Skeleton, StatusBadge, type Status } from "@/ui/feedback";
import { Card, DetailList, Table, Td, Th, Tr } from "@/ui/layout";
import { Loaded } from "@/ui/loaded";
import { ConfirmDialog, Dialog, DialogContent, Menu, MenuContent, MenuItem, MenuSeparator, MenuTrigger, toast } from "@/ui/overlay";
import { AppSection } from "@/ui/app";

import { backupError, forget, lookAgain, startBackup, stop, useDevices, useVersions, versionDate, working, type Device } from "./api";
import { EncryptionDialog } from "./encryption";
import { PairDialog } from "./pairing";
import { RestoreWizard } from "./restore";
import { SettingsDialog } from "./settings";

type Open =
  | { kind: "pair"; device: Device }
  | { kind: "settings"; device: Device }
  | { kind: "encryption"; device: Device }
  | { kind: "restore"; device: Device; version?: string }
  | { kind: "forget"; device: Device }
  | null;

const DAY_MS = 86_400_000;

const stateStatus: Record<Device["last_state"], Status> = {
  "": "idle",
  starting: "info",
  running: "info",
  succeeded: "ok",
  failed: "crit",
  cancelled: "idle",
  interrupted: "warn",
};

/** Days since the last version, when that is more than the device's warning allows. */
function staleDays(d: Device, now: number): number | null {
  if (d.stale_days === 0 || !d.pool) return null;
  if (d.last_success_at === 0) return null;
  const days = Math.floor((now - d.last_success_at) / DAY_MS);
  return days >= d.stale_days ? days : null;
}

const isTablet = (d: Device) => d.model.toLowerCase().startsWith("ipad");

function EncryptionBadge({ device }: { device: Device }) {
  const { t } = useTranslation();
  if (device.encryption === "on") return <StatusBadge status="ok">{t("backup.device.encrypted")}</StatusBadge>;
  if (device.encryption === "off") return <StatusBadge status="warn">{t("backup.device.notEncrypted")}</StatusBadge>;
  return <StatusBadge status="idle">{t("backup.device.encryptionUnknown")}</StatusBadge>;
}

/** The running backup or restore of a device: its job's progress, the way to its log and Stop. */
function Running({ device, canWrite, onLog }: { device: Device; canWrite: boolean; onLog: () => void }) {
  const { t } = useTranslation();
  const job = useJob(device.last_job || null).data?.job;
  const [stopping, setStopping] = useState(false);
  const jobEnded = !!job && job.state !== "queued" && job.state !== "running";
  // The job ends on the socket before the device row says so: read the devices again at once.
  useEffect(() => {
    if (jobEnded) void queryClient.invalidateQueries({ queryKey: ["backup"] });
  }, [jobEnded]);
  const label = t(device.last_kind === "restore" ? "backup.device.restoring" : "backup.device.backingUp");
  return (
    <div className="flex flex-col gap-2 rounded-lg bg-info-soft p-3">
      <div className="flex items-center justify-between gap-3">
        <span className="text-[13px] font-medium text-info-text">{label}</span>
        <span className="tabular text-xs text-muted">{job?.state === "running" ? `${job.progress}%` : t("jobs.state.queued")}</span>
      </div>
      <Progress value={job?.state === "running" ? job.progress : undefined} label={label} />
      <div className="flex flex-wrap justify-end gap-2">
        <Button size="sm" variant="ghost" onClick={onLog} disabled={!device.last_job}>
          <FileText />
          {t("backup.log")}
        </Button>
        {canWrite && (
          <Button
            size="sm"
            variant="danger-outline"
            loading={stopping}
            onClick={async () => {
              setStopping(true);
              try {
                await stop(device.udid);
              } catch (e) {
                toast({ tone: "crit", title: backupError(e) });
              } finally {
                setStopping(false);
              }
            }}
          >
            <Square />
            {t("backup.stop")}
          </Button>
        )}
      </div>
    </div>
  );
}

/** How the last backup or restore ended when it did not succeed: the error line and what to do. */
function LastProblem({ device, onLog, onRestore }: { device: Device; onLog: () => void; onRestore: () => void }) {
  const { t } = useTranslation();
  const restore = device.last_kind === "restore";
  const logButton = device.last_job ? (
    <Button size="sm" variant="ghost" onClick={onLog}>
      <FileText />
      {t("backup.log")}
    </Button>
  ) : undefined;
  if (device.last_state === "failed") {
    if (restore && device.last_reason) {
      return (
        <Banner
          status="crit"
          title={t(`backup.reason.${device.last_reason}`)}
          action={
            <Button size="sm" onClick={onRestore}>
              {t("backup.restore.again")}
            </Button>
          }
        >
          {t(`backup.reason.${device.last_reason}Do`)}
        </Banner>
      );
    }
    return (
      <Banner status="crit" title={t(restore ? "backup.device.restoreFailed" : "backup.device.backupFailed")} action={logButton}>
        {device.last_error && <span className="font-mono text-xs break-all" data-error-line>{device.last_error}</span>}
      </Banner>
    );
  }
  if (device.last_state === "cancelled" || device.last_state === "interrupted") {
    return (
      <Banner status="warn" title={t(`backup.device.${restore ? "restore" : "backup"}_${device.last_state}`)} action={logButton}>
        {restore ? t("backup.device.restoreIncomplete") : undefined}
      </Banner>
    );
  }
  return null;
}

interface CardProps {
  device: Device;
  selected: boolean;
  canWrite: boolean;
  onSelect: () => void;
  onOpen: (o: Open) => void;
  onLog: (job: string) => void;
}

function DeviceCard({ device: d, selected, canWrite, onSelect, onOpen, onLog }: CardProps) {
  const { t } = useTranslation();
  const [starting, setStarting] = useState(false);
  const name = d.name || t("backup.device.unnamed");
  const Icon = isTablet(d) ? Tablet : Smartphone;
  const busy = working(d);
  const stale = staleDays(d, Date.now());
  const ready = d.connected && d.paired && d.pool !== "";

  const backup = async (full: boolean) => {
    setStarting(true);
    try {
      await startBackup(d.udid, full);
      toast({ tone: "info", title: t(full ? "backup.started.full" : "backup.started.now"), description: name });
    } catch (e) {
      toast({ tone: "crit", title: backupError(e) });
    } finally {
      setStarting(false);
    }
  };

  let primary = null;
  if (canWrite && !busy) {
    if (d.connected && !d.paired)
      primary = (
        <Button variant="primary" onClick={() => onOpen({ kind: "pair", device: d })}>
          <ShieldCheck />
          {t("backup.pair.button")}
        </Button>
      );
    else if (d.pool === "")
      primary = (
        <Button variant="primary" onClick={() => onOpen({ kind: "settings", device: d })}>
          <Settings2 />
          {t("backup.settings.choose")}
        </Button>
      );
    else
      primary = (
        <Button variant="primary" loading={starting} disabled={!ready} onClick={() => void backup(false)}>
          <Play />
          {t("backup.now")}
        </Button>
      );
  }

  return (
    <Card
      data-device={d.udid}
      className={cn("transition-shadow duration-150", selected && "ring-2 ring-accent")}
      title={
        <span className="flex items-center gap-2">
          <Icon className="size-4 shrink-0 text-muted" aria-hidden />
          <span className="truncate">{name}</span>
        </span>
      }
      aside={
        <Menu>
          <MenuTrigger asChild>
            <IconButton label={t("backup.device.actions", { name })} size="icon-sm">
              <MoreHorizontal />
            </IconButton>
          </MenuTrigger>
          <MenuContent>
            <MenuItem icon={History} onSelect={onSelect}>
              {t("backup.versions.show")}
            </MenuItem>
            <MenuItem icon={FileText} disabled={!d.last_job} onSelect={() => onLog(d.last_job)}>
              {t("backup.log")}
            </MenuItem>
            {canWrite && (
              <>
                <MenuSeparator />
                <MenuItem icon={RefreshCw} disabled={!ready || busy} onSelect={() => void backup(true)}>
                  {t("backup.full")}
                </MenuItem>
                <MenuItem icon={RotateCcw} disabled={!d.dataset || busy} onSelect={() => onOpen({ kind: "restore", device: d })}>
                  {t("backup.restore.menu")}
                </MenuItem>
                <MenuItem icon={d.encryption === "on" ? LockOpen : Lock} disabled={!d.connected || !d.paired || busy} onSelect={() => onOpen({ kind: "encryption", device: d })}>
                  {t("backup.encryption.menu")}
                </MenuItem>
                <MenuItem icon={Settings2} onSelect={() => onOpen({ kind: "settings", device: d })}>
                  {t("backup.settings.menu")}
                </MenuItem>
                <MenuSeparator />
                <MenuItem icon={Trash2} danger disabled={busy} onSelect={() => onOpen({ kind: "forget", device: d })}>
                  {t("backup.forget.menu")}
                </MenuItem>
              </>
            )}
          </MenuContent>
        </Menu>
      }
    >
      <div className="flex flex-col gap-3">
        <p className="-mt-1 truncate text-xs text-muted">
          {[d.model, d.ios_version && t("backup.device.ios", { version: d.ios_version })].filter(Boolean).join(" · ")}
        </p>
        <div className="flex flex-wrap gap-1.5">
          <StatusBadge status={d.connected ? "ok" : "idle"}>{t(d.connected ? "backup.device.connected" : "backup.device.disconnected")}</StatusBadge>
          {d.connected && <StatusBadge status={d.paired ? "ok" : "warn"}>{t(d.paired ? "backup.device.paired" : "backup.device.notPaired")}</StatusBadge>}
          <EncryptionBadge device={d} />
          {stale !== null && <StatusBadge status="warn">{t("backup.device.stale", { count: stale })}</StatusBadge>}
        </div>
        <DetailList
          items={[
            {
              label: t("backup.device.last"),
              value:
                d.last_success_at > 0 ? (
                  <span title={new Date(d.last_success_at).toLocaleString()}>{relativeTime(d.last_success_at)}</span>
                ) : (
                  t("backup.device.never")
                ),
            },
            {
              label: t("backup.device.lastState"),
              value: d.last_state ? (
                <StatusBadge status={stateStatus[d.last_state]} live={busy}>
                  {t(`backup.state.${d.last_kind || "backup"}.${d.last_state}`)}
                </StatusBadge>
              ) : (
                "—"
              ),
            },
            { label: t("backup.device.versions"), value: d.versions === null ? "—" : formatNumber(d.versions) },
            { label: t("backup.device.size"), value: d.size_bytes === null ? "—" : formatBytes(d.size_bytes) },
            { label: t("backup.device.pool"), value: d.pool || t("backup.device.noPool"), mono: !!d.pool },
          ]}
        />
        {busy ? (
          <Running device={d} canWrite={canWrite} onLog={() => onLog(d.last_job)} />
        ) : (
          <LastProblem device={d} onLog={() => onLog(d.last_job)} onRestore={() => onOpen({ kind: "restore", device: d })} />
        )}
        {!d.connected && !busy && <p className="text-[13px] text-muted">{t("backup.device.plugIn")}</p>}
        {d.connected && !d.paired && !busy && <p className="text-[13px] text-muted">{t("backup.device.pairFirst")}</p>}
        <div className="flex flex-wrap items-center justify-end gap-2">
          <Button variant={selected ? "secondary" : "ghost"} onClick={onSelect} aria-pressed={selected}>
            <History />
            {t("backup.versions.show")}
          </Button>
          {primary}
        </div>
      </div>
    </Card>
  );
}

/** The versions of the selected device, newest first, with their sizes and the way to restore each. */
function Versions({ device, canWrite, onRestore }: { device: Device; canWrite: boolean; onRestore: (version: string) => void }) {
  const { t } = useTranslation();
  const versions = useVersions(device.udid);
  const name = device.name || t("backup.device.unnamed");
  return (
    <Card
      title={t("backup.versions.title", { name })}
      aside={versions.data?.size_bytes != null && <span className="tabular text-xs text-muted">{t("backup.versions.total", { size: formatBytes(versions.data.size_bytes) })}</span>}
      flush
      data-versions={device.udid}
    >
      <Loaded query={versions}>
        {(v) =>
          v.versions.length === 0 ? (
            <p className="px-4 pb-4 text-[13px] text-muted">{t("backup.versions.none")}</p>
          ) : (
            <Table>
              <thead>
                <tr>
                  <Th>{t("backup.versions.when")}</Th>
                  <Th numeric>{t("backup.versions.size")}</Th>
                  <Th numeric>{t("backup.versions.frees")}</Th>
                  <Th>
                    <span className="sr-only">{t("common.actions")}</span>
                  </Th>
                </tr>
              </thead>
              <tbody>
                {[...v.versions].reverse().map((x, i) => (
                  <Tr key={x.snapshot} data-version={x.snapshot}>
                    <Td>
                      <span className="text-fg">{versionDate(x).toLocaleString()}</span>
                      {i === 0 && (
                        <StatusBadge status="ok" className="ml-2">
                          {t("backup.versions.newest")}
                        </StatusBadge>
                      )}
                      <span className="block font-mono text-xs text-subtle">{x.snapshot}</span>
                    </Td>
                    <Td numeric>{formatBytes(x.referenced_bytes)}</Td>
                    <Td numeric>{formatBytes(x.used_bytes)}</Td>
                    <Td className="text-right">
                      {canWrite && (
                        <Button size="sm" disabled={working(device)} onClick={() => onRestore(x.snapshot)} aria-label={t("backup.versions.restoreThis", { when: versionDate(x).toLocaleString() })}>
                          <RotateCcw />
                          {t("backup.versions.restore")}
                        </Button>
                      )}
                    </Td>
                  </Tr>
                ))}
              </tbody>
            </Table>
          )
        }
      </Loaded>
    </Card>
  );
}

function SettingsGate({ device, onClose }: { device: Device; onClose: () => void }) {
  const { t } = useTranslation();
  const info = useSystemInfo();
  if (!info.data)
    return (
      <DialogContent title={t("backup.settings.title", { name: device.name || t("backup.device.unnamed") })}>
        <Skeleton className="h-40" />
      </DialogContent>
    );
  return <SettingsDialog device={device} onClose={onClose} />;
}

export default function Backup() {
  const { t } = useTranslation();
  const devices = useDevices();
  const canWrite = useCan("backup.write");
  const [selected, setSelected] = useState<string | null>(null);
  const [open, setOpen] = useState<Open>(null);
  const [log, setLog] = useState<string | null>(null);
  const [looking, setLooking] = useState(false);

  const list = devices.data?.devices ?? [];
  const current = list.find((d) => d.udid === selected) ?? list.find((d) => d.dataset) ?? list[0];

  const look = async () => {
    setLooking(true);
    try {
      await lookAgain();
    } catch (e) {
      toast({ tone: "crit", title: backupError(e) });
    } finally {
      setLooking(false);
    }
  };

  const close = () => setOpen(null);
  const lookButton = (
    <Button loading={looking} onClick={() => void look()}>
      <Usb />
      {t("backup.lookAgain")}
    </Button>
  );

  return (
    <div className="@container h-full overflow-auto">
      <AppSection
        title={
          <span className="flex flex-wrap items-center gap-2">
            {t("backup.title")}
            <Badge>{t("backup.experimental")}</Badge>
          </span>
        }
        description={t("backup.lead")}
        action={lookButton}
      >
        <Banner status="info" title={t("backup.experimentalTitle")}>
          {t("backup.experimentalBody")}
        </Banner>
        <Loaded query={devices}>
          {(data) => (
            <div className="flex flex-col gap-4">
              {data.list_error && (
                <Banner status="warn" title={t("backup.listError")}>
                  <span className="font-mono text-xs break-all">{data.list_error}</span>
                </Banner>
              )}
              {data.devices.length === 0 ? (
                <Card>
                  <EmptyState icon={Smartphone} title={t("backup.empty")} action={lookButton}>
                    {t("backup.emptyBody")}
                  </EmptyState>
                </Card>
              ) : (
                <>
                  <div className="grid gap-4 @3xl:grid-cols-2">
                    {data.devices.map((d) => (
                      <DeviceCard
                        key={d.udid}
                        device={d}
                        selected={current?.udid === d.udid}
                        canWrite={canWrite}
                        onSelect={() => setSelected(d.udid)}
                        onOpen={setOpen}
                        onLog={setLog}
                      />
                    ))}
                  </div>
                  {current && <Versions device={current} canWrite={canWrite} onRestore={(version) => setOpen({ kind: "restore", device: current, version })} />}
                </>
              )}
              <p className="text-xs text-subtle">{data.tools_version ? t("backup.tools", { version: data.tools_version }) : t("backup.toolsUnknown")}</p>
            </div>
          )}
        </Loaded>
      </AppSection>

      <Dialog open={open !== null && open.kind !== "forget"} onOpenChange={(o) => !o && close()}>
        {open?.kind === "pair" && <PairDialog device={open.device} onClose={close} />}
        {open?.kind === "settings" && <SettingsGate device={open.device} onClose={close} />}
        {open?.kind === "encryption" && (
          <EncryptionDialog
            device={open.device}
            onDone={(on) => {
              if (on !== undefined) toast({ tone: "ok", title: t(on ? "backup.encryption.isOn" : "backup.encryption.isOff") });
              close();
            }}
          />
        )}
        {open?.kind === "restore" && <RestoreWizard device={open.device} version={open.version} onClose={close} />}
      </Dialog>
      <ConfirmDialog
        open={open?.kind === "forget"}
        onOpenChange={(o) => !o && close()}
        title={t("backup.forget.title", { name: open?.device.name || t("backup.device.unnamed") })}
        confirmLabel={t("backup.forget.confirm")}
        danger
        onConfirm={async () => {
          if (open?.kind !== "forget") return;
          try {
            await forget(open.device.udid);
            if (selected === open.device.udid) setSelected(null);
          } catch (e) {
            toast({ tone: "crit", title: backupError(e) });
            throw e;
          }
        }}
      >
        <p>{t("backup.forget.body")}</p>
        {open?.device.dataset && <p className="font-mono text-xs text-muted">{open.device.dataset}</p>}
      </ConfirmDialog>
      <JobDialog id={log} onClose={() => setLog(null)} />
    </div>
  );
}
