// SPDX-License-Identifier: AGPL-3.0-only

// The System app: the UPS and the shutdown it triggers, the disks (spindown, SMART history), the maintenance
// schedule (SMART self-tests, scrubs, marks, retention), the update notice, the drift of the generated host files
// with its one Re-apply, the support bundle and how to restore a configuration backup.
import { useQuery } from "@tanstack/react-query";
import { BatteryCharging, CalendarClock, Download, FileWarning, HardDrive, Info, LifeBuoy, Network as NetworkIcon, Pencil, RefreshCw, Rocket, ScrollText, ShieldCheck, Wand2, Wrench } from "lucide-react";
import { useEffect, useState } from "react";
import { useTranslation } from "react-i18next";

import { api, download, request, useDisks, useSession, write, type Disk } from "@/api/client";
import type { components, paths } from "@/api/schema";
import { errorMessage, formatBytes, formatDuration, relativeTime } from "@/lib/format";
import { temperatureStatus } from "@/lib/health";
import { edition } from "@/ext/edition";
import { reportError, useCan } from "@/shell/centres";
import { ReopenAssistant } from "@/shell/assistant";
import { useAppIntent } from "@/shell/registry";
import { Button } from "@/ui/button";
import { FormDialog, formDefaults, type FormSpec, type FormValues } from "@/ui/described-form";
import { Banner, EmptyState, StatusBadge, StatusDot, type Status } from "@/ui/feedback";
import { Card, DetailList, Table, Td, Th, Tr } from "@/ui/layout";
import { Loaded } from "@/ui/loaded";
import { ConfirmDialog, Dialog, DialogContent, toast } from "@/ui/overlay";
import { Meter } from "@/ui/viz";
import { AppSection, AppSections } from "@/ui/app";

import { Certificate } from "./certificate";
import { Network } from "./network";

type Schemas = components["schemas"];
type Ups = Schemas["UPS"];
type Settings = {
  smart_short_weekday: number;
  smart_long_day: number;
  scrub_days: number;
  scrub_pools: Record<string, number>;
  task_hour: number;
  capacity_percent: number;
  temperature_c: number;
  release_url: string;
};
type Spindown = Schemas["Spindown"];
type UpsStatus = {
  mode: Ups["mode"];
  target?: string;
  reachable: boolean;
  status?: string;
  on_battery: boolean;
  low_battery: boolean;
  battery_charge?: number;
  battery_runtime_seconds?: number;
  load_percent?: number;
  model?: string;
  message?: string;
};
type Drift = { files: string[]; checked_at: number; error: string };
type Update = {
  current: string;
  latest: string;
  url: string;
  notes: string;
  checked_at: number;
  error: string;
  enabled: boolean;
  available: boolean;
};
type SmartSample = { day: string; smart: Record<string, unknown> };
type Backup = {
  configured: boolean;
  backups: { name: string; size: number; time: string; copies: string[] }[];
};

const KEYS = ["sys"];
const useUps = () =>
  useQuery({
    queryKey: ["sys", "ups"],
    queryFn: () => api<Ups>("/system/ups"),
  });
const useUpsStatus = (on: boolean) =>
  useQuery({
    queryKey: ["sys", "ups", "status"],
    queryFn: () => api<UpsStatus>("/system/ups/status"),
    enabled: on,
    refetchInterval: 10_000,
  });
const useSpindown = () =>
  useQuery({
    queryKey: ["sys", "spindown"],
    queryFn: () => api<Spindown>("/system/spindown"),
  });
const useSettings = () =>
  useQuery({
    queryKey: ["sys", "settings"],
    queryFn: () => api<Settings>("/modules/system/settings"),
  });
const useRetention = () =>
  useQuery({
    queryKey: ["sys", "logs"],
    queryFn: () => api<{ retention_days: number }>("/modules/logs/settings"),
  });
const useDrift = () =>
  useQuery({
    queryKey: ["sys", "drift"],
    queryFn: () => api<Drift>("/system/drift"),
    refetchInterval: 60_000,
  });
const useUpdate = () =>
  useQuery({
    queryKey: ["sys", "update"],
    queryFn: () => api<Update>("/system/update"),
  });
const sys = <T = void,>(path: string, body?: unknown, method?: string) => write<T>(path, { method, body: body ?? {} }, KEYS);

const intIn = (v: unknown, lo: number, hi: number) => /^\d+$/.test(String(v)) && Number(v) >= lo && Number(v) <= hi;
const unix = (s: number) => s * 1000;

/** A FormDialog that saves through `save`; the toast and the error banner are handled here. */
function SaveDialog({
  spec,
  title,
  initial,
  save,
  onClose,
  lead,
}: {
  spec: FormSpec;
  title: string;
  initial: FormValues;
  save: (v: FormValues) => Promise<unknown>;
  onClose: () => void;
  lead?: string;
}) {
  const { t } = useTranslation();
  const [error, setError] = useState<string>();
  return (
    <FormDialog
      spec={spec}
      title={title}
      submitLabel={t("common.save")}
      initial={formDefaults(spec, initial)}
      error={error}
      onCancel={onClose}
      onSubmit={async (v) => {
        setError(undefined);
        try {
          await save(v);
          toast({ tone: "ok", title: t("system.saved") });
          onClose();
        } catch (e) {
          setError(errorMessage(e));
          throw e;
        }
      }}
    >
      {lead && <p className="text-[13px] text-muted">{lead}</p>}
    </FormDialog>
  );
}

// ---- UPS ----

const DRIVERS = ["usbhid-ups", "nutdrv_qx", "blazer_usb", "dummy-ups"];

function useUpsSpec(ups: Ups): FormSpec {
  const { t } = useTranslation();
  const mode = (v: FormValues) => String(v.mode);
  return {
    fields: [
      {
        key: "mode",
        level: "basic",
        kind: "select",
        label: t("system.ups.mode"),
        help: t("system.ups.modeHelp"),
        default: "off",
        options: ["off", "standalone", "netclient"].map((m) => ({
          value: m,
          label: t(`system.ups.modes.${m}`),
        })),
      },
      {
        key: "driver",
        level: "basic",
        kind: "select",
        label: t("system.ups.driver"),
        help: t("system.ups.driverHelp"),
        default: "usbhid-ups",
        options: DRIVERS.map((d) => ({
          value: d,
          label: t(`system.ups.drivers.${d}`),
        })),
        when: (v) => mode(v) === "standalone",
      },
      {
        key: "host",
        level: "basic",
        kind: "text",
        mono: true,
        label: t("system.ups.host"),
        help: t("system.ups.hostHelp"),
        example: "192.168.1.20",
        default: "",
        when: (v) => mode(v) === "netclient",
        validate: (v) => (/^[A-Za-z0-9.:-]{1,253}$/.test(String(v)) ? undefined : t("system.ups.hostInvalid")),
      },
      {
        key: "ups",
        level: "basic",
        kind: "text",
        mono: true,
        label: t("system.ups.name"),
        help: t("system.ups.nameHelp"),
        example: "ups",
        default: "ups",
        when: (v) => mode(v) === "netclient",
        validate: (v) => (/^[A-Za-z0-9_.-]{1,32}$/.test(String(v)) ? undefined : t("system.ups.nameInvalid")),
      },
      {
        key: "user",
        level: "basic",
        kind: "text",
        mono: true,
        label: t("system.ups.user"),
        help: t("system.ups.userHelp"),
        example: "monuser",
        default: "",
        when: (v) => mode(v) === "netclient",
        validate: (v) => (/^[A-Za-z0-9_.-]{1,32}$/.test(String(v)) ? undefined : t("system.ups.nameInvalid")),
      },
      {
        key: "password",
        level: "basic",
        kind: "password",
        label: t("system.ups.password"),
        help: ups.has_password ? `${t("system.ups.passwordHelp")} ${t("system.ups.passwordKept")}` : t("system.ups.passwordHelp"),
        default: "",
        when: (v) => mode(v) === "netclient",
        validate: (v) => (!ups.has_password && String(v) === "" ? t("system.ups.passwordNeeded") : String(v).length > 64 ? t("system.ups.passwordLong") : undefined),
      },
      {
        key: "low_battery",
        level: "advanced",
        kind: "text",
        mono: true,
        label: t("system.ups.low"),
        help: t("system.ups.lowHelp"),
        default: "20",
        when: (v) => mode(v) !== "off",
        validate: (v) => (intIn(v, 10, 90) ? undefined : t("system.ups.lowInvalid")),
      },
    ],
  };
}

function upsLook(s: UpsStatus): { status: Status; label: string } {
  if (!s.reachable) return { status: "crit", label: "unreachable" };
  if (s.low_battery) return { status: "crit", label: "low" };
  if (s.on_battery) return { status: "warn", label: "battery" };
  return { status: "ok", label: "online" };
}

function Power() {
  const { t } = useTranslation();
  const ups = useUps();
  const on = (ups.data?.mode ?? "off") !== "off";
  const status = useUpsStatus(on);
  const canWrite = useCan("system.write");
  const [edit, setEdit] = useState(false);
  const spec = useUpsSpec(
    ups.data ?? {
      mode: "off",
      driver: "",
      low_battery: 20,
      host: "",
      ups: "",
      user: "",
      has_password: false,
    },
  );

  return (
    <AppSection
      title={t("system.ups.title")}
      description={t("system.ups.lead")}
      action={
        canWrite && (
          <Button variant="primary" onClick={() => setEdit(true)} disabled={!ups.data}>
            <Pencil />
            {t("system.ups.change")}
          </Button>
        )
      }
    >
      <Loaded query={ups}>
        {(u) => (
          <>
            {u.mode === "off" ? (
              <EmptyState icon={BatteryCharging} title={t("system.ups.none")} action={null}>
                {t("system.ups.noneBody")}
              </EmptyState>
            ) : (
              <div className="grid gap-3 @2xl:grid-cols-2">
                <Card title={t("system.ups.setting")}>
                  <DetailList
                    items={[
                      {
                        label: t("system.ups.mode"),
                        value: t(`system.ups.modes.${u.mode}`),
                      },
                      ...(u.mode === "standalone"
                        ? [
                            {
                              label: t("system.ups.driver"),
                              value: t(`system.ups.drivers.${u.driver}`, {
                                defaultValue: u.driver,
                              }),
                            },
                          ]
                        : []),
                      ...(u.mode === "netclient"
                        ? [
                            {
                              label: t("system.ups.server"),
                              value: `${u.ups}@${u.host}`,
                              mono: true,
                            },
                          ]
                        : []),
                      {
                        label: t("system.ups.low"),
                        value: `${u.low_battery} %`,
                      },
                    ]}
                  />
                </Card>
                <Card
                  title={t("system.ups.state")}
                  aside={
                    status.data && (
                      <StatusBadge status={upsLook(status.data).status} live={status.data.on_battery}>
                        {t(`system.ups.states.${upsLook(status.data).label}`)}
                      </StatusBadge>
                    )
                  }
                >
                  <Loaded query={status}>
                    {(s) => (
                      <div className="flex flex-col gap-3">
                        {s.battery_charge != null && (
                          <Meter
                            fraction={s.battery_charge / 100}
                            status={s.battery_charge <= u.low_battery ? "crit" : s.on_battery ? "warn" : "ok"}
                            label={t("system.ups.charge")}
                          />
                        )}
                        <DetailList
                          items={[
                            ...(s.battery_charge != null
                              ? [
                                  {
                                    label: t("system.ups.charge"),
                                    value: `${Math.round(s.battery_charge)} %`,
                                  },
                                ]
                              : []),
                            ...(s.battery_runtime_seconds != null
                              ? [
                                  {
                                    label: t("system.ups.runtime"),
                                    value: formatDuration(s.battery_runtime_seconds),
                                  },
                                ]
                              : []),
                            ...(s.load_percent != null
                              ? [
                                  {
                                    label: t("system.ups.load"),
                                    value: `${Math.round(s.load_percent)} %`,
                                  },
                                ]
                              : []),
                            ...(s.model
                              ? [
                                  {
                                    label: t("system.ups.model"),
                                    value: s.model,
                                  },
                                ]
                              : []),
                            ...(s.status
                              ? [
                                  {
                                    label: t("system.ups.nutStatus"),
                                    value: s.status,
                                    mono: true,
                                  },
                                ]
                              : []),
                          ]}
                        />
                        {s.message && <p className="text-xs text-muted">{s.message}</p>}
                      </div>
                    )}
                  </Loaded>
                </Card>
              </div>
            )}
            <Banner status="info" title={t("system.ups.shutdown", { percent: u.low_battery || 20 })} />
          </>
        )}
      </Loaded>
      <Dialog open={edit} onOpenChange={setEdit}>
        {edit && ups.data && (
          <SaveDialog
            spec={spec}
            title={t("system.ups.change")}
            initial={{
              mode: ups.data.mode,
              driver: ups.data.driver || "usbhid-ups",
              host: ups.data.host,
              ups: ups.data.ups || "ups",
              user: ups.data.user,
              low_battery: String(ups.data.low_battery || 20),
            }}
            onClose={() => setEdit(false)}
            save={(v) => {
              const mode = String(v.mode);
              const body =
                mode === "off"
                  ? { mode }
                  : mode === "standalone"
                    ? {
                        mode,
                        driver: v.driver,
                        low_battery: Number(v.low_battery),
                      }
                    : {
                        mode,
                        host: v.host,
                        ups: v.ups,
                        user: v.user,
                        low_battery: Number(v.low_battery),
                        ...(v.password ? { password: v.password } : {}),
                      };
              return sys("/system/ups", body, "PUT");
            }}
          />
        )}
      </Dialog>
    </AppSection>
  );
}

// ---- Disks ----

const SPINDOWN = [0, 10, 20, 30, 60, 120, 240, 330];
const byId = (d: Disk) => d.by_id_link?.replace(/^\/dev\/disk\/by-id\//, "") ?? "";
const spinning = (d: Disk) => d.type === "hdd";

function SmartHistory({ disk, onClose }: { disk: Disk; onClose: () => void }) {
  const { t } = useTranslation();
  const name = byId(disk);
  const history = useQuery({
    queryKey: ["sys", "smart", name],
    queryFn: () => api<{ samples: SmartSample[] }>(`/system/smart/history?disk=${encodeURIComponent(name)}`),
  });
  const num = (s: SmartSample, ...keys: string[]) => {
    for (const k of keys) if (typeof s.smart[k] === "number") return s.smart[k] as number;
    return undefined;
  };
  return (
    <Dialog open onOpenChange={(o) => !o && onClose()}>
      <DialogContent
        size="lg"
        title={t("system.disks.historyTitle", {
          name: disk.devpath.replace("/dev/", ""),
        })}
        description={t("system.disks.historyLead")}
      >
        <Loaded query={history}>
          {({ samples }) =>
            samples.length === 0 ? (
              <p className="text-[13px] text-muted">{t("system.disks.historyNone")}</p>
            ) : (
              <Table>
                <thead>
                  <tr>
                    <Th>{t("system.disks.day")}</Th>
                    <Th>{t("system.disks.health")}</Th>
                    <Th numeric>{t("system.disks.temperature")}</Th>
                    <Th numeric>{t("system.disks.hours")}</Th>
                    <Th numeric>{t("system.disks.counters")}</Th>
                  </tr>
                </thead>
                <tbody>
                  {samples.map((s) => {
                    const temp = num(s, "temperature_c", "temperature");
                    const hours = num(s, "power_on_hours", "hours");
                    const bad = ["reallocated_sectors", "pending_sectors", "uncorrectable_sectors", "crc_errors", "media_errors"].reduce((sum, k) => sum + (num(s, k) ?? 0), 0);
                    const health = String(s.smart.health ?? (s.smart.passed === true ? "PASSED" : s.smart.passed === false ? "FAILED" : "—"));
                    return (
                      <Tr key={s.day}>
                        <Td>{new Date(s.day).toLocaleDateString()}</Td>
                        <Td>
                          <StatusBadge status={health === "PASSED" || health === "OK" ? "ok" : health === "—" ? "idle" : "crit"}>{health}</StatusBadge>
                        </Td>
                        <Td numeric>{temp == null ? "—" : `${temp} °C`}</Td>
                        <Td numeric>{hours ?? "—"}</Td>
                        <Td numeric>{bad}</Td>
                      </Tr>
                    );
                  })}
                </tbody>
              </Table>
            )
          }
        </Loaded>
      </DialogContent>
    </Dialog>
  );
}

function Disks() {
  const { t } = useTranslation();
  const disks = useDisks();
  const spindown = useSpindown();
  const canWrite = useCan("system.write");
  const [edit, setEdit] = useState<Disk | null>(null);
  const [history, setHistory] = useState<Disk | null>(null);
  const minutesOf = (d: Disk) => spindown.data?.disks.find((x) => x.disk === byId(d))?.minutes ?? 0;
  const spec: FormSpec = {
    fields: [
      {
        key: "minutes",
        level: "basic",
        kind: "select",
        label: t("system.disks.spindown"),
        help: t("system.disks.spindownHelp"),
        default: "0",
        options: SPINDOWN.map((m) => ({
          value: String(m),
          label: m === 0 ? t("system.disks.never") : t("system.disks.after", { time: formatDuration(m * 60) }),
        })),
      },
    ],
  };

  return (
    <AppSection title={t("system.disks.title")} description={t("system.disks.lead")}>
      <Loaded query={disks}>
        {(list) => (
          <Table>
            <thead>
              <tr>
                <Th>{t("system.disks.disk")}</Th>
                <Th>{t("system.disks.health")}</Th>
                <Th numeric>{t("system.disks.temperature")}</Th>
                <Th>{t("system.disks.spindown")}</Th>
                <Th className="w-0">
                  <span className="sr-only">{t("common.actions")}</span>
                </Th>
              </tr>
            </thead>
            <tbody>
              {list.map((d) => (
                <Tr key={d.devpath} data-disk={d.devpath.replace("/dev/", "")}>
                  <Td>
                    <code className="block text-[13px] text-fg">{d.devpath.replace("/dev/", "")}</code>
                    <span className="block text-xs text-subtle">
                      {d.model} · {formatBytes(d.size)} ·{" "}
                      {t(`system.disks.types.${d.type}`, {
                        defaultValue: d.type,
                      })}
                    </span>
                  </Td>
                  <Td>
                    <StatusBadge status={d.health === "PASSED" || d.health === "OK" ? "ok" : d.health === "UNKNOWN" ? "idle" : "crit"}>{d.health}</StatusBadge>
                  </Td>
                  <Td numeric>
                    <span className="inline-flex items-center gap-1.5">
                      <StatusDot status={temperatureStatus(d)} />
                      {d.temperature_c == null ? "—" : `${d.temperature_c} °C`}
                    </span>
                  </Td>
                  <Td>
                    {spinning(d) ? (
                      minutesOf(d) === 0 ? (
                        t("system.disks.never")
                      ) : (
                        t("system.disks.after", {
                          time: formatDuration(minutesOf(d) * 60),
                        })
                      )
                    ) : (
                      <span className="text-xs text-subtle">{t("system.disks.notSpinning")}</span>
                    )}
                  </Td>
                  <Td>
                    <span className="flex justify-end gap-1">
                      {d.by_id_link && (
                        <Button size="sm" onClick={() => setHistory(d)}>
                          {t("system.disks.history")}
                        </Button>
                      )}
                      {canWrite && spinning(d) && d.by_id_link && (
                        <Button size="sm" onClick={() => setEdit(d)} disabled={!spindown.data}>
                          {t("system.disks.setSpindown")}
                        </Button>
                      )}
                    </span>
                  </Td>
                </Tr>
              ))}
            </tbody>
          </Table>
        )}
      </Loaded>
      <p className="text-xs text-muted">{t("system.disks.scheduleNote")}</p>
      <Dialog open={edit !== null} onOpenChange={(o) => !o && setEdit(null)}>
        {edit && spindown.data && (
          <SaveDialog
            spec={spec}
            title={t("system.disks.spindownTitle", {
              name: edit.devpath.replace("/dev/", ""),
            })}
            initial={{ minutes: String(minutesOf(edit)) }}
            onClose={() => setEdit(null)}
            save={(v) => {
              const disks = [...spindown.data.disks.filter((x) => x.disk !== byId(edit)), { disk: byId(edit), minutes: Number(v.minutes) }].filter((x) => x.minutes > 0);
              return sys("/system/spindown", { disks }, "PUT");
            }}
          />
        )}
      </Dialog>
      {history && <SmartHistory disk={history} onClose={() => setHistory(null)} />}
    </AppSection>
  );
}

// ---- Maintenance ----

function useScheduleSpec(): FormSpec {
  const { t } = useTranslation();
  const days = [-1, 0, 1, 2, 3, 4, 5, 6];
  return {
    steps: [
      {
        id: "checks",
        title: t("system.schedule.stepChecks"),
        description: t("system.schedule.stepChecksLead"),
      },
      { id: "marks", title: t("system.schedule.stepMarks") },
    ],
    fields: [
      {
        key: "smart_short_weekday",
        level: "basic",
        kind: "select",
        step: "checks",
        label: t("system.schedule.short"),
        help: t("system.schedule.shortHelp"),
        default: "0",
        options: days.map((d) => ({
          value: String(d),
          label: d < 0 ? t("system.schedule.off") : t(`system.schedule.weekdays.${d}`),
        })),
      },
      {
        key: "smart_long_day",
        level: "basic",
        kind: "text",
        step: "checks",
        mono: true,
        label: t("system.schedule.long"),
        help: t("system.schedule.longHelp"),
        default: "1",
        validate: (v) => (intIn(v, 0, 28) ? undefined : t("system.schedule.longInvalid")),
      },
      {
        key: "scrub_days",
        level: "basic",
        kind: "text",
        step: "checks",
        mono: true,
        label: t("system.schedule.scrub"),
        help: t("system.schedule.scrubHelp"),
        default: "30",
        validate: (v) => (intIn(v, 0, 365) ? undefined : t("system.schedule.scrubInvalid")),
      },
      {
        key: "task_hour",
        level: "advanced",
        kind: "select",
        step: "checks",
        label: t("system.schedule.hour"),
        help: t("system.schedule.hourHelp"),
        default: "3",
        options: Array.from({ length: 24 }, (_, h) => ({
          value: String(h),
          label: `${String(h).padStart(2, "0")}:00`,
        })),
      },
      {
        key: "capacity_percent",
        level: "basic",
        kind: "text",
        step: "marks",
        mono: true,
        label: t("system.schedule.capacity"),
        help: t("system.schedule.capacityHelp"),
        default: "80",
        validate: (v) => (intIn(v, 50, 99) ? undefined : t("system.schedule.capacityInvalid")),
      },
      {
        key: "temperature_c",
        level: "advanced",
        kind: "text",
        step: "marks",
        mono: true,
        label: t("system.schedule.temperature"),
        help: t("system.schedule.temperatureHelp"),
        default: "0",
        validate: (v) => (v === "0" || intIn(v, 30, 120) ? undefined : t("system.schedule.temperatureInvalid")),
      },
      {
        key: "retention_days",
        level: "advanced",
        kind: "text",
        step: "marks",
        mono: true,
        label: t("system.schedule.retention"),
        help: t("system.schedule.retentionHelp"),
        default: "180",
        validate: (v) => (intIn(v, 7, 3650) ? undefined : t("system.schedule.retentionInvalid")),
      },
    ],
  };
}

function Maintenance() {
  const { t } = useTranslation();
  const settings = useSettings();
  const retention = useRetention();
  const canWrite = useCan("system.write");
  const spec = useScheduleSpec();
  const [edit, setEdit] = useState(false);
  const weekday = (d: number) => (d < 0 ? t("system.schedule.off") : t(`system.schedule.weekdays.${d}`));

  return (
    <AppSection
      title={t("system.schedule.title")}
      description={t("system.schedule.lead")}
      action={
        canWrite && (
          <Button variant="primary" onClick={() => setEdit(true)} disabled={!settings.data || !retention.data}>
            <Pencil />
            {t("system.schedule.change")}
          </Button>
        )
      }
    >
      <Loaded query={settings}>
        {(s) => (
          <Card>
            <DetailList
              items={[
                {
                  label: t("system.schedule.short"),
                  value: weekday(s.smart_short_weekday),
                },
                {
                  label: t("system.schedule.long"),
                  value:
                    s.smart_long_day === 0
                      ? t("system.schedule.off")
                      : t("system.schedule.dayOfMonth", {
                          day: s.smart_long_day,
                        }),
                },
                {
                  label: t("system.schedule.scrub"),
                  value: s.scrub_days === 0 ? t("system.schedule.off") : t("system.schedule.everyDays", { count: s.scrub_days }),
                },
                {
                  label: t("system.schedule.hour"),
                  value: `${String(s.task_hour).padStart(2, "0")}:00`,
                },
                {
                  label: t("system.schedule.capacity"),
                  value: `${s.capacity_percent} %`,
                },
                {
                  label: t("system.schedule.temperature"),
                  value: s.temperature_c === 0 ? t("system.schedule.perSensor") : `${s.temperature_c} °C`,
                },
                {
                  label: t("system.schedule.retention"),
                  value: retention.data
                    ? t("system.schedule.days", {
                        count: retention.data.retention_days,
                      })
                    : "—",
                },
              ]}
            />
          </Card>
        )}
      </Loaded>
      <Dialog open={edit} onOpenChange={setEdit}>
        {edit && settings.data && retention.data && (
          <SaveDialog
            spec={spec}
            title={t("system.schedule.change")}
            initial={{
              smart_short_weekday: String(settings.data.smart_short_weekday),
              smart_long_day: String(settings.data.smart_long_day),
              scrub_days: String(settings.data.scrub_days),
              task_hour: String(settings.data.task_hour),
              capacity_percent: String(settings.data.capacity_percent),
              temperature_c: String(settings.data.temperature_c),
              retention_days: String(retention.data.retention_days),
            }}
            onClose={() => setEdit(false)}
            save={async (v) => {
              const n = (k: string) => Number(v[k]);
              // The document is replaced whole: the per-pool scrub days and the release URL are kept as they are.
              await sys(
                "/modules/system/settings",
                {
                  ...settings.data,
                  smart_short_weekday: n("smart_short_weekday"),
                  smart_long_day: n("smart_long_day"),
                  scrub_days: n("scrub_days"),
                  task_hour: n("task_hour"),
                  capacity_percent: n("capacity_percent"),
                  temperature_c: n("temperature_c"),
                },
                "PUT",
              );
              if (n("retention_days") !== retention.data.retention_days) await sys("/modules/logs/settings", { retention_days: n("retention_days") }, "PUT");
            }}
          />
        )}
      </Dialog>
    </AppSection>
  );
}

// ---- Updates ----

function Updates() {
  const { t } = useTranslation();
  const update = useUpdate();
  const settings = useSettings();
  const canWrite = useCan("system.write");
  const [edit, setEdit] = useState(false);
  const spec: FormSpec = {
    fields: [
      {
        key: "release_url",
        level: "basic",
        kind: "text",
        mono: true,
        label: t("system.update.url"),
        help: t("system.update.urlHelp"),
        example: "https://example.com/ananas/latest.json",
        default: "",
        validate: (v) => (v === "" || /^https:\/\/[^\s/@]+(\/\S*)?$/.test(String(v)) ? undefined : t("system.update.urlInvalid")),
      },
    ],
  };
  return (
    <AppSection
      title={t("system.update.title")}
      description={t("system.update.lead")}
      action={
        canWrite && (
          <Button onClick={() => setEdit(true)} disabled={!settings.data}>
            <Pencil />
            {t("system.update.change")}
          </Button>
        )
      }
    >
      <Loaded query={update}>
        {(u) => (
          <>
            {!u.enabled ? (
              <Banner status="info" title={t("system.update.off")} />
            ) : u.error ? (
              <Banner status="warn" title={t("system.update.failed")}>
                {u.error}
              </Banner>
            ) : u.available ? (
              <Banner
                status="info"
                title={t("system.update.available", { version: u.latest })}
                action={
                  u.url && (
                    <Button asChild size="sm" variant="primary">
                      <a href={u.url} target="_blank" rel="noreferrer noopener">
                        {t("system.update.open")}
                      </a>
                    </Button>
                  )
                }
              >
                {u.notes && <p className="whitespace-pre-line">{u.notes}</p>}
              </Banner>
            ) : (
              <Banner status="ok" title={t("system.update.current")} />
            )}
            <Card>
              <DetailList
                items={[
                  {
                    label: t("system.update.installed"),
                    value: u.current,
                    mono: true,
                  },
                  {
                    label: t("system.update.latest"),
                    value: u.latest || "—",
                    mono: true,
                  },
                  {
                    label: t("system.update.checked"),
                    value: u.checked_at > 0 ? relativeTime(unix(u.checked_at)) : t("system.never"),
                  },
                ]}
              />
            </Card>
            <p className="text-xs text-muted">{t("system.update.how")}</p>
          </>
        )}
      </Loaded>
      <Dialog open={edit} onOpenChange={setEdit}>
        {edit && settings.data && (
          <SaveDialog
            spec={spec}
            title={t("system.update.change")}
            initial={{ release_url: settings.data.release_url }}
            onClose={() => setEdit(false)}
            save={(v) => sys("/modules/system/settings", { ...settings.data, release_url: String(v.release_url).trim() }, "PUT")}
          />
        )}
      </Dialog>
    </AppSection>
  );
}

// ---- Configuration drift ----

function Configuration() {
  const { t } = useTranslation();
  const drift = useDrift();
  const canWrite = useCan("system.write");
  const [busy, setBusy] = useState<"check" | "apply">();
  const [confirm, setConfirm] = useState(false);

  const check = async () => {
    setBusy("check");
    try {
      await sys("/system/drift/check");
    } catch (e) {
      reportError(e);
    } finally {
      setBusy(undefined);
    }
  };

  return (
    <AppSection
      title={t("system.drift.title")}
      description={t("system.drift.lead")}
      action={
        canWrite && (
          <>
            <Button loading={busy === "check"} onClick={() => void check()}>
              <RefreshCw />
              {t("system.drift.check")}
            </Button>
            <Button variant={drift.data?.files.length ? "primary" : "secondary"} loading={busy === "apply"} onClick={() => setConfirm(true)}>
              {t("system.drift.reapply")}
            </Button>
          </>
        )
      }
    >
      <Loaded query={drift}>
        {(d) => (
          <>
            {d.error && (
              <Banner status="warn" title={t("system.drift.failed")}>
                {d.error}
              </Banner>
            )}
            {d.checked_at === 0 ? (
              <Banner status="info" title={t("system.drift.never")} />
            ) : d.files.length === 0 ? (
              <Banner status="ok" title={t("system.drift.clean")} />
            ) : (
              <Banner status="warn" title={t("system.drift.changed", { count: d.files.length })}>
                <ul className="mt-1 font-mono text-xs">
                  {d.files.map((f) => (
                    <li key={f}>{f}</li>
                  ))}
                </ul>
              </Banner>
            )}
            {d.checked_at > 0 && (
              <p className="text-xs text-muted">
                {t("system.drift.checked", {
                  when: relativeTime(unix(d.checked_at)),
                })}
              </p>
            )}
          </>
        )}
      </Loaded>
      <ConfirmDialog
        open={confirm}
        onOpenChange={setConfirm}
        title={t("system.drift.reapplyTitle")}
        confirmLabel={t("system.drift.reapply")}
        onConfirm={async () => {
          setBusy("apply");
          try {
            await sys("/system/reapply");
            toast({ tone: "ok", title: t("system.drift.reapplied") });
          } catch (e) {
            reportError(e);
            throw e;
          } finally {
            setBusy(undefined);
          }
        }}
      >
        {t("system.drift.reapplyBody")}
      </ConfirmDialog>
    </AppSection>
  );
}

// ---- Support ----

function Support() {
  const { t } = useTranslation();
  const [busy, setBusy] = useState(false);
  const save = async () => {
    setBusy(true);
    try {
      // A fresh confirmation is asked by request() when the server wants one.
      await download("/system/support-bundle", "ananas-support.tar.gz");
      toast({ tone: "ok", title: t("system.support.done") });
    } catch (e) {
      reportError(e);
    } finally {
      setBusy(false);
    }
  };
  return (
    <AppSection title={t("system.support.title")} description={t("system.support.lead")}>
      <Card>
        <div className="flex flex-col gap-3 text-[13px] text-fg">
          <p>{t("system.support.contains")}</p>
          <p className="text-muted">{t("system.support.redacted")}</p>
          <Button variant="primary" className="self-start" loading={busy} onClick={() => void save()}>
            <Download />
            {t("system.support.download")}
          </Button>
        </div>
      </Card>
    </AppSection>
  );
}

// ---- Restore ----

function Restore() {
  const { t } = useTranslation();
  const canCloud = useCan("cloudsync.read");
  const backup = useQuery({
    queryKey: ["cloudsync", "backup"],
    queryFn: () => api<Backup>("/cloudsync/backup"),
    enabled: canCloud,
  });
  const latest = backup.data?.backups[0]?.name;
  const source = latest ? `host:${latest}` : "host:latest";
  const steps = [
    {
      title: t("system.restore.step1"),
      command: "pct exec <vmid> -- systemctl stop ananas-api",
    },
    {
      title: t("system.restore.step2"),
      command: `pct exec <vmid> -- /opt/ananas/bin/ananas-api restore -force ${source}`,
    },
    {
      title: t("system.restore.step3"),
      command: "pct exec <vmid> -- systemctl start ananas-api",
    },
  ];
  return (
    <AppSection title={t("system.restore.title")} description={t("system.restore.lead")}>
      <Banner status="warn" title={t("system.restore.warn")} />
      <ol className="flex flex-col gap-3">
        {steps.map((s, i) => (
          <li key={i} className="flex flex-col gap-1.5">
            <span className="text-[13px] font-medium text-fg">
              {i + 1}. {s.title}
            </span>
            <code className="block overflow-x-auto rounded-md bg-sunken px-3 py-2 font-mono text-xs whitespace-pre text-fg">{s.command}</code>
          </li>
        ))}
      </ol>
      <p className="text-xs text-muted">{t("system.restore.notes")}</p>
      {canCloud && (
        <Loaded query={backup}>
          {(b) =>
            b.backups.length === 0 ? (
              <p className="text-[13px] text-muted">{b.configured ? t("system.restore.none") : t("system.restore.noPassphrase")}</p>
            ) : (
              <Table>
                <thead>
                  <tr>
                    <Th>{t("system.restore.name")}</Th>
                    <Th numeric>{t("system.restore.size")}</Th>
                    <Th>{t("system.restore.copies")}</Th>
                  </tr>
                </thead>
                <tbody>
                  {b.backups.map((x) => (
                    <Tr key={x.name}>
                      <Td mono className="whitespace-normal break-all">
                        {x.name}
                        <span className="block font-sans text-xs text-subtle">{relativeTime(x.time)}</span>
                      </Td>
                      <Td numeric>{formatBytes(x.size)}</Td>
                      <Td className="whitespace-normal">{x.copies.join(", ")}</Td>
                    </Tr>
                  ))}
                </tbody>
              </Table>
            )
          }
        </Loaded>
      )}
    </AppSection>
  );
}

/** System → Setup: the setup assistant of closed by an administrator, comes back from here. */
function Setup() {
  const { t } = useTranslation();
  return (
    <AppSection title={t("assistant.sectionTitle")} description={t("assistant.sectionLead")}>
      <ReopenAssistant />
    </AppSection>
  );
}

// ---- About ----

type About = paths["/system/about"]["get"]["responses"]["200"]["content"]["application/json"];

/** System → About: versions, the licence, where the source is (AGPL-3.0 section 13), the
 * non-affiliation sentence and the third-party notices of everything this build ships. */
function AboutSection() {
  const { t } = useTranslation();
  const about = useQuery({ queryKey: ["sys", "about"], queryFn: () => api<About>("/system/about") });
  const [open, setOpen] = useState(false);
  const notices = useQuery({
    queryKey: ["sys", "notices"],
    queryFn: async () => (await request("/system/notices")).text(),
    enabled: open,
    staleTime: Infinity,
  });
  return (
    <AppSection title={t("system.about.title")} description={t("system.about.lead")}>
      <Loaded query={about}>
        {(a) => (
          <Card>
            <div className="flex flex-col gap-4 text-[13px] text-fg">
              <DetailList
                items={[
                  { label: t("system.about.version"), value: a.version, mono: true },
                  { label: t("system.about.agent"), value: a.agent_version || t("system.about.agentUnknown"), mono: true },
                  { label: t("system.about.edition"), value: a.edition },
                  { label: t("system.about.licence"), value: a.licence, mono: true },
                  {
                    label: t("system.about.source"),
                    value: (
                      <a className="text-accent underline-offset-2 hover:underline" href={a.source_url} target="_blank" rel="noreferrer noopener">
                        {a.source_url}
                      </a>
                    ),
                  },
                ]}
              />
              <p className="text-muted">{t("system.about.sourceLead")}</p>
              <p>{a.affiliation}</p>
              <Button className="self-start" onClick={() => setOpen(true)}>
                <ScrollText />
                {t("system.about.notices")}
              </Button>
            </div>
          </Card>
        )}
      </Loaded>
      <Dialog open={open} onOpenChange={setOpen}>
        <DialogContent size="lg" title={t("system.about.notices")} description={t("system.about.noticesLead")}>
          <Loaded query={notices}>
            {(text) => (
              <pre
                tabIndex={0}
                aria-label={t("system.about.notices")}
                className="max-h-[60dvh] overflow-auto rounded-md bg-sunken px-3 py-2 font-mono text-xs whitespace-pre-wrap text-fg"
              >
                {text}
              </pre>
            )}
          </Loaded>
        </DialogContent>
      </Dialog>
    </AppSection>
  );
}

// A section an edition adds (ext/edition.ts) is "ext:<id>".
type Section = `ext:${string}` | "power" | "network" | "certificate" | "disks" | "maintenance" | "updates" | "drift" | "support" | "restore" | "setup" | "about";

export default function System() {
  const { t } = useTranslation();
  const [section, setSection] = useState<Section>("power");
  // Another app may open a section (the account panel opens Certificate to set the interface name).
  const [intent, takeIntent] = useAppIntent<Section>("system");
  useEffect(() => {
    if (!intent) return;
    setSection(intent);
    takeIntent();
  }, [intent, takeIntent]);
  const canNet = useCan("network.read");
  // The support bundle is for administrators only.
  const canSupport = useCan("system.write");
  const caps = useSession().data?.user.capabilities ?? [];
  const extra = edition.systemSections.filter((s) => caps.includes(s.capability));
  const added = extra.find((s) => `ext:${s.id}` === section);
  const Body = added?.component ?? {
    power: Power,
    network: Network,
    certificate: Certificate,
    disks: Disks,
    maintenance: Maintenance,
    updates: Updates,
    drift: Configuration,
    support: Support,
    restore: Restore,
    setup: Setup,
    about: AboutSection,
  }[section as Exclude<Section, `ext:${string}`>] ?? Power;
  return (
    <AppSections
      label={t("system.sections")}
      value={section}
      onChange={setSection}
      sections={[
        { id: "power", label: t("system.ups.title"), icon: BatteryCharging },
        ...(canNet
          ? [
              { id: "network" as const, label: t("system.network.title"), icon: NetworkIcon },
              { id: "certificate" as const, label: t("system.cert.title"), icon: ShieldCheck },
            ]
          : []),
        ...extra.map((s) => ({ id: `ext:${s.id}` as const, label: t(s.labelKey), icon: s.icon })),
        { id: "disks", label: t("system.disks.title"), icon: HardDrive },
        {
          id: "maintenance",
          label: t("system.schedule.title"),
          icon: CalendarClock,
        },
        { id: "updates", label: t("system.update.title"), icon: Rocket },
        { id: "drift", label: t("system.drift.title"), icon: FileWarning },
        ...(canSupport ? [{ id: "support" as const, label: t("system.support.title"), icon: Wrench }] : []),
        { id: "restore", label: t("system.restore.title"), icon: LifeBuoy },
        ...(canSupport ? [{ id: "setup" as const, label: t("assistant.sectionTitle"), icon: Wand2 }] : []),
        { id: "about", label: t("system.about.title"), icon: Info },
      ]}
    >
      <Body />
    </AppSections>
  );
}
