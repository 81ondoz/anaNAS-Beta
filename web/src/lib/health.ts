// SPDX-License-Identifier: AGPL-3.0-only

// How the state of pools and disks maps to the five statuses of the interface; the same in every app.
import type { Disk, Pool } from "@/api/client";
import type { Status } from "@/ui/feedback";

export const poolStatus = (p: Pool): Status => (p.state === "ONLINE" ? (p.error_count > 0 ? "warn" : "ok") : p.state === "DEGRADED" ? "warn" : "crit");

export const diskStatus = (d: Pick<Disk, "health">): Status => (d.health === "PASSED" || d.health === "OK" ? "ok" : d.health === "UNKNOWN" ? "idle" : "crit");

/** Spinning disks suffer earlier than flash. */
export function temperatureStatus(d: Pick<Disk, "temperature_c" | "type">): Status {
  if (d.temperature_c == null) return "idle";
  const [warn, crit] = d.type === "hdd" ? [50, 60] : [65, 75];
  return d.temperature_c >= crit ? "crit" : d.temperature_c >= warn ? "warn" : "ok";
}
