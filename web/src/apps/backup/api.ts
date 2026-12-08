// SPDX-License-Identifier: AGPL-3.0-only

// What the Backup app asks the backend (/api/v1/backup/ios/..., tag backup of api/openapi.yaml). A backup or a
// restore is a job; the device row carries how its last one ended. A backup password is sent once, in the body
// of the one request that needs it, and is never kept: no mutation cache (writes are plain calls), no query key,
// no storage and no message (see password.ts).
import { useQuery } from "@tanstack/react-query";

import { api, ApiError, queryClient, write, type Job } from "@/api/client";
import type { components, paths } from "@/api/schema";
import i18n from "@/i18n";

export type Device = components["schemas"]["IOSDevice"];
export type Version = components["schemas"]["IOSVersion"];
export type DeviceList = paths["/backup/ios/devices"]["get"]["responses"]["200"]["content"]["application/json"];
export type VersionList = paths["/backup/ios/devices/{udid}/versions"]["get"]["responses"]["200"]["content"]["application/json"];
export type PairState = { udid: string; state: "paired" | "pending" | "denied"; message?: string };
export type RestoreOptions = { system: boolean; settings: boolean; remove: boolean; skip_apps: boolean; reboot: boolean };

const KEYS = ["backup"];

/** A backup or a restore of the device is under way. */
export const working = (d: Device) => d.last_state === "starting" || d.last_state === "running";

/** The devices, read again while the app is open (faster while one of them works). */
export const useDevices = () =>
  useQuery({
    queryKey: ["backup", "devices"],
    queryFn: () => api<DeviceList>("/backup/ios/devices"),
    refetchInterval: (q) => (q.state.data?.devices.some(working) ? 2000 : 8000),
  });

/** Asks the host to list the devices now instead of reusing its last list. */
export async function lookAgain() {
  const fresh = await api<DeviceList>("/backup/ios/devices?refresh=true");
  queryClient.setQueryData(["backup", "devices"], fresh);
}

export const useVersions = (udid: string | null) =>
  useQuery({
    queryKey: ["backup", "versions", udid],
    queryFn: () => api<VersionList>(`/backup/ios/devices/${encodeURIComponent(udid!)}/versions`),
    enabled: udid !== null,
    // Versions also change outside this app (the retention, another administrator, a snapshot taken by hand):
    // every view that shows them asks again.
    staleTime: 0,
  });

const path = (udid: string, rest = "") => `/backup/ios/devices/${encodeURIComponent(udid)}${rest}`;

/** A change of a device; the devices and versions are read again afterwards. */
export const change = <T = void>(udid: string, rest: string, body?: unknown, method?: string) => write<T>(path(udid, rest), { method, body: body ?? {} }, KEYS);

export const saveSettings = (udid: string, s: { pool: string; keep: number; stale_days: number }) => change<Device>(udid, "", s, "PUT");
export const forget = (udid: string) => change(udid, "", undefined, "DELETE");
export const startPair = (udid: string) => change<PairState>(udid, "/pair");
export const pairStatus = (udid: string) => api<{ udid: string; paired: boolean }>(path(udid, "/pair"));
export const startBackup = (udid: string, full: boolean) => change<Job>(udid, "/backup", { full });
export const stop = (udid: string) => change(udid, "/stop");

/** The password goes in this body only; the caller drops its copy whatever the answer. */
export const setEncryption = (udid: string, enabled: boolean, password: string) =>
  change<{ udid: string; encryption: "on" | "off" }>(udid, "/encryption", { enabled, password }, "PUT");

export const startRestore = (udid: string, body: { version: string; confirm_name: string; password?: string } & RestoreOptions) => change<Job>(udid, "/restore", body);

/** The name the user types to confirm a restore: the device name, or its UDID when it has none. */
export const confirmName = (d: Device) => d.name || d.udid;

/** What a failed request of this app says: the backup meaning of a code first, then the general one. */
export function backupError(error: unknown): string {
  const code = error instanceof ApiError ? error.code : "internal";
  const seconds = error instanceof ApiError ? (error.retryAfter ?? 60) : 60;
  return i18n.t([`backup.errors.${code}`, `errors.${code}`, "errors.internal"], { seconds });
}

/** A version's date from its snapshot time (Unix seconds). */
export const versionDate = (v: Version) => new Date(v.created * 1000);
