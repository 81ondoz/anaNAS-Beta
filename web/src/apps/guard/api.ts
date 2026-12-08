// SPDX-License-Identifier: AGPL-3.0-only

// What the Protection app asks the backend (/api/v1/guard/..., tag guard of api/openapi.yaml). Detection and the
// block run on the host; the backend keeps the rules as desired state and shows what the host reports.
// Every change below needs `guard.write`, and the backend asks for a fresh confirmation: request() opens
// that dialog and sends again.
import { useQuery } from "@tanstack/react-query";

import { api, write, type Job } from "@/api/client";
import type { components } from "@/api/schema";
import i18n from "@/i18n";

type S = components["schemas"];
export type GuardState = S["GuardState"];
export type GuardRules = S["GuardRules"];
export type GuardWorm = S["GuardWorm"];
export type GuardIncident = S["GuardIncident"];
export type GuardEvent = S["GuardEvent"];
export type GuardHost = S["GuardHost"];
export type GuardDataset = S["GuardDataset"];
export type GuardChange = S["GuardChange"];
export type Changes = { snapshot: string; dataset: string; share: string | null; changes: GuardChange[]; truncated: boolean };
export type Release = { incident: string; account_enabled: boolean; interface_user_enabled: boolean; holds_released: string[] };

const KEYS = ["guard"];

export const useGuard = () =>
  useQuery({
    queryKey: ["guard", "state"],
    queryFn: () => api<GuardState>("/guard"),
    // An incident is the one thing that must show quickly; the host is read again every few seconds.
    refetchInterval: (q) => (q.state.data?.host?.incidents.some((i) => i.active) ? 5000 : 15_000),
  });

export const useGuardEvents = () =>
  useQuery({
    queryKey: ["guard", "events"],
    queryFn: async () => (await api<{ events: GuardEvent[] }>("/guard/events?limit=1000")).events,
    refetchInterval: 15_000,
  });

export const useChanges = (snapshot: string | null) =>
  useQuery({
    queryKey: ["guard", "changes", snapshot],
    queryFn: () => api<Changes>(`/guard/restore/changes?snapshot=${encodeURIComponent(snapshot!)}`),
    enabled: !!snapshot,
    staleTime: Infinity,
  });

/** Replaces the whole rules; the answer is the new state, with `applied` saying whether the host took them. */
export const saveRules = (rules: GuardRules) => write<GuardState>("/guard/rules", { method: "PUT", body: rules }, KEYS);
export const applyRules = () => write<S["GuardApplied"]>("/guard/apply", { body: {} }, KEYS);
export const release = (id: string, body: { confirm_account: string; enable_account: boolean; release_holds: boolean }) =>
  write<Release>(`/guard/incidents/${encodeURIComponent(id)}/release`, { body }, KEYS);
export const lockDataset = (dataset: string, until: string) => write<{ dataset: string; lock_until: string }>("/guard/locks", { body: { dataset, until } }, [...KEYS, "datasets"]);
export const restore = (snapshot: string, paths: string[]) => write<Job>("/guard/restore", { body: { snapshot, paths } }, KEYS);

/** Date and time in the language of the interface. */
export const when = (t: string | null | undefined) =>
  t ? new Date(t).toLocaleString(i18n.language, { dateStyle: "medium", timeStyle: "short" }) : "";
export const day = (t: string) => new Date(t).toLocaleDateString(i18n.language, { dateStyle: "medium", timeZone: "UTC" });

/** Grace periods are kept in seconds; the interface writes them in the largest unit that divides them. */
export const graceUnits = [
  { id: "minutes", seconds: 60 },
  { id: "hours", seconds: 3600 },
  { id: "days", seconds: 86400 },
  { id: "years", seconds: 31536000 },
] as const;
export type GraceUnit = (typeof graceUnits)[number]["id"];

export function splitGrace(seconds: number): { value: number; unit: GraceUnit } {
  for (const u of [...graceUnits].reverse()) if (seconds % u.seconds === 0) return { value: seconds / u.seconds, unit: u.id };
  return { value: Math.max(1, Math.round(seconds / 60)), unit: "minutes" };
}

export function formatGrace(seconds: number): string {
  const { value, unit } = splitGrace(seconds);
  return i18n.t(`guard.worm.unit.${unit}`, { count: value });
}

/** Lines of a text area as a list: trimmed, empty ones and repeats dropped. */
export const lines = (v: string) => [...new Set(v.split(/[\n,]/).map((s) => s.trim()).filter(Boolean))];

/** The snapshots an incident holds, the one before the first suspicious change first: that is the one to restore from. */
export const restorePoints = (incidents: GuardIncident[]) =>
  incidents.flatMap((i) => [...i.holds].sort((a, b) => Number(a.fresh) - Number(b.fresh)).map((h) => ({ ...h, incident: i })));
