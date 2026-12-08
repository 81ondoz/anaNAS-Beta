// SPDX-License-Identifier: AGPL-3.0-only

// What the Cloud app asks the backend (/api/v1/cloudsync/..., tag cloudsync of api/openapi.yaml). Credentials go to
// the host only and are never read back; every run is a job, followed like the jobs of the Files app.
import { useQuery } from "@tanstack/react-query";

import { api, write, type Job } from "@/api/client";
import type { components } from "@/api/schema";

export type Remote = components["schemas"]["CloudRemote"];
export type Task = components["schemas"]["CloudTask"];
export type TaskSpec = components["schemas"]["CloudTaskSpec"];
export type Credentials = components["schemas"]["CloudCredentials"];
export type SignIn = { id: string; state: "ready" | "pending_code"; question?: string };
export type Backup = {
  configured: boolean;
  last_name: string;
  last_at: number;
  last_error: string;
  last_upload: string;
  recovery_remotes: string[];
  backups: { name: string; size: number; time: string; copies: string[] }[];
};
/** What a cloud job reports when it ends (dry run: `preview`). */
export type RunResult = { preview?: { action: string; path: string }[]; conflicts?: number; transfers?: number; deletes?: number };

const KEYS = ["cloudsync"];

export const useRemotes = () => useQuery({ queryKey: ["cloudsync", "remotes"], queryFn: async () => (await api<{ remotes: Remote[] }>("/cloudsync/remotes")).remotes });
export const useTasks = () =>
  useQuery({
    queryKey: ["cloudsync", "tasks"],
    queryFn: async () => (await api<{ tasks: Task[] }>("/cloudsync/tasks")).tasks,
    // While a task runs its row follows the job closely; otherwise schedules are caught every few seconds.
    refetchInterval: (q) => (q.state.data?.some((t) => t.last_state === "running" || t.last_state === "queued") ? 2000 : 10_000),
  });
export const useBackup = (enabled = true) => useQuery({ queryKey: ["cloudsync", "backup"], queryFn: () => api<Backup>("/cloudsync/backup"), enabled });
export const useConflicts = (task: string) =>
  useQuery({
    queryKey: ["cloudsync", "conflicts", task],
    queryFn: async () => (await api<{ conflicts: { path: string; found_at: number }[] }>(`/cloudsync/tasks/${task}/conflicts`)).conflicts,
  });

/** A change under /cloudsync; the accounts, tasks and backup are read again afterwards. */
export const cloud = <T = void>(path: string, body?: unknown, method?: string) => write<T>(`/cloudsync${path}`, { method, body: body ?? {} }, KEYS);

export const startOAuth = (id: string, type: "onedrive" | "drive") =>
  cloud<{ remote: string; auth_url: string; redirect_prefix: string; expires_at: string }>("/remotes/oauth", { id, type });

/** A dry run, run or resync of a task: the job that does it. */
export const taskJob = (task: string, verb: "dryrun" | "run" | "resync", body?: unknown) => cloud<Job>(`/tasks/${task}/${verb}`, body);

/** An account id from its name: lower case, digits and dashes, starting with a letter (the CloudID pattern). */
export function slug(label: string): string {
  const s = label
    .normalize("NFKD")
    .toLowerCase()
    .replace(/[^a-z0-9]+/g, "-")
    .replace(/^[^a-z]+|-+$/g, "")
    .slice(0, 31)
    .replace(/-+$/, "");
  return s || "cloud";
}

export const idOk = (id: string) => /^[a-z][a-z0-9-]{0,30}$/.test(id);

/** Folders written as "A, B/C" in a field; the host gets the list. */
export const folderList = (v: string) =>
  v
    .split(",")
    .map((s) => s.trim().replace(/^\/+|\/+$/g, ""))
    .filter(Boolean);
