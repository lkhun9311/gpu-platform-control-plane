export interface Known {
  t: number;
  v: number;
}

// runs splits a series where a value is missing, because a line across a hole would show values nobody measured.
export function runs(points: { t: number; v: number | null }[]): Known[][] {
  const out: Known[][] = [];
  let open: Known[] | undefined;
  for (const { t, v } of points) {
    if (v === null) {
      open = undefined;
      continue;
    }
    if (!open) out.push((open = []));
    open.push({ t, v });
  }
  return out;
}

// curveOf is a smooth curve through every point of one run, as a value for each time in it.
// It is a monotone cubic with the slopes of d3's curveMonotoneX.
// Between two points it stays between their values, so it shows no peak and no dip that was not measured.
export function curveOf(run: Known[]): (t: number) => number {
  const secant = run.slice(1).map((p, i) => (p.v - (run[i]?.v ?? 0)) / (p.t - (run[i]?.t ?? 0)));
  const slope = run.map((p, i) => {
    const before = secant[i - 1];
    const after = secant[i];
    if (before === undefined || after === undefined) return 0;
    const h0 = p.t - (run[i - 1]?.t ?? 0);
    const h1 = (run[i + 1]?.t ?? 0) - p.t;
    const mean = (before * h1 + after * h0) / (h0 + h1);
    return (Math.sign(before) + Math.sign(after)) * Math.min(Math.abs(before), Math.abs(after), Math.abs(mean) / 2);
  });
  const last = run.length - 1;
  if (last > 0) {
    // An end has a neighbour on one side only, and takes its slope from that one.
    slope[0] = last === 1 ? (secant[0] ?? 0) : (3 * (secant[0] ?? 0) - (slope[1] ?? 0)) / 2;
    slope[last] = last === 1 ? (secant[0] ?? 0) : (3 * (secant[last - 1] ?? 0) - (slope[last - 1] ?? 0)) / 2;
  }
  return (t) => {
    const next = run.findIndex((p) => p.t >= t);
    const b = run[next < 0 ? last : next];
    const a = run[(next < 0 ? last : next) - 1];
    if (!b) return 0;
    if (!a || t >= b.t) return b.v;
    const h = b.t - a.t;
    const s = (t - a.t) / h;
    const value =
      (1 + 2 * s) * (1 - s) ** 2 * a.v + s * (1 - s) ** 2 * h * (slope[next - 1] ?? 0) + s * s * (3 - 2 * s) * b.v - s * s * (1 - s) * h * (slope[next] ?? 0);
    // Rounding alone could put it a hair outside its two points.
    return Math.min(Math.max(value, Math.min(a.v, b.v)), Math.max(a.v, b.v));
  };
}

export interface Edge {
  t: number;
  floor: number;
  top: number;
}

// stackOf lays each part on the curves of the parts under it, and samples the edges `fine` times between two readings.
// Each part has a curve of its own and the curves are added, because two running totals smoothed apart could cross.
// A run also ends where a part under it appears or goes, because its floor has no curve there.
export function stackOf(parts: { t: number; v: number | null }[][], fine: number): Edge[][][] {
  const curves = parts.map((points) => runs(points).map((run) => ({ from: run[0]?.t ?? 0, to: run.at(-1)?.t ?? 0, at: curveOf(run) })));
  const known = parts.map((points) => new Map(points.map((p) => [p.t, p.v !== null])));
  const on = (i: number, t: number) => curves[i]?.find((c) => c.from <= t && t <= c.to)?.at(t) ?? 0;
  return parts.map((points, i) => {
    const edge = (t: number): Edge => {
      const floor = parts.slice(0, i).reduce((sum, _, j) => sum + on(j, t), 0);
      return { t, floor, top: floor + on(i, t) };
    };
    const under = (t: number) => known.slice(0, i).map((k) => k.get(t) === true).join();
    const out: Edge[][] = [];
    for (const run of runs(points)) {
      let open: Edge[] | undefined;
      run.forEach((p, k) => {
        const before = run[k - 1];
        if (!before || !open || under(before.t) !== under(p.t)) {
          out.push((open = [edge(p.t)]));
          return;
        }
        for (let n = 1; n < fine; n++) open.push(edge(before.t + ((p.t - before.t) * n) / fine));
        open.push(edge(p.t));
      });
    }
    return out;
  });
}

// thick splits an edge into the stretches where its part has a thickness.
// A part that counted nothing would otherwise lay its line over the colour of the one under it.
export function thick(edges: Edge[]): Edge[][] {
  const out: Edge[][] = [];
  let open: Edge[] | undefined;
  edges.forEach((e, i) => {
    if (![edges[i - 1], e, edges[i + 1]].some((q) => q && q.top > q.floor)) {
      open = undefined;
      return;
    }
    if (!open) out.push((open = []));
    open.push(e);
  });
  return out;
}
