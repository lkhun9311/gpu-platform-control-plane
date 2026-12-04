import { useState } from "react";
import type { ConsoleApi } from "../api/client";
import { SLO_METRICS } from "../api/prometheus";
import { SLO_WINDOWS, type Histogram, type SloWindow } from "../api/types";
import {
  EmptyState,
  ErrorState,
  KpiRow,
  LoadingState,
  PageHeader,
  SourceBadge,
  Term,
  Updated,
  fmtCompact,
  fmtInt,
  fmtSeconds,
  splitSeconds,
  useViewToggle,
  type Kpi,
} from "../components/common";
import { HistogramChart, perBucket } from "../components/HistogramChart";
import type { GlossaryKey } from "../glossary";
import { usePoll } from "../usePoll";

export { perBucket };

export const SLO_POLL_MS = 30000;

const META: Record<string, { title: string; term: GlossaryKey; counts: string; short: string }> = {
  [SLO_METRICS[0]]: { title: "Time to first content", term: "firstContent", counts: "Streams", short: "First content" },
  [SLO_METRICS[1]]: { title: "Inter-event gap", term: "gap", counts: "Gaps", short: "Inter-event gap" },
  [SLO_METRICS[2]]: { title: "Admission wait", term: "admissionWait", counts: "Requests", short: "Admission wait" },
};

function meta(metric: string) {
  return META[metric] ?? { title: metric, term: "percentile" as GlossaryKey, counts: "Observations", short: metric };
}

function p(h: Histogram | undefined, q: number): number | null {
  if (!h || h.count === 0) return null;
  return h.quantiles.find((x) => x.q === q)?.seconds ?? null;
}

function BucketTable({ h }: { h: Histogram }) {
  const rows = perBucket(h);
  const m = meta(h.metric);
  return (
    <div className="table-wrap">
      <table className="buckets">
        <caption className="visually-hidden">{m.title}: observations per bucket</caption>
        <thead>
          <tr>
            <th scope="col">Bucket</th>
            <th scope="col">{m.counts}</th>
            <th scope="col">Share</th>
          </tr>
        </thead>
        <tbody>
          {rows.map((r) => (
            <tr key={r.label}>
              <th scope="row" className="mono">
                {r.label}
              </th>
              <td className="num">{fmtInt(r.count)}</td>
              <td className="num">{h.count > 0 ? `${((r.count / h.count) * 100).toFixed(1)}%` : "—"}</td>
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  );
}

function HistogramPanel({ h }: { h: Histogram }) {
  const m = meta(h.metric);
  const [asTable, toggle] = useViewToggle();
  const headingId = `h-${h.metric}`;
  let body;
  if (!h.sampled) {
    body = (
      <EmptyState title="No samples in this window">
        Prometheus holds no sample of <span className="mono">{h.metric}</span> in the window. Either the gateway it scrapes
        does not export this histogram yet, or it was not scraped in that time.
      </EmptyState>
    );
  } else if (h.count === 0) {
    body = <EmptyState title="No traffic in this window">The metric is scraped, but no request was observed.</EmptyState>;
  } else {
    body = (
      <>
        <dl className="quantiles">
          <div>
            <dt>{m.counts}</dt>
            <dd>{fmtInt(h.count)}</dd>
          </div>
          {h.quantiles.map((q) => (
            <div key={q.q}>
              <dt>p{Math.round(q.q * 100)}</dt>
              <dd>{fmtSeconds(q.seconds)}</dd>
            </div>
          ))}
        </dl>
        {asTable ? <BucketTable h={h} /> : <HistogramChart h={h} unitLabel={m.counts} title={m.title} />}
      </>
    );
  }
  return (
    <article className="panel" aria-labelledby={headingId}>
      <div className="panel-head">
        <h3 id={headingId}>
          <Term k={m.term}>{m.title}</Term>
        </h3>
        {h.sampled && h.count > 0 && toggle}
      </div>
      <p className="sub mono">{h.metric}</p>
      {body}
    </article>
  );
}

function kpis(hs: Histogram[]): Kpi[] {
  const by = (m: string) => hs.find((h) => h.metric === m);
  const tile = (metric: string, label: Kpi["label"], hint: string): Kpi => {
    const v = splitSeconds(p(by(metric), 0.95));
    return { label, value: v.value, unit: v.unit, hint };
  };
  const streams = by(SLO_METRICS[0]);
  return [
    tile(SLO_METRICS[0], <>p95 <Term k="ttft">time to first content</Term></>, "95 in 100 streams started faster"),
    tile(SLO_METRICS[1], <>p95 <Term k="gap">inter-event gap</Term></>, "how smoothly text keeps flowing"),
    tile(SLO_METRICS[2], <>p95 <Term k="admission">admission</Term> wait</>, "time held before reaching a model"),
    {
      label: "Streams measured",
      value: streams && streams.count > 0 ? fmtCompact(streams.count) : "—",
      hint: "estimated from Prometheus increase()",
    },
  ];
}

export function Slo({ api }: { api: ConsoleApi }) {
  const [window, setWindow] = useState<SloWindow>("1h");
  const poll = usePoll((signal) => api.getSlo(window, signal), SLO_POLL_MS, `slo:${window}`);
  const snap = poll.data?.data;
  return (
    <section aria-labelledby="slo-h" data-state={snap ? "ready" : "loading"}>
      <PageHeader title="SLO" headline="How fast answers start and keep flowing, measured at the gateway.">
        <fieldset className="segmented">
          <legend className="visually-hidden">Window</legend>
          {SLO_WINDOWS.map((w) => (
            <label key={w}>
              <input type="radio" name="slo-window" checked={window === w} onChange={() => setWindow(w)} />
              {w}
            </label>
          ))}
        </fieldset>
      </PageHeader>
      <div className="toolbar">
        <SourceBadge source={poll.data?.source} />
        <Updated at={poll.updatedAt} loading={poll.loading} onRefresh={poll.refresh} />
      </div>
      {poll.error && <ErrorState error={poll.error} stale={snap !== undefined} onRetry={poll.refresh} />}
      {snap === undefined && poll.loading && <LoadingState label="Querying Prometheus" />}
      {snap && (
        <>
          <KpiRow items={kpis(snap.histograms)} />
          <div className="panels">
            {snap.histograms.map((h) => (
              <HistogramPanel key={h.metric} h={h} />
            ))}
          </div>
          <p className="footnote">
            <Term k="percentile" /> are histogram_quantile estimates interpolated inside a bucket; bucket counts come from
            increase() over {snap.window}, which extrapolates to the window edges.
          </p>
        </>
      )}
    </section>
  );
}
