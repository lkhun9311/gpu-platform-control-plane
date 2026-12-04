import { useState } from "react";
import type { ConsoleApi } from "../api/client";
import { SLO_WINDOWS, type Histogram, type SloWindow } from "../api/types";
import { Empty, ErrorNotice, SourceBadge, Updated, fmtInt, fmtSeconds } from "../components/common";
import { usePoll } from "../usePoll";

export const SLO_POLL_MS = 30000;

const TITLES: Record<string, { title: string; what: string }> = {
  gpuaas_gateway_time_to_first_content_seconds: {
    title: "Time to first content",
    what: "Handler entry to the flush of the first event carrying content; 2xx event streams only; gateway-side.",
  },
  gpuaas_gateway_inter_chunk_gap_seconds: {
    title: "Inter-event gap",
    what: "Between flushes of consecutive content events in one stream; not time per output token.",
  },
  gpuaas_gateway_admission_wait_seconds: {
    title: "Admission wait",
    what: "How long the admission decision took; for a holding admitter, how long the request was held.",
  },
};

// perBucket turns Prometheus's cumulative counts into the count that fell in each bucket.
export function perBucket(h: Histogram): { range: string; count: number }[] {
  let prevLe = "0";
  let prev = 0;
  return h.buckets.map((b) => {
    const row = { range: `${prevLe}–${b.le}s`, count: Math.max(b.cumulative - prev, 0) };
    prevLe = b.le;
    prev = b.cumulative;
    return row;
  });
}

function HistogramCard({ h }: { h: Histogram }) {
  const meta = TITLES[h.metric] ?? { title: h.metric, what: "" };
  const headingId = `h-${h.metric}`;
  let body;
  if (!h.exported) {
    body = (
      <Empty>
        Prometheus has no series named <span className="mono">{h.metric}</span>. The gateway it scrapes does not export
        this histogram.
      </Empty>
    );
  } else if (h.count === 0) {
    body = <Empty>No observations in this window.</Empty>;
  } else {
    const rows = perBucket(h);
    const max = Math.max(...rows.map((r) => r.count), 1);
    body = (
      <>
        <dl className="quantiles">
          <div>
            <dt>Observations</dt>
            <dd>{fmtInt(h.count)}</dd>
          </div>
          {h.quantiles.map((q) => (
            <div key={q.q}>
              <dt>p{Math.round(q.q * 100)}</dt>
              <dd>{fmtSeconds(q.seconds)}</dd>
            </div>
          ))}
        </dl>
        <p className="sub">
          Quantiles are histogram_quantile estimates interpolated inside a bucket; the bucket counts below are what was
          recorded.
        </p>
        <div className="table-wrap">
          <table className="buckets">
            <caption className="visually-hidden">{meta.title} observations per bucket</caption>
            <thead>
              <tr>
                <th scope="col">Bucket</th>
                <th scope="col">Count</th>
                <th scope="col">
                  <span className="visually-hidden">Share</span>
                </th>
              </tr>
            </thead>
            <tbody>
              {rows.map((r) => (
                <tr key={r.range}>
                  <th scope="row" className="mono">
                    {r.range}
                  </th>
                  <td className="num">{fmtInt(r.count)}</td>
                  <td className="bar-cell" aria-hidden="true">
                    <span className="bar" style={{ width: `${(r.count / max) * 100}%` }} />
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      </>
    );
  }
  return (
    <article className="card" aria-labelledby={headingId}>
      <h3 id={headingId}>{meta.title}</h3>
      <p className="sub">
        <span className="mono">{h.metric}</span> — {meta.what}
      </p>
      {body}
    </article>
  );
}

export function Slo({ api }: { api: ConsoleApi }) {
  const [window, setWindow] = useState<SloWindow>("1h");
  const poll = usePoll((signal) => api.getSlo(window, signal), SLO_POLL_MS, `slo:${window}`);
  const snap = poll.data?.data;
  return (
    <section aria-labelledby="slo-h">
      <h2 id="slo-h">SLO</h2>
      <fieldset className="segmented">
        <legend>Window</legend>
        {SLO_WINDOWS.map((w) => (
          <label key={w}>
            <input type="radio" name="slo-window" checked={window === w} onChange={() => setWindow(w)} />
            {w}
          </label>
        ))}
      </fieldset>
      <SourceBadge source={poll.data?.source} />
      <Updated at={poll.updatedAt} loading={poll.loading} onRefresh={poll.refresh} />
      {poll.error && <ErrorNotice error={poll.error} stale={snap !== undefined} />}
      {snap === undefined && poll.loading && <p role="status">Querying Prometheus…</p>}
      {snap && (
        <>
          <p className="sub">
            Counts come from increase() over {snap.window}, which extrapolates to the window edges, so they are rounded
            estimates.
          </p>
          <div className="cards">
            {snap.histograms.map((h) => (
              <HistogramCard key={h.metric} h={h} />
            ))}
          </div>
        </>
      )}
    </section>
  );
}
