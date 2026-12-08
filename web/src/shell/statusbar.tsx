// SPDX-License-Identifier: AGPL-3.0-only

// The status bar at the bottom of every page: the state of the NAS in one line, the live figures of the host and the
// running jobs. It reads the one shared metrics subscription (api/live.ts), which runs only while the page is
// visible; operations per second, latency and connected users join it with.
import { ArrowDown, ArrowUp } from "lucide-react";
import type { ReactNode } from "react";
import { useTranslation } from "react-i18next";

import { useJobs, usePools, useSession, type MetricsSample } from "@/api/client";
import { useLive, useLiveMetrics } from "@/api/live";
import { formatNumber, formatRate } from "@/lib/format";
import { poolStatus } from "@/lib/health";
import { cn } from "@/ui/cn";
import { StatusDot, type Status } from "@/ui/feedback";
import { Sparkline } from "@/ui/viz";

import { isActive } from "./centres";
import { openApp } from "./registry";

const rank: Record<Status, number> = { ok: 0, idle: 0, info: 1, warn: 2, crit: 3 };

/** One figure of the bar: a label, the value, and a click that opens its chart in Overview. */
function Figure({ label, children, wide }: { label: string; children: ReactNode; wide?: boolean }) {
  return (
    <button
      type="button"
      onClick={() => openApp("overview")}
      className={cn("h-9 shrink-0 items-center gap-2 rounded-md px-2 transition-colors duration-150 hover:bg-hover", wide ? "hidden lg:flex" : "flex")}
    >
      <span className="text-muted">{label}</span>
      {children}
    </button>
  );
}

function Metrics({ samples, last }: { samples: MetricsSample[]; last?: MetricsSample }) {
  const { t } = useTranslation();
  const dash = <b className="min-w-12 font-semibold text-fg">–</b>;
  const cpu = samples.slice(-45).map((s) => s.cpu.usage_percent);
  const mem = last ? (last.memory.total_bytes - last.memory.available_bytes) / last.memory.total_bytes : undefined;
  const nic = last ? [...last.network].sort((a, b) => b.rx_bytes_per_sec + b.tx_bytes_per_sec - (a.rx_bytes_per_sec + a.tx_bytes_per_sec))[0] : undefined;
  const disk = last ? last.pools.reduce((a, p) => a + p.read_bytes_per_sec + p.written_bytes_per_sec, 0) : undefined;
  return (
    <>
      <Figure label={t("statusbar.cpu")}>
        <Sparkline values={cpu} max={100} width={72} height={20} label={t("statusbar.cpuTrend")} className="hidden sm:block" />
        {last ? <b className="min-w-10 font-semibold text-fg">{formatNumber(last.cpu.usage_percent)} %</b> : dash}
      </Figure>
      <Figure label={t("statusbar.memory")}>{mem !== undefined ? <b className="min-w-10 font-semibold text-fg">{formatNumber(mem * 100)} %</b> : dash}</Figure>
      <Figure label={t("statusbar.network")} wide>
        <ArrowDown className="size-3.5 text-muted" aria-label={t("statusbar.received")} />
        <b className="min-w-16 font-semibold text-fg">{nic ? formatRate(nic.rx_bytes_per_sec) : "–"}</b>
        <ArrowUp className="size-3.5 text-muted" aria-label={t("statusbar.sent")} />
        <b className="min-w-16 font-semibold text-fg">{nic ? formatRate(nic.tx_bytes_per_sec) : "–"}</b>
      </Figure>
      <Figure label={t("statusbar.disks")} wide>
        <b className="min-w-16 font-semibold text-fg">{disk !== undefined ? formatRate(disk) : "–"}</b>
      </Figure>
    </>
  );
}

/** The figures, for users who may read the metrics of the host: while this is drawn the page asks for samples. */
function LiveMetrics() {
  const { samples } = useLiveMetrics();
  return <Metrics samples={samples} last={samples.at(-1)} />;
}

export function StatusBar() {
  const { t } = useTranslation();
  const caps = useSession().data?.user.capabilities ?? [];
  const metrics = caps.includes("system.read");
  const pools = usePools();
  const { online } = useLive();
  const { data: jobs } = useJobs();
  const running = jobs?.filter(isActive).length ?? 0;

  const worst = (pools.data ?? []).map(poolStatus).reduce<Status>((a, s) => (rank[s] > rank[a] ? s : a), "ok");
  const state: { status: Status; text: string } = !online
    ? { status: "warn", text: t("statusbar.offline") }
    : worst === "crit"
      ? { status: "crit", text: t("statusbar.problem") }
      : worst === "warn"
        ? { status: "warn", text: t("statusbar.attention") }
        : { status: "ok", text: t("statusbar.normal") };

  return (
    <footer
      aria-label={t("statusbar.label")}
      className="tabular z-30 flex h-11 shrink-0 items-center gap-1 overflow-hidden border-t border-border bg-surface px-2 text-[13px] sm:gap-3 sm:px-4"
    >
      <button
        type="button"
        onClick={() => openApp("overview")}
        className="flex h-9 shrink-0 items-center gap-2 rounded-md px-2 font-semibold text-fg transition-colors duration-150 hover:bg-hover"
      >
        <StatusDot status={state.status} className={cn(state.status === "ok" && "animate-pulse-soft")} />
        <span className="sr-only md:not-sr-only">{state.text}</span>
      </button>
      {metrics && <LiveMetrics />}
      <span role="status" className="ml-auto hidden shrink-0 truncate pl-2 text-muted md:block">
        {running ? t("statusbar.jobs", { count: running }) : t("statusbar.idle")}
      </span>
    </footer>
  );
}
