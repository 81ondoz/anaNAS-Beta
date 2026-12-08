// SPDX-License-Identifier: AGPL-3.0-only

// The Logs app: the audit of the interface, the agent audit and the host logs of the NAS services, filtered by
// time, severity and text, and exported as CSV or NDJSON. Administrators only (`logs.read`).
import { keepPreviousData, useQuery } from "@tanstack/react-query";
import { Download, ScrollText, Search } from "lucide-react";
import { useDeferredValue, useState } from "react";
import { useTranslation } from "react-i18next";

import { api, download } from "@/api/client";
import type { components } from "@/api/schema";
import { reportError } from "@/shell/centres";
import { Button } from "@/ui/button";
import { EmptyState, StatusBadge, type Status } from "@/ui/feedback";
import { Field, Input, Select } from "@/ui/form";
import { Table, Td, Th, Tr } from "@/ui/layout";
import { Loaded } from "@/ui/loaded";

type Entry = components["schemas"]["LogEntry"];

const SOURCES = ["events", "audit", "kernel", "ananas-agent", "smbd", "nmbd", "nfs-server", "nut-monitor", "nut-server", "zfs-zed", "wsdd2", "avahi-daemon"] as const;
type Source = (typeof SOURCES)[number];
const RANGES = {
  "1h": 3600,
  "24h": 86_400,
  "7d": 7 * 86_400,
  "30d": 30 * 86_400,
  all: 0,
} as const;
type Range = keyof typeof RANGES;
const severityStatus: Record<Entry["severity"], Status> = {
  info: "info",
  warning: "warn",
  error: "crit",
};
// Only the two audits know who did something and what kind of thing it was.
const audited = (s: Source) => s === "events" || s === "audit";

export default function Logs() {
  const { t } = useTranslation();
  const [source, setSource] = useState<Source>("events");
  const [range, setRange] = useState<Range>("24h");
  const [severity, setSeverity] = useState<"all" | Entry["severity"]>("all");
  const [text, setText] = useState("");
  const [user, setUser] = useState("");
  const [type, setType] = useState("");
  const [busy, setBusy] = useState<string>();
  // Typing does not ask the server on every key.
  const q = useDeferredValue(text.trim());
  const who = useDeferredValue(user.trim());
  const kind = useDeferredValue(type.trim());

  const params = new URLSearchParams();
  if (RANGES[range] > 0) params.set("since", String(Math.floor(Date.now() / 1000 / 60) * 60 - RANGES[range]));
  if (severity !== "all") params.set("severity", severity);
  if (q) params.set("q", q);
  if (audited(source) && who) params.set("user", who);
  if (audited(source) && kind) params.set("type", kind);
  const query = params.toString();

  const entries = useQuery({
    queryKey: ["logs", source, query],
    queryFn: async () => (await api<{ entries: Entry[] }>(`/logs/${source}?limit=500${query ? `&${query}` : ""}`)).entries,
    placeholderData: keepPreviousData,
  });

  const save = async (format: "csv" | "ndjson") => {
    setBusy(format);
    try {
      await download(`/logs/${source}?limit=5000&format=${format}${query ? `&${query}` : ""}`, `ananas-${source}.${format}`);
    } catch (e) {
      reportError(e);
    } finally {
      setBusy(undefined);
    }
  };

  return (
    <div className="@container flex h-full flex-col">
      <div className="flex flex-wrap items-end gap-3 border-b border-border p-3">
        <Field label={t("logs.source")} className="w-48">
          <Select
            value={source}
            onValueChange={setSource}
            options={SOURCES.map((s) => ({
              value: s,
              label: t(`logs.sources.${s}`),
            }))}
          />
        </Field>
        <Field label={t("logs.range")} className="w-36">
          <Select
            value={range}
            onValueChange={setRange}
            options={(Object.keys(RANGES) as Range[]).map((r) => ({
              value: r,
              label: t(`logs.ranges.${r}`),
            }))}
          />
        </Field>
        <Field label={t("logs.severity")} className="w-36">
          <Select
            value={severity}
            onValueChange={setSeverity}
            options={(["all", "info", "warning", "error"] as const).map((s) => ({ value: s, label: t(`logs.severities.${s}`) }))}
          />
        </Field>
        <Field label={t("logs.text")} className="min-w-40 flex-1">
          <Input icon={Search} value={text} onChange={(e) => setText(e.target.value)} maxLength={200} placeholder={t("logs.textHint")} />
        </Field>
        {audited(source) && (
          <>
            <Field label={t("logs.user")} className="w-32">
              <Input value={user} onChange={(e) => setUser(e.target.value)} maxLength={64} mono />
            </Field>
            <Field label={t("logs.type")} className="w-40">
              <Input value={type} onChange={(e) => setType(e.target.value)} maxLength={64} mono placeholder={source === "events" ? "storage." : "zfs."} />
            </Field>
          </>
        )}
        <div className="flex gap-2">
          <Button loading={busy === "csv"} onClick={() => void save("csv")}>
            <Download />
            {t("logs.csv")}
          </Button>
          <Button loading={busy === "ndjson"} onClick={() => void save("ndjson")}>
            <Download />
            {t("logs.ndjson")}
          </Button>
        </div>
      </div>
      {/* A region of its own that takes the focus, so the entries scroll by keyboard too. */}
      <div className="min-h-0 flex-1 overflow-auto" role="region" aria-label={t(`logs.sources.${source}`)} tabIndex={0}>
        <Loaded query={entries}>
          {(list) =>
            list.length === 0 ? (
              <EmptyState icon={ScrollText} title={t("logs.empty")} className="py-12" action={null}>
                {t("logs.emptyBody")}
              </EmptyState>
            ) : (
              <Table aria-label={t(`logs.sources.${source}`)}>
                <thead>
                  <tr>
                    <Th>{t("logs.time")}</Th>
                    <Th>{t("logs.severity")}</Th>
                    <Th>{audited(source) ? t("logs.what") : t("logs.unit")}</Th>
                    {audited(source) && <Th>{t("logs.user")}</Th>}
                    <Th>{t("logs.message")}</Th>
                  </tr>
                </thead>
                <tbody>
                  {list.map((e, i) => (
                    <Tr key={`${e.time}-${i}`}>
                      <Td className="whitespace-nowrap tabular-nums">{new Date(e.time).toLocaleString()}</Td>
                      <Td>
                        <StatusBadge status={severityStatus[e.severity]}>{t(`logs.severities.${e.severity}`)}</StatusBadge>
                      </Td>
                      <Td mono className="text-xs">
                        {audited(source) ? e.type : e.unit}
                      </Td>
                      {audited(source) && <Td>{e.actor}</Td>}
                      <Td className="whitespace-normal break-all">{e.message}</Td>
                    </Tr>
                  ))}
                </tbody>
              </Table>
            )
          }
        </Loaded>
        {entries.data?.length === 500 && <p className="p-3 text-xs text-muted">{t("logs.limited")}</p>}
      </div>
    </div>
  );
}
