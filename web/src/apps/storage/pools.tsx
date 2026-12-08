// SPDX-License-Identifier: AGPL-3.0-only

// Pools: the state of each pool in one glance (ring, badge, one sentence), its layout as a diagram, and the
// scrub. Nothing here shows a ZFS word without a plain one beside it.
import { CopyPlus, Database, MoreHorizontal, Plus, Replace, ScanSearch, Square } from "lucide-react";
import { useState } from "react";
import { useTranslation } from "react-i18next";

import { isResilver, isScanning, usePools, write, type Pool, type Vdev } from "@/api/client";
import { formatBytes, formatNumber, relativeTime } from "@/lib/format";
import { poolStatus } from "@/lib/health";
import { reportError, useIsAdmin } from "@/shell/centres";
import { useIntent } from "@/shell/registry";
import { Button, IconButton } from "@/ui/button";
import { Banner, EmptyState, Progress, StatusBadge, type Status } from "@/ui/feedback";
import { Card } from "@/ui/layout";
import { Loaded } from "@/ui/loaded";
import { Menu, MenuContent, MenuItem, MenuLabel, MenuTrigger, toast } from "@/ui/overlay";
import { DiskBay, VdevGroup } from "@/ui/vdev";
import { CapacityRing } from "@/ui/viz";
import { AppSection } from "@/ui/app";
import { Heading } from "@/ui/heading";

import { PoolWizard, resilverTargets, type WizardTarget } from "./pool-wizard";

const vdevStatus = (v: Vdev): Status =>
  v.state === "ONLINE" ? (v.read_errors + v.write_errors + v.checksum_errors > 0 ? "warn" : "ok") : v.state === "DEGRADED" ? "warn" : v.state === "OFFLINE" ? "idle" : "crit";

const scanPercent = (p: Pool) => (p.scan?.to_examine_bytes ? Math.min(100, (100 * p.scan.examined_bytes) / p.scan.to_examine_bytes) : undefined);

/** The one sentence under the name of the pool. */
function useSentence(pool: Pool): string {
  const { t } = useTranslation();
  if (isScanning(pool) && isResilver(pool)) return t("storage.pool.say.resilver");
  if (pool.state === "ONLINE") {
    if (pool.error_count > 0) return t("storage.pool.say.errors", { count: pool.error_count });
    return t(pool.redundant ? "storage.pool.say.ok" : "storage.pool.say.single");
  }
  return t(pool.state === "DEGRADED" ? "storage.pool.say.degraded" : "storage.pool.say.down");
}

function Layout({ pool, onWizard }: { pool: Pool; onWizard: (t: WizardTarget) => void }) {
  const { t } = useTranslation();
  const admin = useIsAdmin();
  const rebuilding = isScanning(pool) && isResilver(pool);
  const state = (s: string) => t(`dashboard.poolState.${s}`, { defaultValue: s });

  const leaf = (v: Vdev, parent: Vdev | null) => {
    const busy = rebuilding && (parent?.type === "replacing" || resilverTargets.get(pool.name) === v.name);
    const errors = v.read_errors + v.write_errors + v.checksum_errors;
    const label = busy ? t("storage.vdev.rebuilding") : state(v.state);
    const canAttach = v.class === "normal" && (parent === null || parent.type === "mirror");
    return (
      <DiskBay
        key={v.name}
        status={busy ? "info" : vdevStatus(v)}
        statusLabel={label}
        progress={busy ? scanPercent(pool) : undefined}
        name={
          <code className="text-xs" title={v.path ?? v.name}>
            {v.name}
          </code>
        }
        action={
          admin &&
          !rebuilding && (
            <Menu>
              <MenuTrigger asChild>
                <IconButton label={t("storage.vdev.actions", { name: v.name })} size="icon-sm">
                  <MoreHorizontal />
                </IconButton>
              </MenuTrigger>
              <MenuContent>
                <MenuLabel className="max-w-64 truncate font-mono">{v.name}</MenuLabel>
                <MenuItem icon={Replace} onSelect={() => onWizard({ mode: "replace", pool: pool.name, device: v.name })}>
                  {t("storage.vdev.replace")}
                </MenuItem>
                {canAttach && (
                  <MenuItem icon={CopyPlus} onSelect={() => onWizard({ mode: "attach", pool: pool.name, device: v.name })}>
                    {t("storage.vdev.attach")}
                  </MenuItem>
                )}
              </MenuContent>
            </Menu>
          )
        }
      >
        <span className="flex flex-wrap items-baseline gap-x-2 text-xs">
          <span className="text-muted" title={t("storage.zfsState", { state: v.state })}>
            {label}
          </span>
          {errors > 0 ? (
            <span className="tabular font-medium text-crit-text" title={t("storage.vdev.errorsTitle")}>
              {t("storage.vdev.errors", { read: v.read_errors, write: v.write_errors, checksum: v.checksum_errors })}
            </span>
          ) : (
            <span className="text-subtle">· {t("storage.vdev.noErrors")}</span>
          )}
        </span>
      </DiskBay>
    );
  };

  const node = (v: Vdev, parent: Vdev | null) => {
    if (v.children.length === 0 && parent) return leaf(v, parent);
    // "raidz2-0" tells the parity; the type alone says only "raidz".
    const kind = v.children.length === 0 ? "disk" : (/^raidz[123]/.exec(v.name)?.[0] ?? v.type);
    const survives = kind === "mirror" ? v.children.length - 1 : kind.startsWith("raidz") ? Number(kind.at(-1)) : 0;
    const special = v.class !== "normal" ? t(`storage.vdevClass.${v.class}`, { defaultValue: v.class }) : null;
    const busy = rebuilding && v.type === "replacing";
    return (
      <VdevGroup
        key={v.name}
        label={special ?? t(`storage.vdev.${kind}`, { defaultValue: v.type })}
        caption={v.children.length ? v.name : undefined}
        note={v.type === "replacing" || special ? undefined : survives > 0 ? t("storage.wizard.survives", { count: survives }) : t("storage.vdev.noProtection")}
        status={busy ? "info" : vdevStatus(v)}
        statusLabel={busy ? t("storage.vdev.rebuilding") : state(v.state)}
      >
        {v.children.length === 0 ? leaf(v, null) : v.children.map((c) => node(c, v))}
      </VdevGroup>
    );
  };

  return <div className="grid gap-2">{pool.vdevs.map((v) => node(v, null))}</div>;
}

function Scan({ pool }: { pool: Pool }) {
  const { t } = useTranslation();
  const admin = useIsAdmin();
  const [busy, setBusy] = useState(false);
  const scan = pool.scan;
  const running = isScanning(pool);
  const resilver = isResilver(pool);

  const scrub = async (start: boolean) => {
    setBusy(true);
    try {
      await write(`/storage/pools/${pool.name}/scrub`, { method: start ? "POST" : "DELETE" }, ["pools"]);
      toast({ tone: "info", title: t(start ? "storage.scan.started" : "storage.scan.stopped", { pool: pool.name }) });
    } catch (e) {
      reportError(e);
    } finally {
      setBusy(false);
    }
  };

  let last = t("storage.scan.never");
  if (scan && !running) {
    const when = relativeTime((scan.end_time ?? scan.start_time ?? 0) * 1000);
    const fn = resilver ? "resilver" : "scrub";
    last = scan.state.toUpperCase() === "FINISHED" ? t(`storage.scan.${fn}Done`, { when, count: scan.errors }) : t(`storage.scan.${fn}Stopped`, { when });
  }
  const pct = scanPercent(pool);

  return (
    <div className="flex flex-wrap items-center gap-x-4 gap-y-2 border-t border-border px-4 py-3">
      <div className="min-w-0 flex-1 basis-56">
        {running && scan ? (
          <div className="flex flex-col gap-1.5">
            <div className="flex flex-wrap items-baseline justify-between gap-x-3 text-[13px]">
              <span className="font-medium text-info-text">{t(resilver ? "storage.scan.resilverRunning" : "storage.scan.scrubRunning")}</span>
              <span className="tabular text-xs text-muted">
                {pct !== undefined && `${formatNumber(pct)}% · `}
                {t("storage.scan.progress", { done: formatBytes(scan.examined_bytes), total: formatBytes(scan.to_examine_bytes) })}
              </span>
            </div>
            <Progress value={pct} label={t(resilver ? "storage.scan.resilverRunning" : "storage.scan.scrubRunning")} />
          </div>
        ) : (
          <>
            <p className="text-[13px] text-fg">{last}</p>
            <p className="text-xs text-subtle">{t("storage.scan.what")}</p>
          </>
        )}
      </div>
      {admin &&
        (running ? (
          !resilver && (
            <Button size="sm" loading={busy} onClick={() => void scrub(false)}>
              <Square />
              {t("storage.scan.stop")}
            </Button>
          )
        ) : (
          <Button size="sm" loading={busy} onClick={() => void scrub(true)}>
            <ScanSearch />
            {t("storage.scan.start")}
          </Button>
        ))}
    </div>
  );
}

function PoolCard({ pool, onWizard }: { pool: Pool; onWizard: (t: WizardTarget) => void }) {
  const { t } = useTranslation();
  const admin = useIsAdmin();
  const status = poolStatus(pool);
  const sentence = useSentence(pool);
  const fraction = pool.size_bytes ? pool.allocated_bytes / pool.size_bytes : 0;
  const rebuilding = isScanning(pool) && isResilver(pool);
  // The way out of "no redundancy" is one click only when the pool is exactly one disk.
  const only = pool.vdevs.filter((v) => v.class === "normal");
  const lone = only.length === 1 && only[0]!.children.length === 0 ? only[0]! : null;

  return (
    <Card flush aria-label={pool.name}>
      <div className="flex flex-wrap items-center gap-x-5 gap-y-3 p-4">
        <CapacityRing size={92} thickness={9} fraction={fraction} status={status === "ok" ? undefined : status} label={t("storage.pool.ring", { name: pool.name, percent: Math.round(fraction * 100) })} />
        <div className="flex min-w-0 flex-1 basis-64 flex-col gap-1">
          <div className="flex flex-wrap items-center gap-2">
            <Heading className="truncate font-mono text-[15px] font-semibold text-fg">{pool.name}</Heading>
            <StatusBadge status={status}>{t(`dashboard.poolState.${pool.state}`, { defaultValue: pool.state })}</StatusBadge>
            {rebuilding && (
              <StatusBadge status="info" live>
                {t("storage.vdev.rebuilding")}
              </StatusBadge>
            )}
          </div>
          <p className="text-[13px] text-fg">{sentence}</p>
          <p className="tabular text-xs text-muted">
            {t("storage.pool.usage", { used: formatBytes(pool.allocated_bytes), total: formatBytes(pool.size_bytes), free: formatBytes(pool.free_bytes) })}
          </p>
        </div>
        <dl className="tabular grid grid-cols-[auto_auto] gap-x-4 gap-y-0.5 text-xs">
          <dt className="text-subtle">{t("storage.pool.zfsState")}</dt>
          <dd className="text-right font-mono text-muted">{pool.state}</dd>
          <dt className="text-subtle">{t("storage.pool.errors")}</dt>
          <dd className={pool.error_count > 0 ? "text-right font-medium text-crit-text" : "text-right text-muted"}>{formatNumber(pool.error_count)}</dd>
          {pool.fragmentation_percent != null && (
            <>
              <dt className="text-subtle">{t("storage.pool.fragmentation")}</dt>
              <dd className="text-right text-muted">{pool.fragmentation_percent}%</dd>
            </>
          )}
        </dl>
      </div>

      {(!pool.redundant || (pool.status && status !== "ok")) && (
        <div className="flex flex-col gap-2 px-4 pb-4">
          {!pool.redundant && (
            <Banner
              status="warn"
              title={t("storage.pool.noRedundancy")}
              action={
                admin &&
                lone &&
                !rebuilding && (
                  <Button size="sm" onClick={() => onWizard({ mode: "attach", pool: pool.name, device: lone.name })}>
                    <CopyPlus />
                    {t("storage.pool.addMirror")}
                  </Button>
                )
              }
            >
              {t("storage.pool.noRedundancyBody")}
            </Banner>
          )}
          {pool.status && status !== "ok" && (
            <Banner status={status === "crit" ? "crit" : "warn"} title={t("storage.pool.zfsSays")}>
              <p className="font-mono text-xs leading-5">{pool.status}</p>
              {pool.action && <p className="mt-1 font-mono text-xs leading-5">{pool.action}</p>}
            </Banner>
          )}
        </div>
      )}

      <div className="border-t border-border p-4">
        <Heading sub className="mb-2 text-xs font-medium text-muted">{t("storage.pool.layout")}</Heading>
        <Layout pool={pool} onWizard={onWizard} />
      </div>
      <Scan pool={pool} />
    </Card>
  );
}

export function Pools() {
  const { t } = useTranslation();
  const admin = useIsAdmin();
  const pools = usePools();
  const [wizard, setWizard] = useState<WizardTarget | null>(null);
  useIntent("storage", ["create-pool"], () => setWizard({ mode: "create" }));
  const create = admin ? (
    <Button variant="primary" onClick={() => setWizard({ mode: "create" })}>
      <Plus />
      {t("storage.pool.create")}
    </Button>
  ) : null;

  return (
    <AppSection title={t("storage.pool.title")} description={t("storage.pool.lead")} action={create}>
      <Loaded query={pools}>
        {(list) =>
          list.length === 0 ? (
            <Card flush>
              <EmptyState icon={Database} title={t("storage.pool.none")} action={create ?? <span className="text-xs text-subtle">{t("storage.adminOnly")}</span>}>
                {t("storage.pool.noneBody")}
              </EmptyState>
            </Card>
          ) : (
            <div className="flex flex-col gap-4">
              {list.map((p) => (
                <PoolCard key={p.name} pool={p} onWizard={setWizard} />
              ))}
            </div>
          )
        }
      </Loaded>
      <PoolWizard target={wizard} onClose={() => setWizard(null)} />
    </AppSection>
  );
}
