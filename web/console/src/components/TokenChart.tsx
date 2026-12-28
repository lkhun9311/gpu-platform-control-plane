import { useId } from "react";
import type { TenantUsage } from "../api/types";
import { fmtCompact, fmtInt } from "./common";
import { useWidth } from "./Plot";
import { niceTicks } from "./scale";

const SERIES = [
  { key: "inputTokens", label: "Input tokens", cls: "series-1" },
  { key: "outputTokens", label: "Output tokens", cls: "series-2" },
] as const;

const BAR = 18;
const ROW = 62;

// TokenChart draws input and output tokens per tenant as grouped horizontal bars on one shared axis.
// One axis on purpose: both series are tokens, so their lengths can be compared directly.
// Each bar carries its exact number, so there is nothing to look up by hovering.
export function TokenChart({ tenants }: { tenants: TenantUsage[] }) {
  const id = useId();
  const [ref, width] = useWidth(1100);
  const longest = Math.max(...tenants.map((t) => t.tenant.length));
  const left = Math.min(Math.max(longest * 9 + 14, 60), width * 0.32);
  const right = 110;
  const ticks = niceTicks(Math.max(...tenants.flatMap((t) => [t.inputTokens, t.outputTokens]), 1), width < 600 ? 2 : 5, true);
  const top = ticks[ticks.length - 1] ?? 1;
  const bottom = tenants.length * ROW;
  const x = (v: number) => left + (v / top) * Math.max(width - left - right, 1);
  // SVG text does not wrap or end itself, so a long name is cut here and the table has it whole.
  const room = Math.floor((left - 14) / 9);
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
      <div className="plot" ref={ref} style={{ height: bottom + 52 }}>
        <svg
          width={width}
          height={bottom + 52}
          role="img"
          aria-label={`Tokens per tenant: ${tenants
            .map((t) => `${t.tenant} ${fmtInt(t.inputTokens)} input, ${fmtInt(t.outputTokens)} output`)
            .join("; ")}`}
        >
          <defs>
            {SERIES.map((s) => (
              <linearGradient key={s.key} id={`${id}-${s.key}`}>
                <stop offset="0" className={`stop-${s.cls}`} stopOpacity=".55" />
                <stop offset="1" className={`stop-${s.cls}`} />
              </linearGradient>
            ))}
          </defs>
          {ticks.map((t) => (
            <g key={t}>
              <line className={t === 0 ? "base" : "grid"} x1={x(t)} x2={x(t)} y1={0} y2={bottom} />
              <text x={x(t)} y={bottom + 22} textAnchor="middle">
                {fmtCompact(t)}
              </text>
            </g>
          ))}
          {tenants.map((t, i) => (
            <g key={t.tenant}>
              <text className="row-name" x={left - 12} y={i * ROW + ROW / 2 + 5} textAnchor="end">
                {t.tenant.length > room ? `${t.tenant.slice(0, Math.max(room - 1, 1))}…` : t.tenant}
              </text>
              {SERIES.map((s, j) => {
                const y = i * ROW + ROW / 2 - BAR - 2 + j * (BAR + 4);
                return (
                  <g key={s.key}>
                    <rect fill={`url(#${id}-${s.key})`} x={left} y={y} width={Math.max(x(t[s.key]) - left, 1)} height={BAR} rx={3} />
                    <text className="latest" x={x(t[s.key]) + 8} y={y + BAR - 4}>
                      {fmtInt(t[s.key])}
                    </text>
                  </g>
                );
              })}
            </g>
          ))}
          <text className="axis-name" x={width - right} y={bottom + 46} textAnchor="end">
            Tokens in window
          </text>
        </svg>
      </div>
    </figure>
  );
}
