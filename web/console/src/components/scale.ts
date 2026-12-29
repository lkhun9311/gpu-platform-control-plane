import type { GraphUnit } from "../api/types";
import { HOUR, fmtClock, fmtShortWhen, type Range } from "../time";

const whole = new Intl.NumberFormat("en-US", { maximumFractionDigits: 0 });
const some = new Intl.NumberFormat("en-US", { maximumSignificantDigits: 3 });

// niceTicks gives about `about` round steps from 0 to at least max, so that every tick can be read as a number.
export function niceTicks(max: number, about = 5, whole = false): number[] {
  const top = max > 0 ? max : 1;
  const rough = top / about;
  const power = 10 ** Math.floor(Math.log10(rough));
  let step = ([1, 2, 2.5, 5, 10].find((m) => m * power >= rough) ?? 10) * power;
  if (whole) step = Math.max(1, Math.ceil(step));
  const n = Math.ceil(top / step - 1e-9);
  // Counted in steps and not added up, because 0.1 + 0.2 would print as 0.30000000000000004.
  return Array.from({ length: n + 1 }, (_, i) => Number((i * step).toPrecision(12)));
}

export interface Axis {
  // What the numbers on the axis are, in words.
  name: string;
  ticks: { value: number; text: string }[];
  top: number;
}

// axisOf picks one scale for a whole axis, because ticks that change from ms to s on the way up cannot be compared at a glance.
export function axisOf(unit: GraphUnit, max: number, about?: number): Axis {
  const [name, scale, suffix] =
    unit === "ratio" ? ["Percent", 100, "%"] : unit === "count" ? ["Count", 1, ""] : max < 1 ? ["Milliseconds", 1000, "ms"] : ["Seconds", 1, "s"];
  const ticks = niceTicks(max * scale, about, unit === "count");
  return {
    name,
    ticks: ticks.map((t) => ({ value: t / scale, text: `${unit === "count" ? whole.format(t) : some.format(t)}${suffix}` })),
    top: (ticks[ticks.length - 1] ?? scale) / scale,
  };
}

// fmtValue writes one value in its unit; a value nobody has is "missing" and never 0.
export function fmtValue(v: number | null | undefined, unit: GraphUnit): string {
  if (v === null || v === undefined || !Number.isFinite(v)) return "missing";
  if (unit === "ratio") return `${some.format(v * 100)}%`;
  if (unit === "count") return some.format(v);
  return v < 1 ? `${some.format(v * 1000)}ms` : `${some.format(v)}s`;
}

const MINUTE = 60e3;
const STEPS = [1, 2, 5, 10, 15, 20, 30, 60, 120, 180, 360, 720, 1440].map((m) => m * MINUTE);

// timeTicks puts at most `most` ticks on round UTC times.
export function timeTicks({ from, to }: Range, most: number): { at: Date; text: string }[] {
  const span = to.getTime() - from.getTime();
  const step = STEPS.find((s) => span / s <= most) ?? Math.ceil(span / most / (24 * HOUR)) * 24 * HOUR;
  const ticks = [];
  for (let t = Math.ceil(from.getTime() / step) * step; t <= to.getTime(); t += step) ticks.push(new Date(t));
  // With more than a day on the axis, a clock time alone names several moments.
  return ticks.map((at) => ({ at, text: span > 24 * HOUR ? fmtShortWhen(at) : fmtClock(at) }));
}
