import type { Step, Scale } from "../incident";
import { fmtMs } from "../request-words";
import { fmtMillis, fmtSpan, fmtWhen } from "../time";
import { niceTicks } from "./scale";

const pct = (n: number) => `${Math.min(Math.max(n * 100, 0), 100).toFixed(2)}%`;

// Waterfall draws the steps of one request against the time since its first.
export function Waterfall({ steps, scale }: { steps: Step[]; scale: Scale }) {
  // The last tick is the first round number past the end, so the longest bar never touches the edge.
  const ticks = niceTicks(scale.ms, 4);
  const top = ticks[ticks.length - 1] ?? scale.ms;
  const failing = steps.filter((s) => s.bad && s.ms !== null);
  // The outermost failing span fails because an inner one did, so it is drawn softer and the inner one stands out.
  const outer = failing.length > 1 ? failing.reduce((a, b) => ((b.ms ?? 0) > (a.ms ?? 0) ? b : a)) : undefined;
  return (
    <div className="waterfall">
      <div className="waterfall-axis" aria-hidden="true">
        <div>
          {ticks.map((t) => (
            <span key={t} style={{ left: pct(t / top) }}>
              {top < 1000 ? `${t}ms` : `${t / 1000}s`}
            </span>
          ))}
        </div>
      </div>
      <ol aria-label="What happened, in order">
        {steps.map((s, i) => {
          const start = s.at - scale.from;
          const share = start / top;
          const inside = Number.isFinite(start) && start >= 0 && start + (s.ms ?? 0) <= top;
          const wide = (s.ms ?? 0) / top > 0.16;
          return (
            <li key={i} title={s.text}>
              <span className="sub">{s.kind}</span>
              <span className="wrap">{s.name}</span>
              <div className={`track${inside ? "" : " track-off"}`} style={{ backgroundSize: `${100 / Math.max(ticks.length - 1, 1)}% 100%` }}>
                {!inside && <span className="sub">{Number.isFinite(start) && s.at > 0 ? `${fmtWhen(s.at)}, ${fmtSpan(start)} ${start < 0 ? "before" : "later"}` : "At a time that is not known"}</span>}
                {inside && s.ms === null && (
                  <>
                    <i className={s.bad ? "bad" : undefined} style={{ left: pct(share) }} />
                    <span className="visually-hidden">at {fmtMillis(s.at)} UTC</span>
                  </>
                )}
                {inside && s.ms !== null && (
                  <>
                    <b className={s === outer ? "soft" : s.bad ? "bad" : undefined} style={{ left: pct(share), width: `max(4px, ${pct(s.ms / top)})` }}>
                      {wide && fmtMs(s.ms)}
                    </b>
                    {!wide && (
                      <em className={share > 0.8 ? "before" : undefined} style={share > 0.8 ? { right: pct(1 - share) } : { left: pct(share + s.ms / top) }}>
                        {fmtMs(s.ms)}
                      </em>
                    )}
                  </>
                )}
              </div>
            </li>
          );
        })}
      </ol>
    </div>
  );
}
