// SPDX-License-Identifier: AGPL-3.0-only

// NAS roots: the agent works in a list of datasets, a whole pool (tank) or a dataset such as rpool/nas
// on a host with Proxmox installed on ZFS. A share, an export or a new dataset lives strictly inside a root; a root
// itself and the pool above it are never offered, nor the iPhone backup area <pool>/backup.
import { useSystemInfo, type Dataset } from "@/api/client";

/** The NAS roots of the agent; the pools themselves from an agent older than contract 1.11. */
export function useNasRoots(): string[] | undefined {
  const host = useSystemInfo().data?.host;
  if (!host) return undefined;
  return host.nas_roots ?? host.nas_pools;
}

/** A pool root, or a NAS root such as rpool/nas. With the roots unknown only a pool root counts. */
export const isRoot = (name: string, roots?: string[]) => !name.includes("/") || (roots?.includes(name) ?? false);

/** Strictly below a NAS root. */
export const insideRoot = (name: string, roots?: string[]) => (roots?.length ? roots.some((r) => name.startsWith(`${r}/`)) : name.includes("/"));

const backupArea = /^[^/]+\/backup(\/|$)/;

/** A dataset a share or an NFS export may be made on. */
export const shareable = (d: Dataset, roots?: string[]) => d.type === "filesystem" && insideRoot(d.name, roots) && !isRoot(d.name, roots) && !backupArea.test(d.name);

/** A dataset a new one may be created in: a root or anything inside one, never above a root. */
export const parentable = (d: Dataset, roots?: string[]) =>
  d.type === "filesystem" && (roots?.length ? roots.includes(d.name) || insideRoot(d.name, roots) : true) && !backupArea.test(d.name);
