import { useId } from "react";
import { fmtCompact, fmtInt } from "./common";
import { useWidth } from "./Plot";
import { niceTicks } from "./scale";

export interface RowPart {
  name: string;
  // The colour's name in styles.css, or "free" for what nobody uses.
  colour: string;
  value: number;
}

export interface StackRow {
  name: string;
  parts: RowPart[];
  // The exact numbers, in words, under the bar.
  text: string;
}

const BAR = 30;
const ROW = 76;
// Where a row's name has no room beside its bar it goes above it.
const NAME = 28;

// StackRows draws each row as one horizontal bar made of parts that add up to it, all on one axis.
// Every bar carries its exact numbers, so there is nothing to look up by hovering.
export function StackRows({ label, axis, rows }: { label: string; axis: string; rows: StackRow[] }) {
  const id = useId();
  const [ref, width] = useWidth(1100);
  const narrow = width < 600;
  const longest = Math.max(...rows.map((r) => r.name.length), 1);
  const left = narrow ? 1 : Math.min(Math.max(longest * 9 + 14, 60), width * 0.32);
  const right = narrow ? 14 : 40;
  const lift = narrow ? NAME : 0;
  const totals = rows.map((r) => r.parts.reduce((a, p) => a + p.value, 0));
  const ticks = niceTicks(Math.max(...totals, 1), narrow ? 3 : 6, true);
  const top = ticks[ticks.length - 1] ?? 1;
  const bottom = rows.length * (ROW + lift);
  const x = (v: number) => left + (v / top) * Math.max(width - left - right, 1);
  // SVG text does not wrap or end itself, so a long name is cut here and the table has it whole.
  const room = Math.floor((narrow ? width : left - 14) / 9);
  const legend = new Map(rows.flatMap((r) => r.parts.filter((p) => p.value > 0).map((p) => [p.name, p.colour] as const)));
  const colours = [...new Set(legend.values())];
  return (
    <figure className="figure">
      <ul className="legend" aria-label="Legend">
        {[...legend].map(([name, colour]) => (
          <li key={name}>
            <span className={`swatch ${colour}`} aria-hidden="true" />
            {name}
          </li>
        ))}
      </ul>
      <div className="plot" ref={ref} style={{ height: bottom + 52 }}>
        <svg width={width} height={bottom + 52} role="img" aria-label={`${label}: ${rows.map((r) => `${r.name} ${r.text}`).join("; ")}`}>
          <defs>
            {colours.map((c) => (
              <linearGradient key={c} id={`${id}-${c}`}>
                <stop offset="0" className={`stop-${c}`} stopOpacity=".25" />
                <stop offset="1" className={`stop-${c}`} stopOpacity=".75" />
              </linearGradient>
            ))}
          </defs>
          {ticks.map((t) => (
            <g key={t}>
              <line className={t === 0 ? "base" : "grid"} x1={x(t)} x2={x(t)} y1={0} y2={bottom} />
              <text x={x(t)} y={bottom + 22} textAnchor={narrow && t === 0 ? "start" : "middle"}>
                {fmtCompact(t)}
              </text>
            </g>
          ))}
          {rows.map((r, i) => {
            const y = i * (ROW + lift) + 10 + lift;
            let from = 0;
            return (
              <g key={r.name}>
                <text className="row-name" x={narrow ? 0 : left - 12} y={narrow ? y - 9 : y + BAR / 2 + 5} textAnchor={narrow ? "start" : "end"}>
                  {r.name.length > room ? `${r.name.slice(0, Math.max(room - 1, 1))}…` : r.name}
                </text>
                {r.parts.map((p) => {
                  if (p.value <= 0) return null;
                  const start = x(from) + (from > 0 ? 1.5 : 0);
                  from += p.value;
                  const end = Math.max(x(from), start + 2);
                  return p.colour === "free" ? (
                    <rect key={p.name} className="free-bar" x={start + 0.5} y={y + 0.5} width={end - start - 1} height={BAR - 1} />
                  ) : (
                    <g key={p.name}>
                      <rect fill={`url(#${id}-${p.colour})`} x={start} y={y} width={end - start} height={BAR} />
                      <rect className={`cap ${p.colour}`} x={end - 2} y={y} width={2} height={BAR} />
                    </g>
                  );
                })}
                <text className="latest" x={left} y={y + BAR + 19}>
                  {r.text}
                </text>
              </g>
            );
          })}
          <text className="axis-name" x={width - right} y={bottom + 46} textAnchor="end">
            {axis}
          </text>
        </svg>
      </div>
    </figure>
  );
}

export const plural = (n: number, one: string, many = `${one}s`) => `${fmtInt(n)} ${n === 1 ? one : many}`;
