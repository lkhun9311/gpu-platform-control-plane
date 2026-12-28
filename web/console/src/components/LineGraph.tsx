import { useId } from "react";
import type { GraphSeries, GraphUnit } from "../api/types";
import { HOUR, fmtDay, fmtSecond, fmtWhen, type Range } from "../time";
import { Plot, type Stop } from "./Plot";
import { axisOf, fmtValue, timeTicks } from "./scale";

// Mark is one moment that is worth seeing on the graph, such as when an alarm began.
export interface Mark {
  at: string;
  label: string;
}

type Point = { t: number; v: number | null };

const COLOURS = ["line-1", "line-2", "line-3", "line-4"];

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

export function LineGraph({
  title,
  series,
  unit,
  limit,
  range,
  marks = [],
  height = 340,
}: {
  title: string;
  series: GraphSeries[];
  unit: GraphUnit;
  limit: number | null;
  range: Range;
  marks?: Mark[];
  height?: number;
}) {
  const id = useId();
  const from = range.from.getTime();
  const span = range.to.getTime() - from;
  const lines = series.map((s) => ({ name: s.name, points: s.points.map(([at, v]) => ({ t: Date.parse(at), v })) }));
  const times = [...new Set(lines.flatMap((l) => l.points.map((p) => p.t)))].sort((a, b) => a - b);
  const value = (l: (typeof lines)[number], t: number) => l.points.find((p) => p.t === t)?.v ?? null;
  const limits = limitsOf(series, limit);
  // The first line is the one that is filled, against its own limit.
  const own = series[0] ? (series[0].limit ?? limit) : null;
  const known = lines.flatMap((l) => l.points.flatMap((p) => (p.v === null ? [] : [p.v])));
  const axis = axisOf(unit, Math.max(...known, ...limits.map((l) => l.value), 0) * 1.04);
  // Each line's own last value that is known, which can be older than the end of the graph.
  const latest = lines.map((l) => l.points.filter((p) => p.v !== null).at(-1));
  const share = (t: number) => (t - from) / span;
  const stops: Stop[] = times.map((t) => ({
    x: share(t),
    when: `${span > 24 * HOUR ? `${fmtDay(t)}, ` : ""}${fmtSecond(t)} UTC`,
    rows: [
      ...lines.map((l, i) => ({ name: l.name, value: fmtValue(value(l, t), unit), swatch: COLOURS[i] })),
      ...limits.map((l) => ({ name: l.name, value: fmtValue(l.value, unit), swatch: "line-limit" })),
    ],
  }));
  const said = lines.map((l, i) => `${l.name} latest ${fmtValue(latest[i]?.v, unit)}`);
  return (
    <figure className="figure">
      <ul className="legend" aria-label="Legend">
        {lines.map((l, i) => (
          <li key={l.name}>
            <span className={`swatch ${COLOURS[i] ?? ""}`} aria-hidden="true" />
            {l.name} <b>{fmtValue(latest[i]?.v, unit)}</b>
          </li>
        ))}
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
        marginRight={72}
        marginTop={24 + marks.length * 22}
      >
        {(box) => {
          const path = (run: { t: number; v: number }[]) => run.map((p, i) => `${i ? "L" : "M"}${box.x(share(p.t)).toFixed(1)} ${box.y(p.v).toFixed(1)}`).join("");
          const closed = (run: { t: number; v: number }[], floor: number) =>
            `${path(run)}L${box.x(share(run.at(-1)?.t ?? from))} ${floor}L${box.x(share(run[0]?.t ?? from))} ${floor}Z`;
          const first = lines[0] ? runs(lines[0].points) : [];
          const over = own === null ? undefined : box.y(own);
          const ends = spread(latest.map((p) => (p ? box.y(p.v ?? 0) : box.bottom)), 20, box.bottom);
          return (
            <>
              <defs>
                <linearGradient id={`${id}-under`} x1="0" y1="0" x2="0" y2="1">
                  <stop offset="0" className="stop-line" stopOpacity=".34" />
                  <stop offset="1" className="stop-line" stopOpacity=".02" />
                </linearGradient>
                <linearGradient id={`${id}-over`} x1="0" y1="0" x2="0" y2="1">
                  <stop offset="0" className="stop-bad" stopOpacity=".38" />
                  <stop offset="1" className="stop-bad" stopOpacity=".12" />
                </linearGradient>
                {over !== undefined && (
                  <clipPath id={`${id}-clip`}>
                    <rect x={box.left} y={0} width={Math.max(box.right - box.left, 0)} height={Math.max(over, 0)} />
                  </clipPath>
                )}
                {over !== undefined && (
                  <clipPath id={`${id}-calm`}>
                    <rect x={box.left} y={over} width={Math.max(box.right - box.left, 0)} height={Math.max(box.bottom - over, 0)} />
                  </clipPath>
                )}
              </defs>
              {first.map((run) => (
                <g key={run[0]?.t}>
                  <path d={closed(run, box.bottom)} fill={`url(#${id}-under)`} clipPath={over === undefined ? undefined : `url(#${id}-calm)`} />
                  {over !== undefined && <path d={closed(run, over)} fill={`url(#${id}-over)`} clipPath={`url(#${id}-clip)`} />}
                </g>
              ))}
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
              {[...lines.entries()].reverse().map(([i, l]) =>
                runs(l.points).map((run) =>
                  run.length === 1 && run[0] ? (
                    <circle key={run[0].t} className={`dot ${COLOURS[i] ?? ""}`} cx={box.x(share(run[0].t))} cy={box.y(run[0].v)} r="3" />
                  ) : (
                    <path key={run[0]?.t} className={`line ${COLOURS[i] ?? ""}`} d={path(run)} />
                  ),
                ),
              )}
              {latest.map(
                (p, i) =>
                  p && (
                    <g key={lines[i]?.name}>
                      <circle className={`dot end ${COLOURS[i] ?? ""}`} cx={box.x(share(p.t))} cy={box.y(p.v ?? 0)} r="5" />
                      <text className="latest" x={box.right + 12} y={(ends[i] ?? 0) + 5}>
                        {fmtValue(p.v, unit)}
                      </text>
                    </g>
                  ),
              )}
            </>
          );
        }}
      </Plot>
    </figure>
  );
}

// SeriesTable holds the same numbers as the graph, newest first.
export function SeriesTable({ title, series, unit, limit }: { title: string; series: GraphSeries[]; unit: GraphUnit; limit: number | null }) {
  const times = [...new Set(series.flatMap((s) => s.points.map(([at]) => at)))].sort((a, b) => Date.parse(b) - Date.parse(a));
  const limits = limitsOf(series, limit);
  const byTime = series.map((s) => new Map(s.points));
  return (
    <div className="table-wrap table-tall" tabIndex={0} role="region" aria-label={`${title}, as a table`}>
      <table>
        <caption className="visually-hidden">{title}</caption>
        <thead>
          <tr>
            <th scope="col">Time</th>
            {series.map((s) => (
              <th key={s.name} scope="col" className="num">
                {s.name}
              </th>
            ))}
            {limits.map((l) => (
              <th key={l.value} scope="col" className="num">
                {l.name}
              </th>
            ))}
          </tr>
        </thead>
        <tbody>
          {times.map((at) => (
            <tr key={at}>
              <th scope="row">{fmtWhen(at)}</th>
              {byTime.map((m, i) => (
                <td key={series[i]?.name} className="num">
                  {fmtValue(m.get(at), unit)}
                </td>
              ))}
              {limits.map((l) => (
                <td key={l.value} className="num">
                  {fmtValue(l.value, unit)}
                </td>
              ))}
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  );
}
