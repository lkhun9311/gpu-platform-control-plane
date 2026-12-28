import { useId } from "react";
import { HOUR, fmtClock, fmtDay, fmtRange, type Range } from "../time";
import { fmtInt } from "./common";
import { Plot } from "./Plot";
import { axisOf, timeTicks } from "./scale";

export interface BarPart {
  name: string;
  // The colour's name in styles.css, which a cause has in every graph.
  colour: string;
  // The count of each bucket.
  counts: number[];
}

// everyBucket puts back the buckets the server leaves out because nothing happened then.
// Without them a quiet time could not be told from one the graph does not cover, and nothing would answer the pointer there.
export function everyBucket<B extends { at: string }>(buckets: B[], bucketSeconds: number, range: Range, empty: Omit<B, "at">): B[] {
  const width = bucketSeconds * 1000;
  const first = buckets[0];
  if (!first || !(width > 0)) return buckets;
  const held = new Map(buckets.map((b) => [Date.parse(b.at), b]));
  const offset = Date.parse(first.at) % width;
  const out: B[] = [];
  for (let t = Math.floor((range.from.getTime() - offset) / width) * width + offset; t < range.to.getTime(); t += width)
    out.push(held.get(t) ?? ({ ...empty, at: new Date(t).toISOString() } as B));
  return out;
}

// StackBars shows counts over time, each bar made of parts that add up to it, the first at the bottom.
export function StackBars({ title, unit, parts, times, bucketSeconds, range, height = 230 }: { title: string; unit: string; parts: BarPart[]; times: string[]; bucketSeconds: number; range: Range; height?: number }) {
  const id = useId();
  const from = range.from.getTime();
  const span = range.to.getTime() - from;
  const width = bucketSeconds * 1000;
  const share = (t: number) => Math.min(Math.max((t - from) / span, 0), 1);
  const at = times.map((t) => Date.parse(t));
  const totals = at.map((_, i) => parts.reduce((a, p) => a + (p.counts[i] ?? 0), 0));
  const sum = (counts: number[]) => counts.reduce((a, b) => a + b, 0);
  const day = (t: number) => (span > 24 * HOUR ? `${fmtDay(t)}, ` : "");
  return (
    <figure className="figure">
      <ul className="legend" aria-label="Legend">
        {parts.map((p) => (
          <li key={p.name}>
            <span className={`swatch ${p.colour}`} aria-hidden="true" />
            {p.name} <b>{fmtInt(sum(p.counts))}</b>
          </li>
        ))}
        <li>
          All <b>{fmtInt(sum(totals))}</b>
        </li>
      </ul>
      <Plot
        title={title}
        summary={`${title}, ${fmtRange(range)}: ${fmtInt(sum(totals))} in all, ${parts.map((p) => `${fmtInt(sum(p.counts))} ${p.name.toLowerCase()}`).join(", ")}.`}
        height={height}
        yAxis={{ ...axisOf("count", Math.max(...totals, 1), 3), name: `${unit} in ${bucketSeconds % 3600 === 0 ? `${bucketSeconds / 3600} h` : `${bucketSeconds / 60} min`}` }}
        xName="Time in UTC"
        xTicks={(w) => timeTicks(range, Math.max(2, Math.floor(w / (span > 24 * HOUR ? 130 : 90)))).map((t) => ({ x: share(t.at.getTime()), text: t.text }))}
        stops={at.map((t, i) => ({
          x: (share(t) + share(t + width)) / 2,
          when: `${day(t)}${fmtClock(t)} to ${fmtClock(t + width)} UTC`,
          rows: [...[...parts].reverse().map((p) => ({ name: p.name, value: fmtInt(p.counts[i] ?? 0), swatch: p.colour })), { name: "All", value: fmtInt(totals[i] ?? 0), swatch: "none" }],
        }))}
        marginTop={24}
      >
        {(box) => (
          <>
            <defs>
              {parts.map((p) => (
                <linearGradient key={p.name} id={`${id}-${p.colour}`} x1="0" y1="0" x2="0" y2="1">
                  <stop offset="0" className={`stop-${p.colour}`} stopOpacity=".75" />
                  <stop offset="1" className={`stop-${p.colour}`} stopOpacity=".25" />
                </linearGradient>
              ))}
            </defs>
            {at.map((t, i) => {
              const x = box.x(share(t)) + 1.5;
              const w = Math.max(box.x(share(t + width)) - x - 1.5, 1);
              let floor = 0;
              return (
                <g key={t}>
                  {parts.map((p) => {
                    const count = p.counts[i] ?? 0;
                    if (count === 0) return null;
                    const low = box.y(floor) - (floor > 0 ? 1.5 : 0);
                    floor += count;
                    const top = Math.min(box.y(floor), low - 2);
                    return (
                      <g key={p.name}>
                        <rect x={x} y={top} width={w} height={low - top} fill={`url(#${id}-${p.colour})`} />
                        <rect className={`cap ${p.colour}`} x={x} y={top} width={w} height={2} />
                      </g>
                    );
                  })}
                </g>
              );
            })}
          </>
        )}
      </Plot>
    </figure>
  );
}
