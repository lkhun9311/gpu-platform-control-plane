import { useId } from "react";
import type { Histogram } from "../api/types";
import { fmtInt, fmtSeconds } from "./common";
import { Plot } from "./Plot";
import { axisOf } from "./scale";

export interface BucketRow {
  // Upper bound in seconds; Infinity for the +Inf bucket.
  upper: number;
  lower: number;
  label: string;
  count: number;
}

function bound(le: string): number {
  return le === "+Inf" ? Number.POSITIVE_INFINITY : Number(le);
}

// perBucket turns Prometheus's cumulative counts into the count that fell in each bucket.
export function perBucket(h: Histogram): BucketRow[] {
  let lower = 0;
  let prev = 0;
  return h.buckets.map((b) => {
    const upper = bound(b.le);
    const row: BucketRow = {
      lower,
      upper,
      label: upper === Number.POSITIVE_INFINITY ? `> ${fmtSeconds(lower)}` : `≤ ${fmtSeconds(upper)}`,
      count: Math.max(b.cumulative - prev, 0),
    };
    lower = upper;
    prev = b.cumulative;
    return row;
  });
}

// markerX places a quantile inside its bucket's band in proportion to where it sits between the bucket's bounds.
// That is the same linear interpolation histogram_quantile uses, so the marker lands where Prometheus put the value.
// It counts from the left edge of the first band.
export function markerX(rows: BucketRow[], seconds: number, band: number): number | null {
  const i = rows.findIndex((r) => seconds <= r.upper);
  if (i < 0) return null;
  const r = rows[i];
  if (!r) return null;
  const frac = r.upper === Number.POSITIVE_INFINITY ? 0 : (seconds - r.lower) / (r.upper - r.lower || 1);
  return band * (i + Math.min(Math.max(frac, 0), 1));
}

// Narrower than this, the names of neighbouring buckets run into each other.
const LABEL_WIDTH = 52;

export function HistogramChart({ h, unitLabel, title }: { h: Histogram; unitLabel: string; title: string }) {
  const id = useId();
  const rows = perBucket(h);
  const n = Math.max(rows.length, 1);
  const axis = { ...axisOf("count", Math.max(...rows.map((r) => r.count), 1), 4), name: unitLabel };
  const markers = h.quantiles.flatMap((q) => (q.seconds === null ? [] : [{ q: q.q, seconds: q.seconds }]));
  return (
    <Plot
      title={title}
      summary={`${title}: ${fmtInt(h.count)} ${unitLabel} by latency bucket, ${h.quantiles
        .map((q) => `p${Math.round(q.q * 100)} ${fmtSeconds(q.seconds)}`)
        .join(", ")}`}
      height={320}
      yAxis={axis}
      xName="Latency bucket (upper bound)"
      xTicks={(w) => {
        const every = Math.ceil(LABEL_WIDTH / (w / n));
        return rows.flatMap((r, i) => (i % every === 0 ? [{ x: (i + 0.5) / n, text: r.label.replace("≤ ", "") }] : []));
      }}
      stops={rows.map((r, i) => ({
        x: (i + 0.5) / n,
        when: r.label,
        rows: [
          { name: unitLabel, value: fmtInt(r.count) },
          { name: "Share", value: h.count > 0 ? `${((r.count / h.count) * 100).toFixed(1)}%` : "—" },
        ],
      }))}
      marginTop={30 + markers.length * 20}
    >
      {(box) => {
        const band = (box.right - box.left) / n;
        return (
          <>
            <defs>
              <linearGradient id={id} x1="0" y1="0" x2="0" y2="1">
                <stop offset="0" className="stop-bar" />
                <stop offset="1" className="stop-bar" stopOpacity=".55" />
              </linearGradient>
            </defs>
            {rows.map((r, i) => (
              <rect
                key={r.label}
                x={box.left + band * i + 2}
                y={box.y(r.count)}
                width={Math.max(band - 4, 1)}
                height={Math.max(box.bottom - box.y(r.count), 0)}
                rx={2}
                fill={`url(#${id})`}
              />
            ))}
            {markers.map(({ q, seconds }, row) => {
              const at = markerX(rows, seconds, band);
              if (at === null) return null;
              const x = box.left + at;
              const y = 32 + row * 20;
              return (
                // Each label gets its own row, so p95 and p99 stay readable when they fall in the same bucket.
                <g key={q} className="mark">
                  <line x1={x} x2={x} y1={y - 4} y2={box.bottom} />
                  <circle cx={x} cy={y - 5} r="4" />
                  <text x={at > (box.right - box.left) / 2 ? x - 9 : x + 9} y={y} textAnchor={at > (box.right - box.left) / 2 ? "end" : "start"}>
                    p{Math.round(q * 100)} {fmtSeconds(seconds)}
                  </text>
                </g>
              );
            })}
          </>
        );
      }}
    </Plot>
  );
}
