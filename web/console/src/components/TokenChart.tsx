import { useId } from "react";
import type { TenantUsage } from "../api/types";
import { fmtCompact, fmtInt } from "./common";
import { useWidth } from "./Plot";
import { niceTicks } from "./scale";

const SERIES = [
  { key: "inputTokens", label: "Input tokens", cls: "part-1" },
  { key: "outputTokens", label: "Output tokens", cls: "part-2" },
] as const;

const BAR = 30;
const ROW = 74;

// TokenChart draws the tokens of each tenant as one horizontal bar, made of its input and its output tokens.
// Each bar carries its exact numbers, so there is nothing to look up by hovering.
export function TokenChart({ tenants }: { tenants: TenantUsage[] }) {
  const id = useId();
  const [ref, width] = useWidth(1100);
  const longest = Math.max(...tenants.map((t) => t.tenant.length));
  const left = Math.min(Math.max(longest * 9 + 14, 60), width * 0.32);
  const right = 70;
  const ticks = niceTicks(Math.max(...tenants.map((t) => t.inputTokens + t.outputTokens), 1), width < 600 ? 2 : 5, true);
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
                <stop offset="0" className={`stop-${s.cls}`} stopOpacity=".25" />
                <stop offset="1" className={`stop-${s.cls}`} stopOpacity=".75" />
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
              <text className="row-name" x={left - 12} y={i * ROW + BAR + 6} textAnchor="end">
                {t.tenant.length > room ? `${t.tenant.slice(0, Math.max(room - 1, 1))}…` : t.tenant}
              </text>
              {SERIES.map((s, j) => {
                const start = j === 0 ? left : x(t.inputTokens) + 1.5;
                const end = Math.max(x(j === 0 ? t.inputTokens : t.inputTokens + t.outputTokens), start + 1);
                return (
                  <g key={s.key}>
                    <rect fill={`url(#${id}-${s.key})`} x={start} y={i * ROW + 10} width={end - start} height={BAR} />
                    <rect className={`cap ${s.cls}`} x={end - 2} y={i * ROW + 10} width={2} height={BAR} />
                  </g>
                );
              })}
              <text className="latest" x={left} y={i * ROW + BAR + 28}>
                {fmtInt(t.inputTokens)} input + {fmtInt(t.outputTokens)} output
              </text>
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
