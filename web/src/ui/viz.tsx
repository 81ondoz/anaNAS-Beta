// SPDX-License-Identifier: AGPL-3.0-only

import { useId, useLayoutEffect, useMemo, useRef, useState, type KeyboardEvent, type PointerEvent, type ReactNode } from "react";

import { cn } from "./cn";
import type { Status } from "./feedback";

const stroke: Record<Status | "accent", string> = {
  ok: "var(--ok)",
  warn: "var(--warn)",
  crit: "var(--crit)",
  info: "var(--info)",
  idle: "var(--idle)",
  accent: "var(--accent)",
};

/** The colour of a fill level: the same thresholds everywhere (80% warning, 90% critical). */
export function capacityStatus(fraction: number): Status {
  if (fraction >= 0.9) return "crit";
  if (fraction >= 0.8) return "warn";
  return "ok";
}

interface CapacityRingProps {
  /** 0–1. */
  fraction: number;
  /** Overrides the colour chosen from the fill level, for example when the pool is degraded. */
  status?: Status;
  size?: number;
  thickness?: number;
  /** Accessible description, such as "datapool: 35% used". */
  label: string;
  /** Centre of the ring; defaults to the percentage. */
  children?: ReactNode;
  className?: string;
}

/** How full a pool or a dataset is. */
export function CapacityRing({ fraction, status, size = 112, thickness = 10, label, children, className }: CapacityRingProps) {
  const f = Math.max(0, Math.min(1, fraction));
  const r = (size - thickness) / 2;
  const c = 2 * Math.PI * r;
  const color = stroke[status ?? capacityStatus(f)];
  return (
    <div role="img" aria-label={label} className={cn("relative shrink-0", className)} style={{ width: size, height: size }}>
      <svg width={size} height={size} viewBox={`0 0 ${size} ${size}`} className="-rotate-90" aria-hidden>
        <circle cx={size / 2} cy={size / 2} r={r} fill="none" stroke="var(--idle-soft)" strokeWidth={thickness} />
        <circle
          cx={size / 2}
          cy={size / 2}
          r={r}
          fill="none"
          stroke={color}
          strokeWidth={thickness}
          strokeLinecap="round"
          strokeDasharray={c}
          strokeDashoffset={c * (1 - f)}
          style={{ transition: "stroke-dashoffset 600ms var(--ease-out), stroke 200ms" }}
        />
      </svg>
      <div className="absolute inset-0 flex flex-col items-center justify-center text-center">
        {children ?? (
          <span className="tabular text-xl font-semibold tracking-tight text-fg">
            {Math.round(f * 100)}
            <span className="text-xs font-medium text-muted">%</span>
          </span>
        )}
      </div>
    </div>
  );
}

interface MeterProps {
  /** 0–1. */
  fraction: number;
  status?: Status | "accent";
  label: string;
  className?: string;
}

/** A thin horizontal gauge for a value with a ceiling: memory, ARC, a quota. */
export function Meter({ fraction, status = "accent", label, className }: MeterProps) {
  const f = Math.max(0, Math.min(1, fraction));
  return (
    <div
      role="meter"
      aria-label={label}
      aria-valuemin={0}
      aria-valuemax={100}
      aria-valuenow={Math.round(f * 100)}
      className={cn("h-1.5 w-full overflow-hidden rounded-full bg-idle-soft", className)}
    >
      <div className="h-full rounded-full transition-[width] duration-500 ease-out" style={{ width: `${f * 100}%`, background: stroke[status] }} />
    </div>
  );
}

interface SparklineProps {
  values: number[];
  /** Upper bound of the scale; defaults to the largest value. */
  max?: number;
  color?: string;
  width?: number;
  height?: number;
  label: string;
  className?: string;
}

/** The recent trend of one metric, with no axes: the shape is the message. */
export function Sparkline({ values, max, color = "var(--chart-1)", width = 120, height = 32, label, className }: SparklineProps) {
  const id = useId();
  if (values.length < 2) {
    return <div role="img" aria-label={label} className={className} style={{ width, height }} />;
  }
  const top = Math.max(max ?? 0, ...values) || 1;
  const step = width / (values.length - 1);
  const pad = 1.5;
  const points = values.map((v, i) => [i * step, height - pad - (Math.max(0, v) / top) * (height - 2 * pad)] as const);
  const line = points.map(([x, y], i) => `${i ? "L" : "M"}${x.toFixed(1)},${y.toFixed(1)}`).join(" ");
  return (
    <svg role="img" aria-label={label} width={width} height={height} viewBox={`0 0 ${width} ${height}`} className={cn("overflow-visible", className)} preserveAspectRatio="none">
      <defs>
        <linearGradient id={id} x1="0" y1="0" x2="0" y2="1">
          <stop offset="0" stopColor={color} stopOpacity="0.28" />
          <stop offset="1" stopColor={color} stopOpacity="0" />
        </linearGradient>
      </defs>
      <path d={`${line} L${width},${height} L0,${height} Z`} fill={`url(#${id})`} />
      <path d={line} fill="none" stroke={color} strokeWidth="1.5" strokeLinejoin="round" strokeLinecap="round" vectorEffect="non-scaling-stroke" />
    </svg>
  );
}

export interface Series {
  key: string;
  label: string;
  color?: string;
}

interface TrendChartProps {
  data: Record<string, number | string>[];
  /** The member of each row used for the horizontal axis. */
  xKey: string;
  series: Series[];
  formatValue?: (v: number) => string;
  formatX?: (v: string | number) => string;
  height?: number;
  label: string;
  className?: string;
}

const palette = ["var(--chart-1)", "var(--chart-2)", "var(--chart-3)", "var(--chart-4)"];

// Plot frame in pixels: the Y labels sit in a 52 px gutter on the left, the X labels in a 30 px band below.
const yGutter = 52;
const frame = { top: 6, right: 4, bottom: 30 };
/** Least free space between two X labels. */
const minTickGap = 40;
/** Approximate advance of one character of an 11 px label: X labels are measured only to keep them apart. */
const charWidth = 6.5;

const px = (v: number) => Math.round(v * 10) / 10;
/** Drops the binary noise of decimal steps (3 × 0.1 = 0.30000000000000004). */
const clean = (v: number) => parseFloat(v.toPrecision(12));

/**
 * A cell as a number. Anything missing, non-numeric, NaN or infinite counts as zero rather than as a gap, so a
 * series is always one unbroken path (the dashboard already reports a missing sample as 0).
 */
function numeric(v: unknown): number {
  const n = typeof v === "string" && v.trim() !== "" ? Number(v) : v;
  return typeof n === "number" && Number.isFinite(n) ? n : 0;
}

/** A scale from min(0, lo) to a round bound above hi, with 3 to 6 ticks a step of 1, 2 or 5 × 10^n apart. */
function niceScale(lo: number, hi: number) {
  const min = Math.min(0, lo);
  let max = Math.max(0, hi);
  if (max === min) max = min + 4; // all zero, or no rows: still a sane axis, with whole-number ticks 0–4
  const base = 10 ** Math.floor(Math.log10((max - min) / 4));
  let step = base;
  for (const m of [1, 2, 5, 10]) {
    step = m * base;
    if (Math.ceil(clean(max / step)) - Math.floor(clean(min / step)) <= 5) break;
  }
  const ticks: number[] = [];
  for (let k = Math.floor(clean(min / step)); k <= Math.ceil(clean(max / step)); k++) ticks.push(clean(k * step));
  return { min: ticks[0] ?? min, max: ticks[ticks.length - 1] ?? max, ticks };
}

/**
 * An SVG path through the points with monotone cubic interpolation in x (Fritsch–Carlson, what d3's
 * curveMonotoneX draws): each point gets a tangent that cannot overshoot its neighbours, so the curve never
 * leaves the range of two adjacent samples and a flat stretch stays flat. xs must increase.
 */
function monotonePath(xs: number[], ys: number[]): string {
  const n = xs.length;
  const x = (i: number) => xs[i] ?? 0;
  const y = (i: number) => ys[i] ?? 0;
  let d = n ? `M${px(x(0))},${px(y(0))}` : "";
  if (n < 3) return n === 2 ? `${d}L${px(x(1))},${px(y(1))}` : d;
  // Slope of each interval.
  const s: number[] = [];
  for (let i = 0; i < n - 1; i++) s.push((y(i + 1) - y(i)) / (x(i + 1) - x(i)));
  const slope = (i: number) => s[i] ?? 0;
  // Inner tangents: zero at a peak or a valley (the slopes differ in sign or one is flat), otherwise the
  // weighted harmonic mean of the two slopes, capped so the segment stays monotone.
  const t: number[] = new Array<number>(n).fill(0);
  for (let i = 1; i < n - 1; i++) {
    const h0 = x(i) - x(i - 1);
    const h1 = x(i + 1) - x(i);
    const p = (slope(i - 1) * h1 + slope(i) * h0) / (h0 + h1);
    t[i] = (Math.sign(slope(i - 1)) + Math.sign(slope(i))) * Math.min(Math.abs(slope(i - 1)), Math.abs(slope(i)), 0.5 * Math.abs(p)) || 0;
  }
  // End tangents: the one-sided estimate from the last slope and the neighbouring tangent.
  t[0] = (3 * slope(0) - (t[1] ?? 0)) / 2;
  t[n - 1] = (3 * slope(n - 2) - (t[n - 2] ?? 0)) / 2;
  // Each interval is a cubic Bézier whose control points lie a third of the way along, on the tangents.
  for (let i = 0; i < n - 1; i++) {
    const h = (x(i + 1) - x(i)) / 3;
    d += `C${px(x(i) + h)},${px(y(i) + h * (t[i] ?? 0))},${px(x(i + 1) - h)},${px(y(i + 1) - h * (t[i + 1] ?? 0))},${px(x(i + 1))},${px(y(i + 1))}`;
  }
  return d;
}

interface ChartCursor {
  /** The row under the cursor. */
  row: number;
  /** Pointer height inside the plot; null when the keyboard moved the cursor. */
  y: number | null;
}

/** Time-series chart for the dashboard: network, pool I/O, CPU history. */
export function TrendChart({ data, xKey, series, formatValue = String, formatX = String, height = 180, label, className }: TrendChartProps) {
  const id = useId().replace(/[^\w-]/g, "");
  const box = useRef<HTMLDivElement>(null);
  const tip = useRef<HTMLDivElement>(null);
  const [width, setWidth] = useState(0);
  const [cursor, setCursor] = useState<ChartCursor | null>(null);
  // What the live region reads: set only by the keyboard, so live data does not make it speak every second.
  const [spoken, setSpoken] = useState("");
  const n = data.length;
  const colors = series.map((s, i) => s.color ?? palette[i % palette.length]);

  // The plot is exactly as wide as its container.
  useLayoutEffect(() => {
    const el = box.current;
    if (!el) return;
    setWidth(Math.floor(el.getBoundingClientRect().width));
    const observer = new ResizeObserver((entries) => {
      const entry = entries[0];
      if (entry) setWidth(Math.floor(entry.contentRect.width));
    });
    observer.observe(el);
    return () => observer.disconnect();
  }, []);

  // Values and scale change only with the data.
  const model = useMemo(() => {
    const values = series.map((s) => data.map((row) => numeric(row[s.key])));
    let lo = 0;
    let hi = 0;
    for (const column of values) {
      for (const v of column) {
        if (v < lo) lo = v;
        if (v > hi) hi = v;
      }
    }
    return { values, ...niceScale(lo, hi) };
  }, [data, series]);

  // Geometry and paths change with the data and the size, never with the cursor.
  const plot = useMemo(() => {
    const left = yGutter;
    const right = Math.max(left, width - frame.right);
    const top = frame.top;
    const bottom = Math.max(top, height - frame.bottom);
    const xAt = (i: number) => (n > 1 ? left + ((right - left) * i) / (n - 1) : (left + right) / 2);
    const yAt = (v: number) => bottom - ((v - model.min) / (model.max - model.min)) * (bottom - top);
    // A single row is drawn as a flat line across the plot.
    const xs = n > 1 ? Array.from({ length: n }, (_, i) => xAt(i)) : [left, right];
    const base = `L${px(right)},${px(yAt(0))}L${px(left)},${px(yAt(0))}Z`;
    const paths = n
      ? model.values.map((column) => {
          const ys = n > 1 ? column.map(yAt) : [yAt(column[0] ?? 0), yAt(column[0] ?? 0)];
          const line = monotonePath(xs, ys);
          return { line, area: line + base };
        })
      : [];
    return { left, right, top, bottom, xAt, yAt, paths };
  }, [model, n, width, height]);

  // X labels: every stride-th row from the right, then any label that would still touch its neighbour, or
  // stick out of the plot, is dropped; the end labels slide inwards to stay whole.
  const xTicks = useMemo(() => {
    const texts = data.map((row) => formatX(row[xKey] ?? ""));
    const widest = texts.reduce((w, text) => Math.max(w, text.length * charWidth), 0);
    const spacing = n > 1 ? (plot.right - plot.left) / (n - 1) : Infinity;
    const stride = Math.max(1, Math.ceil((widest + minTickGap) / spacing));
    const ticks: { row: number; x: number; text: string }[] = [];
    let edge = Infinity;
    for (let i = n - 1; i >= 0; i -= stride) {
      const text = texts[i] ?? "";
      const w = text.length * charWidth;
      if (w > width) continue;
      const x = Math.min(Math.max(plot.xAt(i), w / 2), width - w / 2);
      if (x + w / 2 + minTickGap > edge) continue;
      ticks.push({ row: i, x, text });
      edge = x - w / 2;
    }
    return ticks;
  }, [data, xKey, formatX, n, plot, width]);

  const active = cursor && n ? Math.min(cursor.row, n - 1) : null;
  const cursorX = active === null ? 0 : plot.xAt(active);
  const describe = (row: number) => [formatX(data[row]?.[xKey] ?? ""), ...series.map((s, k) => `${s.label} ${formatValue(model.values[k]?.[row] ?? 0)}`)].join(", ");

  // The tooltip sits right of the cursor, or left of it near the right edge; moved directly, without a render.
  useLayoutEffect(() => {
    const el = tip.current;
    if (!el || !cursor) return;
    const gap = 12;
    const w = el.offsetWidth;
    const x = cursorX + gap + w <= width ? cursorX + gap : Math.max(0, cursorX - gap - w);
    const y = Math.max(0, Math.min(cursor.y === null ? plot.top : cursor.y + 10, height - el.offsetHeight));
    el.style.transform = `translate(${x}px, ${y}px)`;
  });

  const point = (e: PointerEvent<HTMLDivElement>) => {
    if (!n) return;
    const rect = e.currentTarget.getBoundingClientRect();
    const span = plot.right - plot.left;
    const row = n > 1 && span > 0 ? Math.round(((e.clientX - rect.left - plot.left) / span) * (n - 1)) : 0;
    setCursor({ row: Math.max(0, Math.min(n - 1, row)), y: e.clientY - rect.top });
  };

  // Left and Right move one row, Home and End jump to the ends, Escape hides the cursor.
  const onKeyDown = (e: KeyboardEvent<HTMLDivElement>) => {
    if (!n) return;
    let row: number;
    switch (e.key) {
      case "ArrowLeft":
        row = active === null ? n - 1 : Math.max(0, active - 1);
        break;
      case "ArrowRight":
        row = active === null ? 0 : Math.min(n - 1, active + 1);
        break;
      case "Home":
        row = 0;
        break;
      case "End":
        row = n - 1;
        break;
      case "Escape":
        if (!cursor) return;
        e.preventDefault();
        e.stopPropagation();
        setCursor(null);
        setSpoken("");
        return;
      default:
        return;
    }
    e.preventDefault();
    setCursor({ row, y: null });
    setSpoken(describe(row));
  };

  return (
    <figure aria-label={label} className={cn("w-full", className)}>
      <div
        ref={box}
        role="img"
        aria-label={label}
        tabIndex={0}
        className="relative touch-pan-y rounded-md outline-none focus-visible:ring-2 focus-visible:ring-ring"
        style={{ height }}
        onPointerDown={point}
        onPointerMove={point}
        onPointerLeave={() => setCursor(null)}
        onPointerCancel={() => setCursor(null)}
        onKeyDown={onKeyDown}
        onBlur={() => {
          if (cursor?.y === null) setCursor(null);
          setSpoken("");
        }}
      >
        {width > 0 && (
          // Out of the flow, so the drawing never holds a shrinking container open.
          <svg width={width} height={height} viewBox={`0 0 ${width} ${height}`} className="absolute top-0 left-0" aria-hidden>
            <defs>
              {colors.map((color, i) => (
                <linearGradient key={i} id={`${id}-${i}`} x1="0" y1="0" x2="0" y2="1">
                  <stop offset="0" stopColor={color} stopOpacity={0.25} />
                  <stop offset="1" stopColor={color} stopOpacity={0} />
                </linearGradient>
              ))}
            </defs>
            <path d={model.ticks.map((v) => `M${plot.left},${px(plot.yAt(v))}H${plot.right}`).join("")} fill="none" stroke="var(--chart-grid)" shapeRendering="crispEdges" />
            <g fill="var(--subtle)" fontSize={11}>
              {model.ticks.map((v) => (
                <text key={v} x={plot.left - 8} y={plot.yAt(v)} dy="0.355em" textAnchor="end">
                  {formatValue(v)}
                </text>
              ))}
              {xTicks.map((tick) => (
                <text key={tick.row} x={tick.x} y={plot.bottom + 8} dy="0.71em" textAnchor="middle">
                  {tick.text}
                </text>
              ))}
            </g>
            {plot.paths.map((p, i) => (
              <g key={series[i]?.key ?? i}>
                <path d={p.area} fill={`url(#${id}-${i})`} />
                <path d={p.line} fill="none" stroke={colors[i]} strokeWidth={1.75} strokeLinejoin="round" strokeLinecap="round" />
              </g>
            ))}
            {active !== null && (
              <g>
                <line x1={cursorX} x2={cursorX} y1={plot.top} y2={plot.bottom} stroke="var(--border-strong)" />
                {colors.map((color, i) => (
                  <circle key={i} cx={cursorX} cy={plot.yAt(model.values[i]?.[active] ?? 0)} r={4} fill={color} stroke="var(--surface)" strokeWidth={2} />
                ))}
              </g>
            )}
          </svg>
        )}
        {active !== null && (
          <div ref={tip} aria-hidden className="pointer-events-none absolute top-0 left-0 z-10 whitespace-nowrap">
            <div className="rounded-md border border-border bg-raised px-2.5 py-1.5 text-xs shadow-md">
              <div className="mb-1 text-subtle">{formatX(data[active]?.[xKey] ?? "")}</div>
              {series.map((s, i) => (
                <div key={s.key} className="flex items-center gap-2">
                  <span className="size-2 rounded-full" style={{ background: colors[i] }} />
                  <span className="text-muted">{s.label}</span>
                  <span className="tabular ml-auto pl-3 font-medium text-fg">{formatValue(model.values[i]?.[active] ?? 0)}</span>
                </div>
              ))}
            </div>
          </div>
        )}
      </div>
      <div className="sr-only" aria-live="polite">
        {spoken}
      </div>
      <figcaption className="mt-1 flex flex-wrap gap-x-4 gap-y-1 pl-1 text-xs text-muted">
        {series.map((s, i) => (
          <span key={s.key} className="inline-flex items-center gap-1.5">
            <span className="size-2 rounded-full" style={{ background: s.color ?? palette[i % palette.length] }} />
            {s.label}
          </span>
        ))}
      </figcaption>
    </figure>
  );
}
