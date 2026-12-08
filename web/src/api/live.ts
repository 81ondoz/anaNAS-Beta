// SPDX-License-Identifier: AGPL-3.0-only

// The WebSocket of the API: live metrics, job progress and events. One connection per page, opened while a
// user is signed in, reconnected with back-off. Jobs and events go straight into the query cache, so every
// component that lists them is current without asking again. Metrics are asked for only while a component
// that shows them is mounted and the page is visible: the backend stops the stream of the host agent when
// nobody listens, so a signed-in page that shows no chart costs the host nothing.
import { useEffect, useSyncExternalStore } from "react";

import i18n from "@/i18n";
import { toast } from "@/ui/overlay";

import { api, queryClient, type AppEvent, type Job, type MetricsSample } from "./client";

/** Ten minutes at the default interval; the same the backend keeps. */
const MAX_SAMPLES = 300;

interface LiveState {
  /** Oldest first. A new array on every sample, so React sees the change. */
  samples: MetricsSample[];
  /** Whether the socket to the backend is open. */
  online: boolean;
  /** Whether the backend receives metrics from the host agent; null until it says, and while no metrics are asked for. */
  agent: boolean | null;
}

let state: LiveState = { samples: [], online: false, agent: null };
const listeners = new Set<() => void>();

function set(patch: Partial<LiveState>) {
  state = { ...state, ...patch };
  for (const l of listeners) l();
}

export function useLive(): LiveState {
  return useSyncExternalStore(
    (cb) => {
      listeners.add(cb);
      return () => listeners.delete(cb);
    },
    () => state,
  );
}

let socket: WebSocket | null = null;
let wanted = false;
let retryTimer: ReturnType<typeof setTimeout> | undefined;
let attempt = 0;
let notifyTimer: ReturnType<typeof setTimeout> | undefined;

// ---- metrics on demand ----

/** A window closed and opened again, or a tab left for a moment, does not stop and start the stream of the host. */
const RELEASE_MS = 2000;
/** Mounted components that show samples (useLiveMetrics). */
let metricsUsers = 0;
/** Whether this socket is subscribed to the topic. */
let metricsOn = false;
let releaseTimer: ReturnType<typeof setTimeout> | undefined;

const wantMetrics = () => wanted && metricsUsers > 0 && document.visibilityState === "visible";

/** What the backend kept while this page was not listening, merged by time into what the page has. */
function backfill() {
  void api<{ samples: MetricsSample[] }>("/metrics/history")
    .then(({ samples }) => {
      const seen = new Set(state.samples.map((s) => s.time));
      const all = [...samples.filter((s) => !seen.has(s.time)), ...state.samples];
      set({ samples: all.sort((a, b) => Date.parse(a.time) - Date.parse(b.time)).slice(-MAX_SAMPLES) });
    })
    .catch(() => undefined);
}

/** Tells the backend what this page needs now. */
function applyMetrics() {
  clearTimeout(releaseTimer);
  const want = wantMetrics();
  if (want === metricsOn || socket?.readyState !== WebSocket.OPEN) return;
  metricsOn = want;
  socket.send(JSON.stringify({ type: want ? "subscribe" : "unsubscribe", topics: ["metrics"] }));
  if (want) backfill();
  else set({ agent: null }); // nothing says how the agent is any more: the readers fall back to /system/info
}

function syncMetrics() {
  clearTimeout(releaseTimer);
  if (wantMetrics()) applyMetrics();
  else if (metricsOn) releaseTimer = setTimeout(applyMetrics, RELEASE_MS);
}

document.addEventListener("visibilitychange", syncMetrics);

/**
 * The live state for a component that shows metric samples. Samples arrive only while at least one such
 * component is mounted and the page is visible; everything else reads useLive, which asks for nothing.
 */
export function useLiveMetrics(): LiveState {
  useEffect(() => {
    metricsUsers++;
    syncMetrics();
    return () => {
      metricsUsers--;
      syncMetrics();
    };
  }, []);
  return useLive();
}

function upsertJob(job: Job) {
  const before = queryClient.getQueryData<Job[]>(["jobs"])?.find((j) => j.id === job.id);
  queryClient.setQueryData<Job[]>(["jobs"], (list) => (list ? [job, ...list.filter((j) => j.id !== job.id)].slice(0, 50) : list));
  queryClient.setQueryData<{ job: Job }>(["job", job.id], (old) => (old ? { ...old, job } : old));
  // Tell the user once when a job they could be waiting for ends.
  const title = i18n.t([`jobs.kind.${job.kind}._`, `jobs.kind.${job.kind}`], { defaultValue: job.title });
  if (before && before.state !== job.state) {
    if (job.state === "succeeded") toast({ tone: "ok", title: i18n.t("jobs.toastDone"), description: title });
    if (job.state === "failed") toast({ tone: "crit", title: i18n.t("jobs.toastFailed"), description: job.error || title });
  }
}

function onMessage(raw: string) {
  const msg = JSON.parse(raw) as { type: string; data: unknown };
  switch (msg.type) {
    // A sample still on its way after the unsubscribe must not say the agent is up for ever.
    case "metrics.sample":
      if (metricsOn) set({ samples: [...state.samples, msg.data as MetricsSample].slice(-MAX_SAMPLES), agent: true });
      break;
    case "agent.status":
      if (metricsOn) set({ agent: (msg.data as { connected: boolean }).connected });
      break;
    case "job.updated":
      upsertJob(msg.data as Job);
      break;
    case "job.log":
      void queryClient.invalidateQueries({ queryKey: ["job", (msg.data as { job_id: string }).job_id] });
      break;
    case "event":
      queryClient.setQueryData<AppEvent[]>(["events"], (list) => (list ? [msg.data as AppEvent, ...list].slice(0, 50) : list));
      // A rule may have turned the event into an item of the notification centre: read it again shortly after.
      clearTimeout(notifyTimer);
      notifyTimer = setTimeout(() => void queryClient.invalidateQueries({ queryKey: ["notifications"] }), 400);
      break;
  }
}

function open() {
  const ws = new WebSocket(`${location.protocol === "https:" ? "wss" : "ws"}://${location.host}/api/v1/ws`);
  socket = ws;
  ws.onopen = () => {
    ws.send(JSON.stringify({ type: "subscribe", topics: ["jobs", "events"] }));
    metricsOn = false;
    applyMetrics();
    set({ online: true });
    // What happened while the socket was down is not replayed: load it again.
    if (attempt > 0) void queryClient.invalidateQueries({ predicate: (q) => ["jobs", "events", "job", "notifications"].includes(q.queryKey[0] as string) });
    attempt = 0;
  };
  ws.onmessage = (e) => onMessage(e.data as string);
  ws.onclose = (e) => {
    if (socket !== ws) return;
    socket = null;
    metricsOn = false;
    clearTimeout(releaseTimer);
    set({ online: false, agent: null });
    if (!wanted) return;
    // 1008: too slow, or the session expired. Asking for the session tells which, and shows the sign-in if so.
    if (e.code === 1008) void queryClient.invalidateQueries({ queryKey: ["session"] });
    retryTimer = setTimeout(open, Math.min(30_000, 1000 * 2 ** attempt++));
  };
}

/** Opens the connection (when a user signs in) or closes it (when they leave). */
export function setLive(on: boolean) {
  if (on === wanted) return;
  wanted = on;
  clearTimeout(retryTimer);
  if (on) {
    attempt = 0;
    open();
  } else {
    socket?.close();
    socket = null;
    metricsOn = false;
    clearTimeout(releaseTimer);
    set({ samples: [], online: false, agent: null });
  }
}
