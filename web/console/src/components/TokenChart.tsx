import type { TenantUsage } from "../api/types";
import { fmtCompact, fmtInt } from "./common";

const SERIES = [
  { key: "inputTokens", label: "Input tokens", cls: "series-1" },
  { key: "outputTokens", label: "Output tokens", cls: "series-2" },
] as const;

// TokenChart draws input and output tokens per tenant as grouped horizontal bars on one shared axis.
// One axis on purpose: both series are tokens, so their lengths can be compared directly.
export function TokenChart({ tenants }: { tenants: TenantUsage[] }) {
  // The chart spans a full-width panel, so its coordinate width is close to that panel's pixel width and text keeps the size of the rest of the page.
  const W = 1100;
  const rowH = 44;
  const left = 120;
  const right = 72;
  const top = 8;
  const H = top + tenants.length * rowH + 28;
  const max = Math.max(...tenants.flatMap((t) => [t.inputTokens, t.outputTokens]), 1);
  const x = (v: number) => left + (v / max) * (W - left - right);
  return (
    <figure className="figure">
      <ul className="legend" aria-label="Legend">
        {SERIES.map((s) => (
          <li key={s.key}>
            <span className={`swatch ${s.cls}`} aria-hidden="true" />
            {s.label}
          </li>
        ))}
      </ul>
      <svg
        className="chart"
        viewBox={`0 0 ${W} ${H}`}
        role="img"
        aria-label={`Tokens per tenant: ${tenants
          .map((t) => `${t.tenant} ${fmtInt(t.inputTokens)} input, ${fmtInt(t.outputTokens)} output`)
          .join("; ")}`}
      >
        {tenants.map((t, i) => {
          const y0 = top + i * rowH;
          return (
            <g key={t.tenant}>
              <text className="tick" x={left - 8} y={y0 + rowH / 2 + 4} textAnchor="end">
                {t.tenant}
              </text>
              {SERIES.map((s, j) => {
                const v = t[s.key];
                const y = y0 + 6 + j * 16;
                return (
                  <g key={s.key}>
                    <rect className={`bar ${s.cls}`} x={left} y={y} width={Math.max(x(v) - left, 1)} height={14} />
                    <text className="tick" x={x(v) + 6} y={y + 11}>
                      {fmtCompact(v)}
                    </text>
                  </g>
                );
              })}
            </g>
          );
        })}
        <line className="grid" x1={left} x2={left} y1={top} y2={H - 28} />
        <text className="axis-title" x={left + (W - left - right) / 2} y={H - 6} textAnchor="middle">
          Tokens in window
        </text>
      </svg>
    </figure>
  );
}
