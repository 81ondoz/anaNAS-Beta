// SPDX-License-Identifier: AGPL-3.0-only

// HTTP client of the anaNAS API (api/openapi.yaml). Types of the backend's own objects are generated into
// schema.d.ts ("npm run gen:api"); results the backend passes through from the agent are described here, from
// the schemas in agent/proto/ops/.
import { QueryClient, useQuery } from "@tanstack/react-query";

import type { components, paths } from "./schema";

type Schemas = components["schemas"];
export type Session = Schemas["Session"];
export type Job = Schemas["Job"];
export type JobLogLine = Schemas["JobLogLine"];
export type AppEvent = Schemas["Event"];
export type Disk = Schemas["Disk"];
export type SystemInfo = Omit<Schemas["SystemInfo"], "host"> & { host: HostInfo | null };

/** sys.info */
export interface HostInfo {
  hostname: string;
  kernel: string;
  os: { name: string; version: string };
  uptime_seconds: number;
  cpu: { model: string; logical_cpus: number };
  memory_total_bytes: number;
  zfs_version: string | null;
  pve_version: string | null;
  agent_version: string;
  nas_pools: string[];
  /** Since contract 1.11: the datasets the agent may work in, such as tank or rpool/nas. */
  nas_roots?: string[];
  system?: { root_fs: "zfs" | "lvm" | "other"; root_dataset: string | null };
}

/** sys.services.status */
export interface Service {
  name: string;
  unit: string;
  installed: boolean;
  active_state: string;
  sub_state: string;
  unit_file_state: string;
}

/** One node of a pool's layout: a group (mirror, raidz, replacing) or a leaf disk. */
export interface Vdev {
  name: string;
  /** mirror, raidz, disk, file, replacing, spare, log, ... */
  type: string;
  state: string;
  class: string;
  path: string | null;
  read_errors: number;
  write_errors: number;
  checksum_errors: number;
  children: Vdev[];
}

/** zfs.pool.status. ZFS words arrive in upper case: state ONLINE, scan.function SCRUB, scan.state SCANNING. */
export interface Pool {
  name: string;
  state: string;
  size_bytes: number;
  allocated_bytes: number;
  free_bytes: number;
  fragmentation_percent: number | null;
  capacity_percent: number | null;
  error_count: number;
  redundant: boolean;
  status: string | null;
  action: string | null;
  scan: {
    function: string;
    state: string;
    start_time: number | null;
    end_time: number | null;
    errors: number;
    examined_bytes: number;
    to_examine_bytes: number;
  } | null;
  vdevs: Vdev[];
}

/** Whether a scrub or a resilver is running now. Case is ignored: not every source of the status agrees on it. */
export const isScanning = (p: Pool) => p.scan?.state.toUpperCase() === "SCANNING";
export const isResilver = (p: Pool) => p.scan?.function.toUpperCase() === "RESILVER";

/** zfs.dataset.list */
export interface Dataset {
  name: string;
  pool: string;
  type: "filesystem" | "volume";
  used_bytes: number;
  available_bytes: number;
  referenced_bytes: number;
  mountpoint: string | null;
  mounted: boolean | null;
  compression: string;
  compress_ratio: number;
  record_size_bytes: number | null;
  quota_bytes: number | null;
  refquota_bytes: number | null;
  reservation_bytes: number | null;
  encryption: string;
  readonly: boolean;
  atime: string | null;
  origin: string | null;
  created: number;
}

/** What POST and PATCH /storage/datasets accept; a member left out is not changed. */
export interface DatasetProps {
  compression?: string;
  recordsize?: string;
  atime?: string;
  quota_bytes?: number;
  refquota_bytes?: number;
  reservation_bytes?: number;
}

/** zfs.snapshot.list */
export interface Snapshot {
  /** dataset@snapshot */
  name: string;
  dataset: string;
  snapshot: string;
  used_bytes: number;
  referenced_bytes: number;
  /** Unix seconds. */
  created: number;
  holds: number;
}

/** One entry of what zfs.disk.list found on a disk: the disk itself when it carries a signature, then its partitions. */
export interface DiskPart {
  dev: string;
  /** lsblk type: disk, part, lvm, raid1, crypt and so on. */
  type: string;
  size_bytes: number;
  /** ext4, zfs_member, LVM2_member, swap, ntfs... */
  fstype: string | null;
  /** The file system label; for zfs_member the name of the pool. */
  label: string | null;
  mountpoints: string[];
}

/** Why zfs.disk.wipe refuses a disk (since contract 1.11). */
export type WipeBlocker = "mounted" | "pool" | "lvm" | "raid" | "system" | "guest";

/** zfs.disk.list */
export interface FreeDisk {
  /** Name of the link in /dev/disk/by-id: the only way a disk is addressed in a request. */
  id: string;
  dev: string;
  size_bytes: number;
  model: string | null;
  serial: string | null;
  free: boolean;
  reason: "partitioned" | "filesystem" | "mounted" | "in_use" | "guest" | "system" | null;
  /** What is on the disk; older agents leave it out. */
  contents?: DiskPart[];
  /** Proxmox guests whose configuration names the disk. */
  guests?: number[];
  /** null when the disk can be wiped from the interface; undefined from an agent older than 1.11. */
  wipe_blocker?: WipeBlocker | null;
}

/** A disk that is not free but can be cleared for a pool. */
export const wipeable = (d: FreeDisk) => !d.free && d.wipe_blocker === null;

export type Policy = Schemas["Policy"];
export type Smart = Schemas["Smart"];
export type DestroyPreview = Schemas["DestroyPreview"];
export type RollbackPreview = Schemas["RollbackPreview"];
export type User = Schemas["User"];
export type Share = Schemas["Share"];
export type Principal = Schemas["Principal"];
export type SmbSession = Schemas["SMBSession"];
export type NfsExport = Schemas["NFSExport"];
export type NetModel = Schemas["NetModel"];
export type NetHost = Schemas["NetHostStatus"];
export type Certificate = Schemas["Certificate"];
export type Passkey = Schemas["Passkey"];
export type ApprovalDevice = Schemas["ApprovalDevice"];
export type Approval = Schemas["Approval"];
export type SetupAssistant = Schemas["SetupAssistant"];
export type Adoption = Schemas["Adoption"];
export type NetState = paths["/network"]["get"]["responses"]["200"]["content"]["application/json"];
export interface Group {
  name: string;
  members: string[];
}
/** An export found in another file on the host: shown, never changed. */
export interface ExternalExport {
  path: string;
  source: string;
  clients: { client: string; options: string[] }[];
}

/** sys.metrics.stream, after the backend removed the per-guest interfaces */
export interface MetricsSample {
  time: string;
  interval_ms: number;
  cpu: { usage_percent: number; iowait_percent: number };
  load: [number, number, number];
  memory: { total_bytes: number; available_bytes: number; swap_total_bytes: number; swap_free_bytes: number; arc_bytes: number | null };
  network: { interface: string; rx_bytes_per_sec: number; tx_bytes_per_sec: number }[];
  pools: { name: string; read_bytes_per_sec: number; written_bytes_per_sec: number; read_ops_per_sec: number; write_ops_per_sec: number }[];
}

export interface CapacitySample {
  pool: string;
  day: string;
  size_bytes: number;
  allocated_bytes: number;
}

/** What the interface remembers for a user; stored as one opaque object by the backend. */
export interface Prefs {
  language?: string;
  theme?: string;
  /** The open tabs of the workspace (shell/registry.tsx). */
  tabs?: unknown;
  /** The navigation folded to icons. */
  navCollapsed?: boolean;
  dashboard?: { order?: string[]; hidden?: string[] };
  /** ID of the newest event the user has seen in the notification centre. */
  seenEvent?: number;
  /** Guided (the default) or advanced forms. */
  formMode?: "guided" | "advanced";
  /** Files: list or grid. */
  filesView?: "list" | "grid";
}

/**
 * A failed request. `code` is what the interface translates (errors.<code>); 0/"network" means no answer.
 * `detail` is the backend's English message: shown only beside the translated code, where it carries what the
 * host says and no translation can (how to fix a failed domain join, say).
 */
export class ApiError extends Error {
  constructor(
    readonly status: number,
    readonly code: string,
    readonly retryAfter?: number,
    readonly detail?: string,
  ) {
    super(code);
  }
}

export const queryClient = new QueryClient({
  defaultOptions: {
    queries: {
      staleTime: 10_000,
      // Retrying cannot fix a refusal; a host that does not answer may be back in a moment.
      retry: (failures, error) => !(error instanceof ApiError && error.status >= 400 && error.status < 500) && failures < 2,
    },
  },
});

// The CSRF token lives in memory only: it comes with the session and goes with the page.
let csrf = "";

// ---- Fresh confirmation ----

// The shell registers the dialog that asks for the password or the code; null means nobody can ask (tests).
let askConfirmation: (() => Promise<boolean>) | null = null;
let asking: Promise<boolean> | null = null;

export function setConfirmationHandler(handler: (() => Promise<boolean>) | null) {
  askConfirmation = handler;
}

/** Asks once even when several requests are refused together; true when the user confirmed. */
function confirmAgain(): Promise<boolean> {
  if (!askConfirmation) return Promise.resolve(false);
  asking ??= askConfirmation().finally(() => (asking = null));
  return asking;
}

/** POST /auth/confirm: the password, or the current code when the account has a second factor. */
export const confirmIdentity = (secret: { password?: string; code?: string }) => api<{ confirmed_until: string }>("/auth/confirm", { body: secret });

async function failure(res: Response): Promise<ApiError> {
  const data: unknown = await res.json().catch(() => null);
  const body = (data as { error?: { code?: string; message?: string } } | null)?.error;
  const code = body?.code ?? "internal";
  // Invariant 11: this database never applied over a host with anaNAS state. The banners read the adoption state.
  if (res.status === 409 && code === "adoption_required") void queryClient.invalidateQueries({ queryKey: ["adoption"] });
  // The session ended (expired, or signed out elsewhere): every screen falls back to the sign-in.
  if (res.status === 401 && code === "unauthenticated") {
    csrf = "";
    queryClient.setQueryData(["session"], null);
  }
  return new ApiError(res.status, code, Number(res.headers.get("Retry-After")) || undefined, body?.message || undefined);
}

/**
 * One request with the session's CSRF token. A destructive action refused for want of a fresh confirmation asks
 * the user for it and is sent once more; a failure is thrown as ApiError. The caller reads the body.
 */
export async function request(path: string, init: RequestInit = {}): Promise<Response> {
  const method = init.method ?? "GET";
  for (let attempt = 0; ; attempt++) {
    const headers = new Headers(init.headers);
    if (method !== "GET" && csrf) headers.set("X-CSRF-Token", csrf);
    let res: Response;
    try {
      res = await fetch(`/api/v1${path}`, { ...init, method, headers, credentials: "same-origin" });
    } catch (e) {
      if (init.signal?.aborted) throw e;
      throw new ApiError(0, "network");
    }
    if (res.ok) return res;
    const err = await failure(res);
    if (err.code !== "confirmation_required" || attempt > 0 || !(await confirmAgain())) throw err;
  }
}

export async function api<T = void>(path: string, opts: { method?: string; body?: unknown } = {}): Promise<T> {
  const method = opts.method ?? (opts.body === undefined ? "GET" : "POST");
  const res = await request(path, {
    method,
    headers: opts.body === undefined ? undefined : { "Content-Type": "application/json" },
    body: opts.body === undefined ? undefined : JSON.stringify(opts.body),
  });
  return (await res.json().catch(() => null)) as T;
}

/** The current session, or null when nobody is signed in. */
export function useSession() {
  return useQuery({
    queryKey: ["session"],
    queryFn: async () => {
      try {
        const s = await api<Session>("/auth/session");
        csrf = s.csrf_token;
        return s;
      } catch (e) {
        if (e instanceof ApiError && e.status === 401) return null;
        throw e;
      }
    },
    staleTime: 5 * 60_000,
  });
}

/** Any of the sign-in requests that answer a Session: the password one, or a passkey. */
export async function signIn(path: string, body: unknown) {
  const s = await api<Session>(path, { body });
  csrf = s.csrf_token;
  queryClient.setQueryData(["session"], s);
}

/** `approval` is an approved id of POST /auth/approvals, in place of the code. */
export const login = (username: string, password: string, code: string, approval?: string) =>
  signIn("/auth/login", { username, password, code, ...(approval ? { approval } : {}) });

export async function logout() {
  await api("/auth/logout", { method: "POST" }).catch(() => undefined);
  csrf = "";
  queryClient.setQueryData(["session"], null);
  // Nothing of the previous user stays in memory. The session and setup entries stay: the screens watch them.
  queryClient.removeQueries({ predicate: (q) => q.queryKey[0] !== "session" && q.queryKey[0] !== "setup" });
}

export const useSetupNeeded = () =>
  useQuery({ queryKey: ["setup"], queryFn: async () => (await api<{ setup_needed: boolean }>("/setup/status")).setup_needed, staleTime: Infinity });

export const useSystemInfo = () => useQuery({ queryKey: ["system"], queryFn: () => api<SystemInfo>("/system/info"), refetchInterval: 30_000 });

export const useServices = () =>
  useQuery({ queryKey: ["services"], queryFn: async () => (await api<{ services: Service[] }>("/system/services")).services, refetchInterval: 30_000 });

/** A write: runs it, then reloads the lists it changed. A failure is thrown for the caller to report. */
export async function write<T = void>(path: string, opts: { method?: string; body?: unknown }, keys: string[]): Promise<T> {
  const result = await api<T>(path, { method: "POST", ...opts });
  await Promise.all(keys.map((k) => queryClient.invalidateQueries({ queryKey: [k] })));
  return result;
}

// A scrub or a resilver has no job: while one runs, the pool status is asked again every three seconds.
export const usePools = () =>
  useQuery({
    queryKey: ["pools"],
    queryFn: async () => (await api<{ pools: Pool[] }>("/storage/pools")).pools,
    refetchInterval: (q) => (q.state.data?.some(isScanning) ? 3000 : 30_000),
  });

export const useFreeDisks = () =>
  useQuery({ queryKey: ["free-disks"], queryFn: async () => (await api<{ disks: FreeDisk[] }>("/storage/free-disks")).disks });

export const useSmart = (disk: string | null) =>
  useQuery({ queryKey: ["smart", disk], queryFn: () => api<Smart>(`/storage/disks/smart?disk=${encodeURIComponent(disk!)}`), enabled: disk !== null, staleTime: 60_000 });

export const useDatasets = () =>
  useQuery({ queryKey: ["datasets"], queryFn: async () => (await api<{ datasets: Dataset[] }>("/storage/datasets")).datasets });

export const useSnapshots = (dataset: string | null, recursive: boolean) =>
  useQuery({
    queryKey: ["snapshots", dataset, recursive],
    queryFn: async () => (await api<{ snapshots: Snapshot[] }>(`/snapshots?dataset=${encodeURIComponent(dataset!)}&recursive=${recursive}`)).snapshots,
    enabled: dataset !== null,
    refetchInterval: 60_000, // the scheduler adds and removes snapshots on its own
  });

/** The setup assistant of refreshed whenever one of its steps may have changed. */
export const useAssistant = (on = true) => useQuery({ queryKey: ["assistant"], queryFn: () => api<SetupAssistant>("/setup/assistant"), enabled: on, staleTime: 30_000, refetchInterval: 30_000, retry: false });

/** Invariant 11: whether Samba, NFS and account writes wait for a restore or an adoption. */
/** `system.audit` (administrators only since): `on` false for the others. */
export const useAdoption = (on = true) =>
  useQuery({ queryKey: ["adoption"], queryFn: () => api<Adoption>("/system/adoption"), enabled: on, staleTime: 60_000, retry: false });

export const usePolicies = () =>
  useQuery({ queryKey: ["policies"], queryFn: async () => (await api<{ policies: Policy[] }>("/snapshots/policies")).policies });

// `users.read`: administrators only since so are the groups.
export const useUsers = () => useQuery({ queryKey: ["users"], queryFn: async () => (await api<{ users: User[] }>("/users")).users });

export const useGroups = () => useQuery({ queryKey: ["groups"], queryFn: async () => (await api<{ groups: Group[] }>("/groups")).groups });

export const useShares = () => useQuery({ queryKey: ["shares"], queryFn: async () => (await api<{ shares: Share[] }>("/shares")).shares });

export const useNfsExports = () => useQuery({ queryKey: ["nfs"], queryFn: () => api<{ exports: NfsExport[]; external: ExternalExport[] }>("/nfs/exports") });

/** The NAS networks (`network.read`); `on` false for users without it. */
export const useNetwork = (on = true) => useQuery({ queryKey: ["network"], queryFn: () => api<NetState>("/network"), enabled: on });

/** The networks a share or an export can be limited to: the static ones of the confirmed model. */
export const staticNetworks = (state?: NetState) => (state?.confirmed?.networks ?? []).filter((n) => !n.dhcp && !!n.address);

// Sessions come and go without the interface knowing: ask again every fifteen seconds. `shares.sessions`:
// administrators only since.
export const useSmbSessions = () =>
  useQuery({ queryKey: ["smb-sessions"], queryFn: async () => (await api<{ sessions: SmbSession[] }>("/shares/sessions")).sessions, refetchInterval: 15_000 });

// SMART wakes the disks: the backend caches for a minute, and the interface asks every five.
export const useDisks = () =>
  useQuery({ queryKey: ["disks"], queryFn: async () => (await api<{ disks: Disk[] }>("/storage/disks")).disks, refetchInterval: 5 * 60_000, staleTime: 60_000 });

export const usePoolHistory = () =>
  useQuery({
    queryKey: ["pool-history"],
    queryFn: async () => (await api<{ samples: CapacitySample[] }>("/storage/pools/history?days=90")).samples,
    staleTime: 60 * 60_000,
  });

// Jobs and events are loaded once and then kept current by the WebSocket (see live.ts).
export const useJobs = () => useQuery({ queryKey: ["jobs"], queryFn: async () => (await api<{ jobs: Job[] }>("/jobs?limit=50")).jobs, staleTime: Infinity });

export const useEvents = () =>
  useQuery({ queryKey: ["events"], queryFn: async () => (await api<{ events: AppEvent[] }>("/events?limit=50")).events, staleTime: Infinity });

// While the job runs it is also asked again every two seconds: a read sent just before the job ended can answer after
// the socket's final update and put "running" back, and nothing would correct it.
export const useJob = (id: string | null) =>
  useQuery({
    queryKey: ["job", id],
    queryFn: () => api<{ job: Job; logs: JobLogLine[] }>(`/jobs/${id}`),
    enabled: id !== null,
    refetchInterval: (q) => {
      const state = q.state.data?.job.state;
      return state === "queued" || state === "running" ? 2000 : false;
    },
  });

export const usePrefs = () =>
  useQuery({ queryKey: ["prefs"], queryFn: async () => (await api<{ preferences: Prefs }>("/me/preferences")).preferences, staleTime: Infinity });

let saveTimer: ReturnType<typeof setTimeout> | undefined;

/** Changes some preferences now and saves the whole object shortly after (changes in a burst are one request). */
export function setPrefs(patch: Partial<Prefs>) {
  const loaded = queryClient.getQueryData<Prefs>(["prefs"]);
  // Keys of earlier versions are dropped when the preferences are next saved (the desktop of kept `windows`).
  const { windows: _retired, ...kept } = { ...loaded, ...patch } as Prefs & { windows?: unknown };
  const next: Prefs = kept;
  queryClient.setQueryData(["prefs"], next);
  if (!loaded) return; // never overwrite stored preferences with a partial object before they were read
  clearTimeout(saveTimer);
  saveTimer = setTimeout(() => void api("/me/preferences", { method: "PUT", body: { preferences: next } }).catch(() => undefined), 600);
}

/** Saves what a GET answers as a file the browser downloads, under the name the server gives or `fallback`. */
export async function download(path: string, fallback: string) {
  const res = await request(path);
  const name = /filename="?([^";]+)"?/.exec(res.headers.get("Content-Disposition") ?? "")?.[1] ?? fallback;
  const url = URL.createObjectURL(await res.blob());
  const a = document.createElement("a");
  a.href = url;
  a.download = name;
  a.click();
  setTimeout(() => URL.revokeObjectURL(url), 10_000);
}
