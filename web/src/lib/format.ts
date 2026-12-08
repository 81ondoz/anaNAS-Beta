// SPDX-License-Identifier: AGPL-3.0-only

import i18n from "@/i18n";

const units = ["B", "KiB", "MiB", "GiB", "TiB", "PiB"];

/** Splits a byte count into a number and a binary unit, so a caller can style them apart. */
export function bytesParts(bytes: number): { value: string; unit: string } {
  let v = Math.max(0, bytes);
  let u = 0;
  while (v >= 1024 && u < units.length - 1) {
    v /= 1024;
    u++;
  }
  const digits = u === 0 || v >= 100 ? 0 : v >= 10 ? 1 : 2;
  return { value: new Intl.NumberFormat(i18n.language, { maximumFractionDigits: digits }).format(v), unit: units[u]! };
}

export function formatBytes(bytes: number): string {
  const p = bytesParts(bytes);
  return `${p.value} ${p.unit}`;
}

export const formatRate = (bytesPerSec: number) => `${formatBytes(bytesPerSec)}/s`;

export const formatNumber = (n: number, digits = 0) => new Intl.NumberFormat(i18n.language, { maximumFractionDigits: digits }).format(n);

/** "3 d 4 h", "4 h 12 min", "12 min": the two largest units are enough for an uptime. */
export function formatDuration(seconds: number): string {
  const t = i18n.t.bind(i18n);
  const d = Math.floor(seconds / 86400);
  const h = Math.floor((seconds % 86400) / 3600);
  const m = Math.floor((seconds % 3600) / 60);
  if (d > 0) return `${d} ${t("units.day")} ${h} ${t("units.hour")}`;
  if (h > 0) return `${h} ${t("units.hour")} ${m} ${t("units.minute")}`;
  return `${m} ${t("units.minute")}`;
}

/** "3 minutes ago", "yesterday": for events, jobs and scrubs. */
export function relativeTime(when: Date | string | number): string {
  const diff = (new Date(when).getTime() - Date.now()) / 1000;
  const rtf = new Intl.RelativeTimeFormat(i18n.language, { numeric: "auto" });
  const steps: [Intl.RelativeTimeFormatUnit, number][] = [
    ["year", 31536000],
    ["month", 2592000],
    ["day", 86400],
    ["hour", 3600],
    ["minute", 60],
  ];
  for (const [unit, size] of steps) {
    if (Math.abs(diff) >= size) return rtf.format(Math.round(diff / size), unit);
  }
  return rtf.format(Math.round(diff), "second");
}

export const clockTime = (when: string | number) => new Date(when).toLocaleTimeString(i18n.language, { hour: "2-digit", minute: "2-digit", second: "2-digit" });

/** The message to show for a failed request: translated by error code, never the English text of the backend. */
export function errorMessage(error: unknown): string {
  const e = error as { code?: string; retryAfter?: number } | null;
  return i18n.t(`errors.${e?.code ?? "internal"}`, { defaultValue: i18n.t("errors.internal"), seconds: e?.retryAfter ?? 60 });
}
