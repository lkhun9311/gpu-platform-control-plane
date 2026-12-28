import { useId } from "react";
import type { GraphPart, GraphSeries, GraphUnit } from "../api/types";
import { HOUR, fmtDay, fmtSecond, fmtWhen, type Range } from "../time";
import { Plot, type Stop } from "./Plot";
import { axisOf, fmtValue, timeTicks } from "./scale";

// Mark is one moment that is worth seeing on the graph, such as when an alarm began.
export interface Mark {
  at: string;
  label: string;
}

type Point = { t: number; v: number | null };

type Known = { t: number; v: number };

// The causes a server can name, from the bottom of the stack to its top, each with the one colour it has everywhere.
const CAUSES: Record<string, { name: string; colour: number }> = {
  cut_after_content: { name: "Cut after the first text", colour: 1 },
  cut_before_content: { name: "Cut before the first text", colour: 2 },
  engine_error: { name: "Engine error", colour: 3 },
  failed: { name: "Failed with no answer", colour: 4 },
};

// layersOf lays each cause on the ones under it.
// A cause without a value at a time is left out there and never laid as zero.
export function layersOf(parts: GraphPart[]) {
  const order = Object.keys(CAUSES);
  const place = (p: GraphPart) => (order.includes(p.cause) ? order.indexOf(p.cause) : order.length);
  const under = new Map<number, number>();
  return [...parts]
    .sort((a, b) => place(a) - place(b))
    .map((p, i) => {
      const { name, colour } = CAUSES[p.cause] ?? { name: p.cause.replaceAll("_", " "), colour: (i % 4) + 1 };
      const points = p.points.map(([at, v]) => {
        const t = Date.parse(at);
        const floor = under.get(t) ?? 0;
        if (v !== null) under.set(t, floor + v);
        return { t, v, floor, top: v === null ? null : floor + v };
      });
      return { name, colour: `part-${colour}`, points };
    });
}

// runs splits a series where a value is missing, because a line across a hole would show values nobody measured.
export function runs(points: Point[]): { t: number; v: number }[][] {
  const out: { t: number; v: number }[][] = [];
  let open: { t: number; v: number }[] | undefined;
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

// spread moves labels apart until no two overlap, keeping their order.
export function spread(wanted: number[], gap: number, bottom: number): number[] {
  const order = wanted.map((y, i) => ({ y, i })).sort((a, b) => a.y - b.y);
  order.forEach((o, k) => {
    const above = order[k - 1];
    if (above) o.y = Math.max(o.y, above.y + gap);
  });
  for (let k = order.length - 1; k >= 0; k--) {
    const o = order[k];
    const below = order[k + 1];
    if (o) o.y = Math.min(o.y, below ? below.y - gap : bottom);
  }
  const out = [...wanted];
  for (const o of order) out[o.i] = o.y;
  return out;
}

// limitsOf gathers the limits of a graph, each with the lines it is for.
// One rule can fire on two pairs of windows with a limit each, and one line for both would be wrong for one of them.
export function limitsOf(series: GraphSeries[], shared: number | null): { value: number; name: string }[] {
  const of = new Map<number, string[]>();
  for (const s of series) {
    const value = s.limit ?? shared;
    if (value !== null) of.set(value, [...(of.get(value) ?? []), s.name]);
  }
  return [...of].map(([value, names]) => ({ value, name: of.size === 1 ? "Limit" : `Limit of ${names.join(" and ")}` }));
}

// at is the value at one time, or null when it is not known.
const at = (points: Point[], t: number) => points.find((p) => p.t === t)?.v ?? null;

// LineGraph draws one value over time: as a stack of its causes where they are known, and as one filled line where they are not.
// Only the causes are stacked, because the same share over two windows adds up to nothing.
export function LineGraph({
  title,
  series,
  parts,
  partsMissing,
  unit,
  limit,
  range,
  marks = [],
  height = 360,
}: {
  title: string;
  // The first is drawn, the second one of its rule is a thin line beside it, and the others are read by pointer and in the table.
  series: GraphSeries[];
  // Undefined when the value has no causes that add up to it.
  parts?: GraphPart[];
  // Why no cause is known, when there should be some.
  partsMissing?: string;
  unit: GraphUnit;
  limit: number | null;
  range: Range;
  marks?: Mark[];
  height?: number;
}) {
  const id = useId();
  const from = range.from.getTime();
  const span = range.to.getTime() - from;
  const lines = series.map((s) => ({ name: s.name, limit: s.limit ?? limit, points: s.points.map(([when, v]) => ({ t: Date.parse(when), v })) }));
  const main = lines[0];
  const beside = lines.slice(1).find((l) => l.limit === main?.limit);
  const layers = layersOf(parts ?? []);
  const times = [...new Set(lines.flatMap((l) => l.points.map((p) => p.t)))].sort((a, b) => a - b);
  const limits = limitsOf(series, limit);
  const drawn = [main, beside].flatMap((l) => l?.points.flatMap((p) => (p.v === null ? [] : [p.v])) ?? []);
  const axis = axisOf(unit, Math.max(...drawn, ...limits.map((l) => l.value), 0) * 1.04);
  const latest = (l: { points: Point[] } | undefined) => l?.points.filter((p) => p.v !== null).at(-1);
  const total = latest(main);
  const second = latest(beside);
  const share = (t: number) => (t - from) / span;
  const mainName = main ? `${main.name}${layers.length > 0 ? ", all causes" : ""}` : "";
  const split = parts !== undefined;
  const mainColour = split ? "whole" : "part-1";
  // Where the total is known and no cause is, the total is drawn alone, joined to the times beside it.
  const explained = (t: number) => layers.some((l) => at(l.points, t) !== null);
  const alone = (main?.points ?? []).map((p, i, all) => {
    const near = [all[i - 1], p, all[i + 1]].some((q) => q && q.v !== null && !explained(q.t));
    return near ? p : { t: p.t, v: null };
  });
  const unexplained = split && (main?.points ?? []).some((p) => p.v !== null && !explained(p.t));
  const stops: Stop[] = times.map((t) => ({
    x: share(t),
    when: `${span > 24 * HOUR ? `${fmtDay(t)}, ` : ""}${fmtSecond(t)} UTC`,
    rows: [
      ...[...layers].reverse().map((l) => ({ name: l.name, value: fmtValue(at(l.points, t), unit), swatch: l.colour })),
      ...lines.map((l) => ({
        name: l === main ? mainName : l.name,
        value: fmtValue(at(l.points, t), unit),
        swatch: l === main ? (layers.length > 0 ? "none" : mainColour) : l === beside ? "thin" : "none",
      })),
      ...limits.map((l) => ({ name: l.name, value: fmtValue(l.value, unit), swatch: "line-limit" })),
    ],
  }));
  const said = [
    ...lines.map((l) => `${l === main ? mainName : l.name} latest ${fmtValue(latest(l)?.v, unit)}`),
    ...layers.map((l) => `${l.name.toLowerCase()} ${fmtValue(latest(l)?.v, unit)}`),
  ];
  const latestCause = (l: (typeof layers)[number]) => (total ? at(l.points, total.t) : null);
  return (
    <figure className="figure">
      <ul className="legend" aria-label="Legend">
        {layers.map((l) => (
          <li key={l.name}>
            <span className={`swatch ${l.colour}`} aria-hidden="true" />
            {l.name} <b>{fmtValue(latestCause(l), unit)}</b>
          </li>
        ))}
        {main && layers.length === 0 && (
          <li>
            <span className={`swatch ${mainColour}`} aria-hidden="true" />
            {mainName} <b>{fmtValue(total?.v, unit)}</b>
          </li>
        )}
        {beside && (
          <li>
            <span className="swatch thin" aria-hidden="true" />
            {beside.name} <b>{fmtValue(second?.v, unit)}</b>
          </li>
        )}
        {limits.map((l) => (
          <li key={l.value}>
            <span className="swatch line-limit" aria-hidden="true" />
            {l.name} <b>{fmtValue(l.value, unit)}</b>
          </li>
        ))}
      </ul>
      <Plot
        title={title}
        summary={`${title}, ${fmtWhen(range.from)} to ${fmtWhen(range.to)}. ${said.join(", ")}${limits.map((l) => `, ${l.name.toLowerCase()} ${fmtValue(l.value, unit)}`).join("")}.`}
        height={height}
        yAxis={axis}
        xName="Time in UTC"
        xTicks={(w) => timeTicks(range, Math.max(2, Math.floor(w / (span > 24 * HOUR ? 130 : 90)))).map((t) => ({ x: share(t.at.getTime()), text: t.text }))}
        stops={stops}
        marginRight={86}
        marginTop={24 + marks.length * 22}
      >
        {(box) => {
          const spot = (t: number, v: number) => `${box.x(share(t)).toFixed(1)} ${box.y(v).toFixed(1)}`;
          const path = (run: Known[]) => run.map((p, i) => `${i ? "L" : "M"}${spot(p.t, p.v)}`).join("");
          const ends = spread([total, second].map((p) => (p ? box.y(p.v ?? 0) : box.bottom)), 38, box.bottom - 6);
          const line = (points: Point[], cls: string) =>
            runs(points).map((run) =>
              run.length === 1 && run[0] ? (
                <circle key={run[0].t} className={`dot ${cls}`} cx={box.x(share(run[0].t))} cy={box.y(run[0].v)} r="3" />
              ) : (
                <path key={run[0]?.t} className={`line ${cls}`} d={path(run)} />
              ),
            );
          return (
            <>
              <defs>
                {[...layers.map((l) => l.colour), mainColour].map((c) => (
                  <linearGradient key={c} id={`${id}-${c}`} x1="0" y1="0" x2="0" y2="1">
                    <stop offset="0" className={`stop-${c}`} stopOpacity=".75" />
                    <stop offset="1" className={`stop-${c}`} stopOpacity=".25" />
                  </linearGradient>
                ))}
              </defs>
              {layers.map((l, i) => (
                <g key={l.name}>
                  {runs(l.points.map((p) => ({ t: p.t, v: p.top }))).map((run) => {
                    const floors = run.map((p) => ({ t: p.t, v: l.points.find((q) => q.t === p.t)?.floor ?? 0 }));
                    // The gap above the part below is a little of the panel itself, and never more than the part is thick.
                    const low = floors.map((f, k) => Math.max(box.y(f.v) - (i > 0 ? 2.5 : 0), box.y(run[k]?.v ?? 0)));
                    const back = floors.map((f, k) => `L${box.x(share(f.t)).toFixed(1)} ${(low[k] ?? 0).toFixed(1)}`).reverse().join("");
                    return <path key={run[0]?.t} d={`${path(run)}${back}Z`} fill={`url(#${id}-${l.colour})`} />;
                  })}
                  {/* A cause that counted nothing has no thickness, and its line would hide the colour of the one under it. */}
                  {line(l.points.map((p, k, all) => ({ t: p.t, v: i === 0 || [all[k - 1], p, all[k + 1]].some((q) => (q?.v ?? 0) > 0) ? p.top : null })), l.colour)}
                </g>
              ))}
              {runs(alone).map((run) => (
                <path key={run[0]?.t} d={`${path(run)}L${spot(run.at(-1)?.t ?? from, 0)}L${spot(run[0]?.t ?? from, 0)}Z`} fill={`url(#${id}-${mainColour})`} />
              ))}
              {line(alone, mainColour)}
              {beside && line(beside.points, "thin")}
              {limits.map((l) => (
                <g key={l.value}>
                  <line className="limit" x1={box.left} x2={box.right} y1={box.y(l.value)} y2={box.y(l.value)} />
                  <text className="limit-name" x={box.left + 8} y={box.y(l.value) - 8}>
                    Limit {fmtValue(l.value, unit)}
                  </text>
                </g>
              ))}
              {marks.map((m, i) => {
                const s = share(Date.parse(m.at));
                if (!(s >= 0 && s <= 1)) return null;
                const x = box.x(s);
                const y = 24 + i * 22;
                return (
                  <g key={`${m.label}${m.at}`} className="mark">
                    <line x1={x} x2={x} y1={y} y2={box.bottom} />
                    <circle cx={x} cy={y - 4} r="4" />
                    <text x={s > 0.5 ? x - 10 : x + 10} y={y + 1} textAnchor={s > 0.5 ? "end" : "start"}>
                      {m.label}
                    </text>
                  </g>
                );
              })}
              {[
                { p: total, name: layers.length > 0 ? "all causes" : (main?.name ?? "") },
                { p: second, name: beside?.name ?? "" },
              ].map(
                ({ p, name }, i) =>
                  p && (
                    <g key={name}>
                      <circle className={`dot end ${i === 0 ? "whole" : "thin"}`} cx={box.x(share(p.t))} cy={box.y(p.v ?? 0)} r="5" />
                      <text className="latest" x={box.right + 12} y={(ends[i] ?? 0) + 3}>
                        {fmtValue(p.v, unit)}
                      </text>
                      <text className="axis-name" x={box.right + 12} y={(ends[i] ?? 0) + 19}>
                        {name}
                      </text>
                    </g>
                  ),
              )}
            </>
          );
        }}
      </Plot>
      {unexplained && (
        <p className="footnote">
          {layers.length > 0 ? "Where the area is grey the causes are not known, and only their total is drawn." : `The causes are not known, so only their total is drawn${partsMissing ? `: ${partsMissing}` : ""}.`}
        </p>
      )}
    </figure>
  );
}

// SeriesTable holds the same numbers as the graph, newest first.
export function SeriesTable({ title, series, parts, unit, limit }: { title: string; series: GraphSeries[]; parts?: GraphPart[]; unit: GraphUnit; limit: number | null }) {
  const layers = layersOf(parts ?? []);
  const columns = [
    ...layers.map((l) => ({ name: l.name, points: l.points as Point[] })),
    ...series.map((s, i) => ({ name: i === 0 && layers.length > 0 ? `${s.name}, all causes` : s.name, points: s.points.map(([when, v]) => ({ t: Date.parse(when), v })) })),
  ].map((c) => ({ name: c.name, at: new Map(c.points.map((p) => [p.t, p.v])) }));
  const times = [...new Set(columns.flatMap((c) => [...c.at.keys()]))].sort((a, b) => b - a);
  const limits = limitsOf(series, limit);
  return (
    <>
      {limits.length > 0 && <p className="footnote">{limits.map((l) => `${l.name}: ${fmtValue(l.value, unit)}`).join(". ")}.</p>}
      <div className="table-wrap table-tall" tabIndex={0} role="region" aria-label={`${title}, as a table`}>
        <table>
          <caption className="visually-hidden">{title}</caption>
          <thead>
            <tr>
              <th scope="col">Time</th>
              {columns.map((c) => (
                <th key={c.name} scope="col" className="num">
                  {c.name}
                </th>
              ))}
            </tr>
          </thead>
          <tbody>
            {times.map((t) => (
              <tr key={t}>
                <th scope="row">{fmtWhen(t)}</th>
                {columns.map((c) => (
                  <td key={c.name} className="num">
                    {fmtValue(c.at.get(t), unit)}
                  </td>
                ))}
              </tr>
            ))}
          </tbody>
        </table>
      </div>
    </>
  );
}
