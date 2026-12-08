// SPDX-License-Identifier: AGPL-3.0-only

// What the Files app asks the backend (/api/v1/files/..., tag files of api/openapi.yaml) and the upload queue. Every
// path is relative to the share root; the host checks it with the NAS account of the user, so nothing
// here decides what a user may see.
import { useQuery } from "@tanstack/react-query";
import { useSyncExternalStore } from "react";

import { api, ApiError, queryClient, request, write, type Job } from "@/api/client";
import type { components } from "@/api/schema";

export type FileEntry = components["schemas"]["FileEntry"];

const base = (share: string) => `/files/${encodeURIComponent(share)}`;
const pathQuery = (path: string) => `path=${encodeURIComponent(path)}`;

export const join = (dir: string, name: string) => (dir ? `${dir}/${name}` : name);
export const parentOf = (path: string) => (path.includes("/") ? path.slice(0, path.lastIndexOf("/")) : "");
export const nameOf = (path: string) => path.slice(path.lastIndexOf("/") + 1);

/** Where a path lies: the live files, the user's recycle bin or a read-only snapshot. */
export type Area = "files" | "recycle" | "snapshot";

export const SNAPSHOTS = ".zfs/snapshot";
export const recycleOf = (user: string) => `.recycle/${user}`;

export function areaOf(path: string, user: string): Area {
  const bin = recycleOf(user);
  if (path === SNAPSHOTS || path.startsWith(`${SNAPSHOTS}/`)) return "snapshot";
  if (path === bin || path.startsWith(`${bin}/`)) return "recycle";
  return "files";
}

/** Where an item of the bin or of a snapshot came from: the path it is restored to. "" for the area roots. */
export function originalOf(path: string, user: string): string {
  const area = areaOf(path, user);
  if (area === "files") return path;
  const rest = path.slice((area === "recycle" ? recycleOf(user) : SNAPSHOTS).length + 1);
  return area === "snapshot" ? rest.slice(rest.indexOf("/") + 1 || rest.length) : rest;
}

// Folders anaNAS and Samba keep at the root of a share: reached from the sidebar, not shown among the files.
const internal = new Set([".recycle", ".ananas-upload", ".zfs"]);
export const visible = (dir: string, e: FileEntry) => dir !== "" || !internal.has(e.name);

export const useFileShares = () =>
  useQuery({ queryKey: ["files", "shares"], queryFn: async () => (await api<{ shares: { name: string }[] }>("/files/shares")).shares, retry: false, staleTime: 0 });

export const useFolder = (share: string | null, path: string) =>
  useQuery({
    queryKey: ["files", "list", share, path],
    queryFn: () => api<{ path: string; entries: FileEntry[]; truncated: boolean }>(`${base(share!)}/list?${pathQuery(path)}`),
    staleTime: 0, // files change over SMB too: read again whenever the folder is shown
    enabled: share !== null,
    retry: false,
  });

export const useSearch = (share: string | null, path: string, query: string) =>
  useQuery({
    queryKey: ["files", "search", share, path, query],
    queryFn: () => api<{ entries: FileEntry[]; truncated: boolean }>(`${base(share!)}/search?${pathQuery(path)}&query=${encodeURIComponent(query)}`),
    enabled: share !== null && query.length > 0,
    retry: false,
  });

/** The download address; `inline` asks for the types of to be shown rather than saved. */
export const downloadUrl = (share: string, path: string, inline = false) => `/api/v1${base(share)}/download?${pathQuery(path)}${inline ? "&inline=1" : ""}`;
/**
 * The thumbnail of an entry. The address names the version of the file (its size and time), so the browser keeps the
 * picture and asks again only when the file changes.
 */
export const thumbnailUrl = (share: string, path: string, size: number, entry: Pick<FileEntry, "size" | "mtime">) =>
  `/api/v1${base(share)}/thumbnail?${pathQuery(path)}&size=${size}&v=${entry.size.toString(36)}-${(Date.parse(entry.mtime) || 0).toString(36)}`;

/** The first bytes of a file as text, for the preview of text files: shown in a <pre>, never interpreted. */
export async function readHead(share: string, path: string, bytes = 256 * 1024): Promise<{ text: string; cut: boolean }> {
  const res = await request(`${base(share)}/download?${pathQuery(path)}`, { headers: { Range: `bytes=0-${bytes - 1}` } });
  const text = await res.text();
  return { text, cut: res.status === 206 && Number(res.headers.get("Content-Range")?.split("/")[1]) > bytes };
}

/** A change in the share; the folder lists are read again afterwards. */
export const filesAction = <T = { path: string }>(share: string, verb: string, body?: Record<string, unknown>) =>
  write<T>(`${base(share)}/${verb}`, { body: body ?? {} }, ["files"]);

/** Copy, archive and extract are jobs on the host; the job centre shows them and the Files app waits for the end. */
export const startJob = (share: string, verb: "copy" | "archive" | "extract", body: Record<string, unknown>) => filesAction<Job>(share, verb, body);

// ---- Uploads ----

export interface Upload {
  key: number;
  share: string;
  path: string;
  size: number;
  sent: number;
  state: "queued" | "running" | "done" | "failed" | "cancelled";
  error?: string;
}

// At most 64 MiB per request (the backend's limit); smaller chunks lose less when a connection drops.
const CHUNK = 32 * 1024 * 1024;

let uploads: Upload[] = [];
const files = new Map<number, { file: File; overwrite: boolean; abort?: AbortController }>();
const listeners = new Set<() => void>();
let nextKey = 1;
let pumping = false;

function update(key: number, patch: Partial<Upload>) {
  uploads = uploads.map((u) => (u.key === key ? { ...u, ...patch } : u));
  for (const l of listeners) l();
}

export function useUploads(): Upload[] {
  return useSyncExternalStore(
    (cb) => {
      listeners.add(cb);
      return () => listeners.delete(cb);
    },
    () => uploads,
  );
}

/** Queues files for a folder of a share; they go one after the other. */
export function enqueueUploads(share: string, dir: string, list: File[], overwrite: boolean) {
  for (const file of list) {
    const key = nextKey++;
    files.set(key, { file, overwrite });
    uploads = [...uploads, { key, share, path: join(dir, file.name), size: file.size, sent: 0, state: "queued" }];
  }
  for (const l of listeners) l();
  void pump();
}

export function cancelUpload(key: number) {
  const f = files.get(key);
  f?.abort?.abort();
  if (uploads.find((u) => u.key === key)?.state === "queued") update(key, { state: "cancelled" });
}

/** Takes the finished, failed and cancelled uploads off the list. */
export function clearUploads() {
  uploads = uploads.filter((u) => u.state === "queued" || u.state === "running");
  for (const l of listeners) l();
}

/**
 * The id of an upload is derived from the file and its target, so choosing the same file again after a reload or
 * a dropped connection continues where the host stopped instead of sending everything again.
 */
async function uploadId(share: string, path: string, file: File): Promise<string> {
  const source = `${share}\n${path}\n${file.size}\n${file.lastModified}`;
  if (crypto.subtle) {
    const digest = await crypto.subtle.digest("SHA-256", new TextEncoder().encode(source));
    return Array.from(new Uint8Array(digest).slice(0, 16), (b) => b.toString(16).padStart(2, "0")).join("");
  }
  return Array.from(crypto.getRandomValues(new Uint8Array(16)), (b) => b.toString(16).padStart(2, "0")).join("");
}

const pause = (ms: number) => new Promise((r) => setTimeout(r, ms));

async function send(u: Upload, file: File, overwrite: boolean, signal: AbortSignal) {
  const id = await uploadId(u.share, u.path, file);
  const at = `${base(u.share)}/uploads/${id}`;
  let failures = 0;
  for (;;) {
    try {
      // Where the host is: after a drop, a reload or a second choice of the same file.
      let offset = (await api<{ size: number }>(at)).size;
      if (offset > file.size) offset = 0; // never happens with the same file; start again rather than fail
      update(u.key, { sent: offset });
      do {
        const end = Math.min(offset + CHUNK, file.size);
        const final = end === file.size;
        const q = `?path=${encodeURIComponent(u.path)}&offset=${offset}&final=${final}${final && overwrite ? "&overwrite=true" : ""}`;
        await request(`${at}${q}`, { method: "PUT", headers: { "Content-Type": "application/octet-stream" }, body: file.slice(offset, end), signal });
        offset = end;
        failures = 0;
        update(u.key, { sent: offset });
      } while (offset < file.size);
      return;
    } catch (e) {
      if (signal.aborted) throw e;
      // A refusal is final; a connection or host problem is tried again a few times, from where the host is.
      const retry = !(e instanceof ApiError) || e.status === 0 || e.status >= 500;
      if (!retry || ++failures > 5) throw e;
      await pause(1000 * 2 ** failures);
    }
  }
}

async function pump() {
  if (pumping) return;
  pumping = true;
  try {
    for (let u = uploads.find((x) => x.state === "queued"); u; u = uploads.find((x) => x.state === "queued")) {
      const f = files.get(u.key)!;
      f.abort = new AbortController();
      update(u.key, { state: "running" });
      try {
        await send(u, f.file, f.overwrite, f.abort.signal);
        update(u.key, { state: "done", sent: u.size });
      } catch (e) {
        if (f.abort.signal.aborted) update(u.key, { state: "cancelled" });
        else update(u.key, { state: "failed", error: e instanceof ApiError ? e.code : "network" });
      } finally {
        files.delete(u.key);
      }
      void queryClient.invalidateQueries({ queryKey: ["files", "list", u.share] });
    }
  } finally {
    pumping = false;
  }
}
