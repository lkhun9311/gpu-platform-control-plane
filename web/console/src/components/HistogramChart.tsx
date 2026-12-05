import type { Histogram } from "../api/types";
import { fmtInt, fmtSeconds } from "./common";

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

const W = 640;
const H = 240;
const PAD = { left: 70, right: 12, top: 40, bottom: 52 };
// Below this band width neighbouring bucket labels collide, so every other one is drawn.
const MIN_LABEL_BAND = 44;

// markerX places a quantile inside its bucket's band in proportion to where it sits between the bucket's bounds.
// That is the same linear interpolation histogram_quantile uses, so the marker lands where Prometheus put the value.
export function markerX(rows: BucketRow[], seconds: number, band: number): number | null {
  const i = rows.findIndex((r) => seconds <= r.upper);
  if (i < 0) return null;
  const r = rows[i];
  if (!r) return null;
  const frac = r.upper === Number.POSITIVE_INFINITY ? 0 : (seconds - r.lower) / (r.upper - r.lower || 1);
  return PAD.left + band * (i + Math.min(Math.max(frac, 0), 1));
}

export function HistogramChart({ h, unitLabel, title }: { h: Histogram; unitLabel: string; title: string }) {
  const rows = perBucket(h);
  const innerW = W - PAD.left - PAD.right;
  const innerH = H - PAD.top - PAD.bottom;
  const band = innerW / Math.max(rows.length, 1);
  const max = Math.max(...rows.map((r) => r.count), 1);
  const y = (v: number) => PAD.top + innerH - (v / max) * innerH;
  const ticks = [0, max / 2, max];
  const markers = h.quantiles
    .filter((q) => q.seconds !== null)
    .map((q, i) => ({ q, x: markerX(rows, q.seconds as number, band), row: i }));
  return (
    <svg
      className="chart"
      viewBox={`0 0 ${W} ${H}`}
      role="img"
      aria-label={`${title}: ${fmtInt(h.count)} ${unitLabel} by latency bucket, ${h.quantiles
        .map((q) => `p${Math.round(q.q * 100)} ${fmtSeconds(q.seconds)}`)
        .join(", ")}`}
    >
      {ticks.map((t) => (
        <g key={t}>
          <line className="grid" x1={PAD.left} x2={W - PAD.right} y1={y(t)} y2={y(t)} />
          <text className="tick" x={PAD.left - 6} y={y(t) + 4} textAnchor="end">
            {fmtInt(t)}
          </text>
        </g>
      ))}
      {rows.map((r, i) => {
        const top = y(r.count);
        return (
          <g key={r.label}>
            <rect className="bar" x={PAD.left + band * i + 2} y={top} width={Math.max(band - 4, 1)} height={PAD.top + innerH - top} />
            {(band >= MIN_LABEL_BAND || i % 2 === 0 || i === rows.length - 1) && (
              <text className="tick" x={PAD.left + band * i + band / 2} y={H - PAD.bottom + 16} textAnchor="middle">
                {r.label.replace("≤ ", "")}
              </text>
            )}
          </g>
        );
      })}
      {markers.map(({ q, x, row }) =>
        x === null ? null : (
          <g key={q.q} className={`marker marker-${row}`}>
            <line x1={x} x2={x} y1={16 + row * 12} y2={PAD.top + innerH} />
            {/* Each label gets its own row, so p95 and p99 stay readable when they fall in the same bucket. */}
            <text x={x} y={12 + row * 12} textAnchor="middle">
              p{Math.round(q.q * 100)} {fmtSeconds(q.seconds)}
            </text>
          </g>
        ),
      )}
      <text className="axis-title" x={PAD.left + innerW / 2} y={H - 8} textAnchor="middle">
        Latency bucket (upper bound)
      </text>
      <text className="axis-title" transform={`translate(14 ${PAD.top + innerH / 2}) rotate(-90)`} textAnchor="middle">
        {unitLabel}
      </text>
    </svg>
  );
}
