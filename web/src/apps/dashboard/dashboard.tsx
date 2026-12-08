// SPDX-License-Identifier: AGPL-3.0-only

// The Dashboard app: the state of the NAS at a glance, live. Each widget is a card; the user can reorder and
// hide them, and the layout is kept in their preferences.
import { useQuery } from "@tanstack/react-query";
import { CheckCircle2, ChevronLeft, ChevronRight, CircleAlert, EyeOff, ListChecks, Play, Plus, Settings2 } from "lucide-react";
import { createContext, useContext, useState, type ComponentType, type ReactNode } from "react";
import { useTranslation } from "react-i18next";

import { api, isScanning, setPrefs, useDisks, useEvents, useJobs, usePoolHistory, usePools, usePrefs, useServices, useSession, useSmbSessions, useSystemInfo, type Pool } from "@/api/client";
import { useLive, useLiveMetrics } from "@/api/live";
import { diskStatus, poolStatus, temperatureStatus } from "@/lib/health";
import { bytesParts, clockTime, formatBytes, formatDuration, formatNumber, formatRate, relativeTime } from "@/lib/format";
import { EventRow, isActive, JobRow, startTestJob, useIsAdmin } from "@/shell/centres";
import { useApps, openApp } from "@/shell/registry";
import { Button, IconButton } from "@/ui/button";
import { cn } from "@/ui/cn";
import { Banner, EmptyState, Progress, Skeleton, StatusBadge, StatusDot, type Status } from "@/ui/feedback";
import { Select } from "@/ui/form";
import { Card, DetailList, Stat } from "@/ui/layout";
import { Loaded } from "@/ui/loaded";
import { CapacityRing, Meter, Sparkline, TrendChart } from "@/ui/viz";
import type { AppId } from "@/ui/app";

const rank: Record<Status, number> = { idle: 0, ok: 1, info: 2, warn: 3, crit: 4 };
const worst = (list: Status[]): Status => list.reduce((a, b) => (rank[b] > rank[a] ? b : a), "ok" as Status);

// ---- Widget frame ----

interface Editing {
  move: (id: string, by: -1 | 1) => void;
  hide: (id: string) => void;
}

const EditContext = createContext<Editing | null>(null);

function Widget({ id, wide, aside, children }: { id: string; wide?: boolean; aside?: ReactNode; children: ReactNode }) {
  const { t } = useTranslation();
  const edit = useContext(EditContext);
  const title = t(`dashboard.${id}`);
  return (
    <Card
      title={title}
      level={2}
      className={cn(wide && "@2xl:col-span-2", edit && "ring-2 ring-accent/40")}
      aside={
        edit ? (
          <>
            <IconButton label={t("dashboard.moveEarlier", { name: title })} size="icon-sm" onClick={() => edit.move(id, -1)}>
              <ChevronLeft />
            </IconButton>
            <IconButton label={t("dashboard.moveLater", { name: title })} size="icon-sm" onClick={() => edit.move(id, 1)}>
              <ChevronRight />
            </IconButton>
            <IconButton label={t("dashboard.hide", { name: title })} size="icon-sm" onClick={() => edit.hide(id)}>
              <EyeOff />
            </IconButton>
          </>
        ) : (
          aside
        )
      }
    >
      {children}
    </Card>
  );
}

/** For the widgets fed by the metrics stream: the newest sample, or why there is none. While one is shown the page asks for samples. */
function useSample() {
  const { samples, agent } = useLiveMetrics();
  return { samples, last: samples.at(-1), agent };
}

function NoSample({ agent }: { agent: boolean | null }) {
  const { t } = useTranslation();
  if (agent === false) return <p className="text-[13px] text-muted">{t("dashboard.noMetrics")}</p>;
  return (
    <div className="flex flex-col gap-2" role="status" aria-label={t("dashboard.waiting")}>
      <Skeleton className="h-8 w-2/5" />
      <Skeleton className="h-3 w-full" />
    </div>
  );
}

// ---- Widgets ----

function Health() {
  const { t } = useTranslation();
  const info = useSystemInfo();
  const pools = usePools();
  const disks = useDisks();
  const services = useServices();

  const link = (l?: { configured: boolean; reachable: boolean; error?: string }): { status: Status; detail: string } =>
    !l ? { status: "idle", detail: "…" } : !l.configured ? { status: "idle", detail: t("dashboard.notConfigured") } : l.reachable && !l.error ? { status: "ok", detail: t("dashboard.connected") } : { status: "crit", detail: t("dashboard.unreachable") };
  const running = services.data?.filter((s) => s.installed) ?? [];
  const rows: { label: string; status: Status; detail: string }[] = [
    { label: t("dashboard.agent"), ...link(info.data?.agent) },
    { label: t("dashboard.proxmox"), ...link(info.data?.proxmox) },
    {
      label: t("dashboard.pools"),
      status: pools.data ? worst(pools.data.map(poolStatus)) : pools.isError ? "idle" : "idle",
      detail: pools.data ? t("dashboard.poolCount", { count: pools.data.length }) : "…",
    },
    {
      label: t("dashboard.disks"),
      status: disks.data ? worst([...disks.data.map(diskStatus), ...disks.data.map(temperatureStatus).filter((s) => s !== "idle")]) : "idle",
      detail: disks.data ? t("dashboard.diskCount", { count: disks.data.length }) : "…",
    },
    {
      label: t("dashboard.services"),
      status: services.data ? worst(running.map((s) => (s.active_state === "failed" ? "crit" : s.active_state === "active" ? "ok" : "idle"))) : "idle",
      detail: services.data ? t("dashboard.serviceCount", { active: running.filter((s) => s.active_state === "active").length, count: running.length }) : "…",
    },
  ];
  const overall = worst(rows.map((r) => r.status).filter((s) => s !== "idle"));
  return (
    <Widget id="health" aside={<StatusBadge status={overall} />}>
      <p className="mb-3 text-[15px] font-semibold text-fg">{t(`dashboard.overall.${overall}`)}</p>
      <ul className="flex flex-col gap-2">
        {rows.map((r) => (
          <li key={r.label} className="flex items-center gap-2.5 text-[13px]">
            <StatusDot status={r.status} />
            <span className="text-fg">{r.label}</span>
            <span className="ml-auto truncate text-muted">{r.detail}</span>
          </li>
        ))}
      </ul>
    </Widget>
  );
}

function PoolCard({ pool }: { pool: Pool }) {
  const { t } = useTranslation();
  const history = usePoolHistory().data?.filter((s) => s.pool === pool.name) ?? [];
  const fraction = pool.size_bytes ? pool.allocated_bytes / pool.size_bytes : 0;
  const status = poolStatus(pool);
  const scan = pool.scan;

  // Days until full, from a straight line through the daily samples; shown only with a week of data.
  let forecast: number | null = null;
  const first = history[0];
  const latest = history.at(-1);
  if (first && latest && history.length >= 7) {
    const perDay = (latest.allocated_bytes - first.allocated_bytes) / (history.length - 1);
    if (perDay > 0) forecast = Math.round((pool.size_bytes - pool.allocated_bytes) / perDay);
  }

  return (
    <div className="flex flex-col gap-3">
      <div className="flex flex-wrap items-center gap-4">
        <CapacityRing fraction={fraction} status={status === "ok" ? undefined : status} label={`${pool.name}: ${Math.round(fraction * 100)}%`} />
        <div className="flex min-w-40 flex-1 flex-col gap-1">
          <div className="flex items-center gap-2">
            <code className="truncate text-sm font-medium text-fg">{pool.name}</code>
            <StatusBadge status={status}>{t(`dashboard.poolState.${pool.state}`, { defaultValue: pool.state })}</StatusBadge>
          </div>
          <p className="tabular text-[13px] text-muted">
            <span className="font-medium text-fg">{formatBytes(pool.allocated_bytes)}</span> {t("dashboard.usedOf", { total: formatBytes(pool.size_bytes) })}
          </p>
          <p className="tabular text-xs text-subtle">{t("dashboard.free", { free: formatBytes(pool.free_bytes) })}</p>
          {scan && isScanning(pool) ? (
            <div className="mt-1 flex flex-col gap-1">
              <span className="text-xs text-info-text">{t(`dashboard.scan.${scan.function.toUpperCase()}`, { defaultValue: scan.function })}</span>
              <Progress value={scan.to_examine_bytes ? (100 * scan.examined_bytes) / scan.to_examine_bytes : undefined} label={scan.function} />
            </div>
          ) : (
            <p className="text-xs text-subtle">
              {scan?.end_time ? t("dashboard.lastScrub", { when: relativeTime(scan.end_time * 1000), count: scan.errors }) : t("dashboard.neverScrubbed")}
            </p>
          )}
        </div>
        <div className="flex flex-col items-end gap-1">
          {history.length >= 2 ? (
            <Sparkline values={history.map((s) => s.allocated_bytes)} max={pool.size_bytes} label={t("dashboard.trend")} />
          ) : (
            <span className="max-w-32 text-right text-xs text-subtle">{t("dashboard.trendCollecting")}</span>
          )}
          {forecast !== null && forecast < 3650 && <span className="text-xs text-muted">{t("dashboard.fullIn", { count: forecast })}</span>}
        </div>
      </div>
      {pool.status && status !== "ok" && <Banner status={status === "crit" ? "crit" : "warn"} title={pool.status} />}
      {!pool.redundant && (
        <Banner status="warn" title={t("dashboard.noRedundancy")}>
          {t("dashboard.noRedundancyBody")}
        </Banner>
      )}
    </div>
  );
}

function Pools() {
  const { t } = useTranslation();
  const pools = usePools();
  return (
    <Widget id="pools" wide>
      <Loaded query={pools}>
        {(list) =>
          list.length === 0 ? (
            <Banner status="info" title={t("dashboard.noPools")}>
              {t("dashboard.noPoolsBody")}
            </Banner>
          ) : (
            <div className="flex flex-col gap-5">
              {list.map((p) => (
                <PoolCard key={p.name} pool={p} />
              ))}
            </div>
          )
        }
      </Loaded>
    </Widget>
  );
}

function Cpu() {
  const { t } = useTranslation();
  const { samples, last, agent } = useSample();
  const threads = useSystemInfo().data?.host?.cpu.logical_cpus;
  return (
    <Widget id="cpu">
      {!last ? (
        <NoSample agent={agent} />
      ) : (
        <div className="flex items-end justify-between gap-3">
          <Stat
            label={threads ? t("dashboard.threads", { count: threads }) : t("dashboard.cpu")}
            value={formatNumber(last.cpu.usage_percent)}
            unit="%"
            hint={t("dashboard.load", { load: last.load.map((l) => formatNumber(l, 2)).join(" · ") })}
          />
          <Sparkline values={samples.map((s) => s.cpu.usage_percent)} max={100} width={88} label={t("dashboard.cpu")} />
        </div>
      )}
    </Widget>
  );
}

function Memory() {
  const { t } = useTranslation();
  const { last, agent } = useSample();
  if (!last)
    return (
      <Widget id="memory">
        <NoSample agent={agent} />
      </Widget>
    );
  const m = last.memory;
  const used = m.total_bytes - m.available_bytes;
  const fraction = m.total_bytes ? used / m.total_bytes : 0;
  return (
    <Widget id="memory">
      <Stat label={t("dashboard.usedOf2", { used: formatBytes(used), total: formatBytes(m.total_bytes) })} value={formatNumber(fraction * 100)} unit="%" />
      <Meter fraction={fraction} status={fraction >= 0.95 ? "crit" : fraction >= 0.85 ? "warn" : "accent"} label={t("dashboard.memory")} className="mt-3" />
      <dl className="tabular mt-3 grid grid-cols-[1fr_auto] gap-y-1 text-xs text-muted">
        {m.arc_bytes != null && (
          <>
            <dt>{t("dashboard.arc")}</dt>
            <dd className="text-fg">{formatBytes(m.arc_bytes)}</dd>
          </>
        )}
        {m.swap_total_bytes > 0 && (
          <>
            <dt>{t("dashboard.swap")}</dt>
            <dd className="text-fg">
              {formatBytes(m.swap_total_bytes - m.swap_free_bytes)} / {formatBytes(m.swap_total_bytes)}
            </dd>
          </>
        )}
      </dl>
    </Widget>
  );
}

function Network() {
  const { t } = useTranslation();
  const { samples, last, agent } = useSample();
  const [chosen, setChosen] = useState<string | null>(null);
  const names = last?.network.map((n) => n.interface) ?? [];
  // Until the user picks one, show the interface that carries the traffic.
  const busiest = [...(last?.network ?? [])].sort((a, b) => b.rx_bytes_per_sec + b.tx_bytes_per_sec - (a.rx_bytes_per_sec + a.tx_bytes_per_sec))[0]?.interface;
  const iface = chosen && names.includes(chosen) ? chosen : (busiest ?? "");
  const now = last?.network.find((n) => n.interface === iface);
  return (
    <Widget
      id="network"
      wide
      aside={names.length > 1 ? <Select value={iface} onValueChange={setChosen} options={names.map((n) => ({ value: n, label: n }))} className="h-7 w-36 text-xs" /> : <code className="text-xs text-muted">{iface}</code>}
    >
      {!last || !now ? (
        <NoSample agent={agent} />
      ) : (
        <>
          <div className="mb-2 flex gap-8">
            <Stat label={t("dashboard.download")} {...split(now.rx_bytes_per_sec)} />
            <Stat label={t("dashboard.upload")} {...split(now.tx_bytes_per_sec)} />
          </div>
          <TrendChart
            label={t("dashboard.network")}
            height={150}
            data={samples.map((s) => {
              const n = s.network.find((x) => x.interface === iface);
              return { t: clockTime(s.time), rx: n?.rx_bytes_per_sec ?? 0, tx: n?.tx_bytes_per_sec ?? 0 };
            })}
            xKey="t"
            series={[
              { key: "rx", label: t("dashboard.download") },
              { key: "tx", label: t("dashboard.upload") },
            ]}
            formatValue={formatRate}
          />
        </>
      )}
    </Widget>
  );
}

const split = (bytesPerSec: number) => {
  const p = bytesParts(bytesPerSec);
  return { value: p.value, unit: `${p.unit}/s` };
};

function PoolIo() {
  const { t } = useTranslation();
  const { samples, last, agent } = useSample();
  const sum = (s: NonNullable<typeof last>, key: "read_bytes_per_sec" | "written_bytes_per_sec" | "read_ops_per_sec" | "write_ops_per_sec") => s.pools.reduce((a, p) => a + p[key], 0);
  return (
    <Widget id="poolio" wide>
      {!last ? (
        <NoSample agent={agent} />
      ) : (
        <>
          <div className="mb-2 flex gap-8">
            <Stat label={t("dashboard.read")} {...split(sum(last, "read_bytes_per_sec"))} hint={t("dashboard.ops", { ops: formatNumber(sum(last, "read_ops_per_sec")) })} />
            <Stat label={t("dashboard.write")} {...split(sum(last, "written_bytes_per_sec"))} hint={t("dashboard.ops", { ops: formatNumber(sum(last, "write_ops_per_sec")) })} />
          </div>
          <TrendChart
            label={t("dashboard.poolio")}
            height={150}
            data={samples.map((s) => ({ t: clockTime(s.time), read: sum(s, "read_bytes_per_sec"), write: sum(s, "written_bytes_per_sec") }))}
            xKey="t"
            series={[
              { key: "read", label: t("dashboard.read") },
              { key: "write", label: t("dashboard.write"), color: "var(--chart-3)" },
            ]}
            formatValue={formatRate}
          />
        </>
      )}
    </Widget>
  );
}

function Temperatures() {
  const disks = useDisks();
  return (
    <Widget id="temps">
      <Loaded query={disks}>
        {(list) => (
          <ul className="flex flex-col gap-2.5">
            {list.map((d) => (
              <li key={d.devpath} className="flex items-center gap-2.5 text-[13px]">
                <StatusDot status={temperatureStatus(d)} />
                <div className="min-w-0 flex-1">
                  <code className="block truncate text-xs text-fg">{d.devpath.replace("/dev/", "")}</code>
                  <span className="block truncate text-xs text-subtle">{d.model}</span>
                </div>
                <span className="tabular text-sm font-medium text-fg">{d.temperature_c == null ? "—" : `${d.temperature_c} °C`}</span>
              </li>
            ))}
          </ul>
        )}
      </Loaded>
    </Widget>
  );
}

function Jobs() {
  const { t } = useTranslation();
  const admin = useIsAdmin();
  const jobs = useJobs();
  return (
    <Widget id="jobs">
      <Loaded query={jobs}>
        {(list) => {
          const active = list.filter(isActive);
          if (active.length > 0) return <div className="-mx-2 -my-1">{active.map((j) => <JobRow key={j.id} job={j} />)}</div>;
          return admin ? (
            <EmptyState
              icon={ListChecks}
              title={t("jobs.noneRunning")}
              className="px-0 py-2"
              action={
                <Button size="sm" onClick={startTestJob}>
                  <Play />
                  {t("jobs.runTest")}
                </Button>
              }
            />
          ) : (
            <p className="text-[13px] text-muted">{t("jobs.noneRunning")}</p>
          );
        }}
      </Loaded>
    </Widget>
  );
}

function Events() {
  const { t } = useTranslation();
  const events = useEvents();
  return (
    <Widget id="events" wide>
      <Loaded query={events}>
        {(list) => (
          <ul className="-mx-2 -my-1">
            {list.length === 0 && <li className="px-2 py-1 text-[13px] text-muted">{t("events.empty")}</li>}
            {list.slice(0, 5).map((e) => (
              <EventRow key={e.id} event={e} />
            ))}
          </ul>
        )}
      </Loaded>
    </Widget>
  );
}

function SmbUsers() {
  const { t } = useTranslation();
  const sessions = useSmbSessions();
  return (
    <Widget id="smb">
      <Loaded query={sessions}>
        {(list) =>
          list.length === 0 ? (
            <p className="text-[13px] text-muted">{t("shares.sessions.noneTitle")}</p>
          ) : (
            <ul className="flex flex-col gap-2.5">
              {list.map((s) => (
                <li key={s.session_id} className="flex items-center gap-2.5 text-[13px]">
                  <StatusDot status="ok" label={t("dashboard.connected")} />
                  <div className="min-w-0 flex-1">
                    <span className="block truncate font-medium text-fg">{s.user}</span>
                    <span className="block truncate text-xs text-subtle">{s.machine}</span>
                  </div>
                  <span className="max-w-[45%] truncate text-xs text-muted">{s.shares.join(", ")}</span>
                </li>
              ))}
            </ul>
          )
        }
      </Loaded>
    </Widget>
  );
}

function System() {
  const { t } = useTranslation();
  const info = useSystemInfo();
  return (
    <Widget id="system">
      <Loaded query={info}>
        {(i) => (
          <DetailList
            items={[
              ...(i.host
                ? [
                    { label: t("dashboard.hostname"), value: i.host.hostname },
                    { label: t("dashboard.uptime"), value: formatDuration(i.host.uptime_seconds) },
                    { label: "Proxmox VE", value: i.host.pve_version ?? i.proxmox.version ?? "—" },
                    { label: "ZFS", value: i.host.zfs_version ?? "—" },
                    { label: t("dashboard.kernel"), value: i.host.kernel, mono: true },
                  ]
                : []),
              { label: "anaNAS", value: i.backend.version },
              { label: t("dashboard.agent"), value: i.agent.agent_version ?? "—" },
            ]}
          />
        )}
      </Loaded>
    </Widget>
  );
}

type Sensor = { chip: string; label: string; celsius: number; high?: number; critical?: number };
const sensorStatus = (s: Sensor): Status => (s.critical && s.celsius >= s.critical ? "crit" : s.celsius >= (s.high ?? 80) ? "warn" : "ok");

function Sensors() {
  const { t } = useTranslation();
  const sensors = useQuery({ queryKey: ["sys", "sensors"], queryFn: async () => (await api<{ sensors: Sensor[] }>("/system/sensors")).sensors, refetchInterval: 60_000 });
  return (
    <Widget id="sensors">
      <Loaded query={sensors}>
        {(list) =>
          list.length === 0 ? (
            <p className="text-[13px] text-muted">{t("dashboard.noSensors")}</p>
          ) : (
            <ul className="flex flex-col gap-2.5">
              {list.map((s) => (
                <li key={`${s.chip}/${s.label}`} className="flex items-center gap-2.5 text-[13px]">
                  <StatusDot status={sensorStatus(s)} />
                  <div className="min-w-0 flex-1">
                    <span className="block truncate text-xs text-fg">{s.label}</span>
                    <code className="block truncate text-xs text-subtle">{s.chip}</code>
                  </div>
                  <span className="tabular text-sm font-medium text-fg">{`${Math.round(s.celsius)} °C`}</span>
                </li>
              ))}
            </ul>
          )
        }
      </Loaded>
    </Widget>
  );
}

type Protection = { done: number; total: number; items: { id: string; kind: string; object: string; done: boolean; reason: string }[] };
// Where each to-do is done.
const protectionApp: Record<string, AppId> = { redundancy: "storage", snapshots: "snapshots", cloud_copy: "cloudsync", restore: "system", second_factor: "users", ups: "system" };

function ProtectionStatus() {
  const { t } = useTranslation();
  const apps = useApps();
  const status = useQuery({ queryKey: ["sys", "protection"], queryFn: () => api<Protection>("/system/protection"), refetchInterval: 5 * 60_000 });
  return (
    <Widget id="protection" wide>
      <Loaded query={status}>
        {(p) => (
          <div className="flex flex-col gap-3">
            <div className="flex items-center gap-3">
              <Meter fraction={p.total ? p.done / p.total : 1} status={p.done === p.total ? "ok" : p.done * 2 >= p.total ? "warn" : "crit"} label={t("dashboard.protectionDone", { done: p.done, total: p.total })} className="flex-1" />
              <span className="tabular text-sm font-medium text-fg">{t("dashboard.protectionDone", { done: p.done, total: p.total })}</span>
            </div>
            <ul className="flex flex-col gap-1">
              {[...p.items.filter((i) => !i.done), ...p.items.filter((i) => i.done)].map((i) => {
                const app = protectionApp[i.kind];
                const can = app && apps.some((a) => a.id === app);
                return (
                  <li key={i.id}>
                    <button type="button" disabled={!can || i.done} onClick={() => can && openApp(app)} className="flex w-full items-start gap-2.5 rounded-md px-1.5 py-1.5 text-left enabled:hover:bg-hover" data-protection={i.id}>
                      {i.done ? <CheckCircle2 className="mt-0.5 size-4 shrink-0 text-ok" aria-hidden /> : <CircleAlert className="mt-0.5 size-4 shrink-0 text-warn" aria-hidden />}
                      <span className="min-w-0 flex-1">
                        <span className={cn("block text-[13px]", i.done ? "text-muted" : "text-fg")}>{t(`dashboard.protect.${i.kind}`, { object: i.object })}</span>
                        <span className="block text-xs text-subtle">{t(`dashboard.protect.${i.kind}_${i.done ? "done" : "todo"}`, { object: i.object, defaultValue: i.reason })}</span>
                      </span>
                    </button>
                  </li>
                );
              })}
            </ul>
          </div>
        )}
      </Loaded>
    </Widget>
  );
}

const widgets: Record<string, ComponentType> = { health: Health, protection: ProtectionStatus, pools: Pools, system: System, sensors: Sensors, cpu: Cpu, memory: Memory, temps: Temperatures, smb: SmbUsers, jobs: Jobs, network: Network, poolio: PoolIo, events: Events };
const defaultOrder = Object.keys(widgets);
// Widgets that read what only some users may read.
const needs: Record<string, string> = { protection: "system.read", sensors: "system.read", smb: "shares.sessions" };

export default function Dashboard() {
  const { t } = useTranslation();
  // What the metrics stream says about the agent while a widget asks for samples (null otherwise: the banner
  // then goes by /system/info, read every 30 s). The Dashboard itself asks for no samples.
  const { agent } = useLive();
  const info = useSystemInfo();
  const layout = usePrefs().data?.dashboard;
  const caps = useSession().data?.user.capabilities ?? [];
  const allowed = (id: string) => id in widgets && (!needs[id] || caps.includes(needs[id]));
  const [editing, setEditing] = useState(false);

  const saved = (layout?.order ?? []).filter(allowed);
  const order = [...saved, ...defaultOrder.filter((id) => allowed(id) && !saved.includes(id))];
  const hidden = (layout?.hidden ?? []).filter(allowed);
  const visible = order.filter((id) => !hidden.includes(id));

  const edit: Editing = {
    move: (id, by) => {
      const i = visible.indexOf(id);
      const other = visible[i + by];
      if (!other) return;
      const next = [...order];
      next[order.indexOf(id)] = other;
      next[order.indexOf(other)] = id;
      setPrefs({ dashboard: { order: next, hidden } });
    },
    hide: (id) => setPrefs({ dashboard: { order, hidden: [...hidden, id] } }),
  };
  const agentDown = agent === false || (info.data?.agent.configured && !info.data.agent.reachable);

  return (
    <div className="@container flex flex-col gap-3 p-4">
      <div className="flex flex-wrap items-center justify-end gap-2">
        {editing &&
          hidden.map((id) => (
            <Button key={id} size="sm" onClick={() => setPrefs({ dashboard: { order, hidden: hidden.filter((h) => h !== id) } })}>
              <Plus />
              {t(`dashboard.${id}`)}
            </Button>
          ))}
        <Button size="sm" variant={editing ? "primary" : "ghost"} onClick={() => setEditing((v) => !v)} aria-pressed={editing}>
          <Settings2 />
          {editing ? t("dashboard.done") : t("dashboard.customise")}
        </Button>
      </div>
      {agentDown && (
        <Banner status="crit" title={t("dashboard.agentDown")}>
          {t("dashboard.agentDownBody")}
        </Banner>
      )}
      <EditContext.Provider value={editing ? edit : null}>
        <div className="grid gap-3 @2xl:grid-cols-2 @5xl:grid-cols-4">
          {visible.map((id) => {
            const W = widgets[id]!;
            return <W key={id} />;
          })}
        </div>
      </EditContext.Provider>
    </div>
  );
}
