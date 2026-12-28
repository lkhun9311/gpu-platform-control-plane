import { useId } from "react";
import type { LogAnswer } from "../api/types";
import { HOUR, fmtClock, fmtDay, fmtRange, type Range } from "../time";
import { fmtInt } from "./common";
import { Plot } from "./Plot";
import { axisOf, timeTicks } from "./scale";

// LogBars shows how many lines were written over time, with the lines of requests that were cut short on top of the rest.
export function LogBars({ buckets, bucketSeconds, range }: Pick<LogAnswer, "buckets" | "bucketSeconds"> & { range: Range }) {
  const id = useId();
  const from = range.from.getTime();
  const span = range.to.getTime() - from;
  const times = buckets.map((b) => Date.parse(b.at));
  const width = bucketSeconds * 1000;
  const share = (t: number) => Math.min(Math.max((t - from) / span, 0), 1);
  const total = buckets.reduce((a, b) => a + b.lines, 0);
  const cut = buckets.reduce((a, b) => a + b.cutShort, 0);
  const day = (t: number) => (span > 24 * HOUR ? `${fmtDay(t)}, ` : "");
  return (
    <figure className="figure">
      <ul className="legend" aria-label="Legend">
        <li>
          <span className="swatch bar" aria-hidden="true" />
          Other lines
        </li>
        <li>
          <span className="swatch bad" aria-hidden="true" />
          Lines that say a request was cut short
        </li>
      </ul>
      <Plot
        title="Log lines over time"
        summary={`Log lines, ${fmtRange(range)}: ${fmtInt(total)} in all, ${fmtInt(cut)} say that a request was cut short.`}
        height={220}
        yAxis={{ ...axisOf("count", Math.max(...buckets.map((b) => b.lines), 1), 3), name: "Lines" }}
        xName="Time in UTC"
        xTicks={(w) => timeTicks(range, Math.max(2, Math.floor(w / (span > 24 * HOUR ? 130 : 90)))).map((t) => ({ x: share(t.at.getTime()), text: t.text }))}
        stops={buckets.map((b, i) => {
          const t = times[i] ?? 0;
          return {
            x: (share(t) + share(t + width)) / 2,
            when: `${day(t)}${fmtClock(t)} to ${fmtClock(t + width)} UTC`,
            rows: [
              { name: "Lines", value: fmtInt(b.lines) },
              { name: "say cut short", value: fmtInt(b.cutShort), swatch: "bad" },
            ],
          };
        })}
        marginTop={24}
      >
        {(box) => (
          <>
            <defs>
              <linearGradient id={`${id}-lines`} x1="0" y1="0" x2="0" y2="1">
                <stop offset="0" className="stop-lines" />
                <stop offset="1" className="stop-lines" stopOpacity=".65" />
              </linearGradient>
              <linearGradient id={`${id}-cut`} x1="0" y1="0" x2="0" y2="1">
                <stop offset="0" className="stop-bad" />
                <stop offset="1" className="stop-bad" stopOpacity=".75" />
              </linearGradient>
            </defs>
            {buckets.map((b, i) => {
              const t = times[i] ?? 0;
              const x = box.x(share(t)) + 1.5;
              const w = Math.max(box.x(share(t + width)) - x - 1.5, 1);
              // A source that counts the two apart would give more cut lines than lines, and a bar cannot be shorter than nothing.
              const rest = Math.max(b.lines - b.cutShort, 0);
              const top = box.y(rest + b.cutShort);
              const middle = box.y(rest);
              return (
                <g key={b.at}>
                  {rest > 0 && <rect x={x} y={middle} width={w} height={box.bottom - middle} rx={1.5} fill={`url(#${id}-lines)`} />}
                  {b.cutShort > 0 && <rect x={x} y={top} width={w} height={Math.max(middle - top - 1.5, 1)} rx={1.5} fill={`url(#${id}-cut)`} />}
                </g>
              );
            })}
          </>
        )}
      </Plot>
    </figure>
  );
}
