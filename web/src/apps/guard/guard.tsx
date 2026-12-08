// SPDX-License-Identifier: AGPL-3.0-only

// The Protection app: the ransomware guard of. Detection and the block run on the host; this
// app shows what the host reports (incidents with their evidence and holds, canaries, the audit source, the
// write-once sweep), edits the rules the backend keeps as desired state, sets lock dates (extend only), releases
// an incident with a fresh confirmation and guides the restore of the files changed since a held snapshot.
import { Activity, CalendarClock, FileLock, History, ListFilter, OctagonAlert, RotateCcw, SlidersHorizontal } from "lucide-react";
import { useState } from "react";
import { useTranslation } from "react-i18next";

import { relativeTime } from "@/lib/format";
import { reportError, useCan } from "@/shell/centres";
import { useIntent } from "@/shell/registry";
import { Button } from "@/ui/button";
import { Banner, StatusBadge, type Status } from "@/ui/feedback";
import { Card, DetailList, Stat, Table, Td, Th, Tr } from "@/ui/layout";
import { Loaded } from "@/ui/loaded";
import { toast } from "@/ui/overlay";
import { AppSection, AppSections } from "@/ui/app";

import { applyRules, useGuard, useGuardEvents, when, type GuardEvent, type GuardState } from "./api";
import { Incidents } from "./incidents";
import { Locks } from "./locks";
import { Restore } from "./restore";
import { Exclusions, Thresholds } from "./rules";
import { Worm } from "./worm";

type Section = "status" | "incidents" | "events" | "rules" | "exclusions" | "worm" | "locks" | "restore";

/** Whether the host's view of the guard is healthy, as one state. */
export function guardStatus(s: GuardState): Status {
  if (s.host?.incidents.some((i) => i.active)) return "crit";
  if (!s.host || s.applied.error || !s.rules.enabled || s.host.canaries.some((c) => !c.ok) || s.host.audit.error) return "warn";
  return "ok";
}

function Overview({ onSection }: { onSection: (s: Section) => void }) {
  const { t } = useTranslation();
  const state = useGuard();
  const canWrite = useCan("guard.write");
  const [busy, setBusy] = useState(false);

  const reapply = async () => {
    setBusy(true);
    try {
      const r = await applyRules();
      if (r.error) toast({ tone: "warn", title: t("guard.status.applyFailed"), description: r.error });
      else toast({ tone: "ok", title: t("guard.status.applied") });
    } catch (e) {
      reportError(e);
    } finally {
      setBusy(false);
    }
  };

  return (
    <AppSection
      title={t("guard.status.title")}
      description={t("guard.status.lead")}
      action={
        canWrite && (
          <Button loading={busy} onClick={() => void reapply()}>
            {t("guard.status.reapply")}
          </Button>
        )
      }
    >
      <Loaded query={state}>
        {(s) => {
          const active = s.host?.incidents.filter((i) => i.active) ?? [];
          const canaries = s.host?.canaries ?? [];
          const badCanaries = canaries.filter((c) => !c.ok);
          return (
            <>
              {active.length > 0 && (
                <Banner
                  status="crit"
                  title={t("guard.status.incidents", { count: active.length })}
                  action={
                    <Button size="sm" variant="danger" onClick={() => onSection("incidents")}>
                      {t("guard.status.openIncidents")}
                    </Button>
                  }
                >
                  {t("guard.status.incidentsLead")}
                </Banner>
              )}
              {!s.host && <Banner status="warn" title={t("guard.status.noHost")}>{t("guard.status.noHostLead", { error: s.host_error })}</Banner>}
              {s.applied.error && <Banner status="warn" title={t("guard.status.applyFailed")}>{s.applied.error}</Banner>}
              {!s.rules.enabled && (
                <Banner
                  status="warn"
                  title={t("guard.status.off")}
                  action={
                    <Button size="sm" onClick={() => onSection("rules")}>
                      {t("guard.status.openRules")}
                    </Button>
                  }
                >
                  {t("guard.status.offLead")}
                </Banner>
              )}
              {s.host?.cloud_paused && <Banner status="warn" title={t("guard.status.cloudPaused")}>{t("guard.status.cloudPausedLead")}</Banner>}
              <div className="grid gap-3 @xl:grid-cols-4">
                <Card>
                  <Stat label={t("guard.status.detection")} value={<StatusBadge status={guardStatus(s)}>{t(`guard.status.state.${guardStatus(s)}`)}</StatusBadge>} />
                </Card>
                <Card>
                  <Stat label={t("guard.status.activeIncidents")} value={active.length} />
                </Card>
                <Card>
                  <Stat label={t("guard.status.canaries")} value={`${canaries.length - badCanaries.length} / ${canaries.length}`} hint={t("guard.status.canariesHint")} />
                </Card>
                <Card>
                  <Stat label={t("guard.status.locked")} value={s.host?.worm.locked ?? "—"} hint={t("guard.status.lockedHint")} />
                </Card>
              </div>
              <Card title={t("guard.status.host")}>
                <DetailList
                  items={[
                    { label: t("guard.status.rulesApplied"), value: s.applied.at ? relativeTime(s.applied.at) : t("guard.never") },
                    { label: t("guard.status.hostEnabled"), value: s.host ? (s.host.enabled ? t("guard.yes") : t("guard.no")) : "—" },
                    {
                      label: t("guard.status.audit"),
                      value: s.host?.audit.error ? t("guard.status.auditError", { error: s.host.audit.error }) : s.host?.audit.last_line ? relativeTime(s.host.audit.last_line) : t("guard.status.auditNone"),
                    },
                    { label: t("guard.status.sweep"), value: s.host?.worm.last_sweep ? relativeTime(s.host.worm.last_sweep) : t("guard.never") },
                    { label: t("guard.status.shares"), value: s.shares.length ? s.shares.map((x) => x.name).join(", ") : t("guard.status.noShares") },
                  ]}
                />
              </Card>
              {(s.host?.worm.errors.length ?? 0) > 0 && (
                <Banner status="warn" title={t("guard.status.sweepErrors")}>
                  <ul className="list-disc pl-4 font-mono text-xs">
                    {s.host!.worm.errors.map((e) => (
                      <li key={e}>{e}</li>
                    ))}
                  </ul>
                </Banner>
              )}
              {canaries.length > 0 && (
                <Table aria-label={t("guard.status.canaries")}>
                  <thead>
                    <tr>
                      <Th>{t("guard.share")}</Th>
                      <Th>{t("guard.status.canary")}</Th>
                    </tr>
                  </thead>
                  <tbody>
                    {canaries.map((c) => (
                      <Tr key={c.share}>
                        <Td>{c.share}</Td>
                        <Td>
                          {c.ok ? (
                            <StatusBadge status="ok">{t("guard.status.canaryOk")}</StatusBadge>
                          ) : (
                            <span className="flex flex-wrap items-center gap-2">
                              <StatusBadge status="warn">{t("guard.status.canaryBad")}</StatusBadge>
                              <span className="font-mono text-xs text-muted">{c.bad.join(", ")}</span>
                            </span>
                          )}
                        </Td>
                      </Tr>
                    ))}
                  </tbody>
                </Table>
              )}
            </>
          );
        }}
      </Loaded>
    </AppSection>
  );
}

const eventTone: Record<GuardEvent["type"], Status> = {
  detected: "crit",
  account_disabled: "warn",
  sessions_ended: "warn",
  snapshot_held: "info",
  cloud_paused: "warn",
  released: "ok",
  holds_released: "ok",
};

function Events() {
  const { t } = useTranslation();
  const events = useGuardEvents();
  return (
    <AppSection title={t("guard.events.title")} description={t("guard.events.lead")}>
      <Loaded query={events}>
        {(list) =>
          list.length === 0 ? (
            <Card>
              <p className="text-[13px] text-muted">{t("guard.events.none")}</p>
            </Card>
          ) : (
            <Table aria-label={t("guard.events.title")}>
              <thead>
                <tr>
                  <Th>{t("guard.events.time")}</Th>
                  <Th>{t("guard.events.type")}</Th>
                  <Th>{t("guard.account")}</Th>
                  <Th>{t("guard.share")}</Th>
                  <Th>{t("guard.events.detail")}</Th>
                </tr>
              </thead>
              <tbody>
                {[...list].reverse().map((e) => (
                  <Tr key={e.seq}>
                    <Td className="whitespace-nowrap">{when(e.time)}</Td>
                    <Td>
                      <StatusBadge status={eventTone[e.type] ?? "info"}>{t(`guard.events.kind.${e.type}`, { defaultValue: e.type })}</StatusBadge>
                    </Td>
                    <Td>
                      {e.account || "—"}
                      {e.address && <span className="block text-xs text-muted">{e.address}</span>}
                    </Td>
                    <Td>{e.share || "—"}</Td>
                    <Td className="text-xs text-muted">
                      {e.detail}
                      {e.incident && <span className="block font-mono text-muted">{e.incident}</span>}
                    </Td>
                  </Tr>
                ))}
              </tbody>
            </Table>
          )
        }
      </Loaded>
    </AppSection>
  );
}

export default function Guard() {
  const { t } = useTranslation();
  const [section, setSection] = useState<Section>("status");
  // The snapshot the guided restore starts from, when an incident's hold asked for it.
  const [restoreFrom, setRestoreFrom] = useState<string | null>(null);
  useIntent("guard", ["incidents"], () => setSection("incidents"));
  const startRestore = (snapshot: string) => {
    setRestoreFrom(snapshot);
    setSection("restore");
  };
  return (
    <AppSections
      label={t("guard.sections")}
      value={section}
      onChange={setSection}
      sections={[
        { id: "status", label: t("guard.status.title"), icon: Activity },
        { id: "incidents", label: t("guard.incidents.title"), icon: OctagonAlert },
        { id: "events", label: t("guard.events.title"), icon: History },
        { id: "rules", label: t("guard.rules.title"), icon: SlidersHorizontal },
        { id: "exclusions", label: t("guard.exclusions.title"), icon: ListFilter },
        { id: "worm", label: t("guard.worm.title"), icon: FileLock },
        { id: "locks", label: t("guard.locks.title"), icon: CalendarClock },
        { id: "restore", label: t("guard.restore.title"), icon: RotateCcw },
      ]}
    >
      {section === "status" ? (
        <Overview onSection={setSection} />
      ) : section === "incidents" ? (
        <Incidents onRestore={startRestore} />
      ) : section === "events" ? (
        <Events />
      ) : section === "rules" ? (
        <Thresholds />
      ) : section === "exclusions" ? (
        <Exclusions />
      ) : section === "worm" ? (
        <Worm />
      ) : section === "locks" ? (
        <Locks />
      ) : (
        <Restore initial={restoreFrom} />
      )}
    </AppSections>
  );
}
