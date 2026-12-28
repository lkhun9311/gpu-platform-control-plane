import { useState } from "react";
import type { ConsoleApi } from "../api/client";
import type { TenantUsage, UsageReport } from "../api/types";
import {
  EmptyState,
  ErrorState,
  Facts,
  KpiRow,
  LoadingState,
  PageHeader,
  SourceBadge,
  StatusPill,
  Term,
  Updated,
  fmtCompact,
  fmtInt,
  fmtSeconds,
  fmtSmallUsd,
  useViewToggle,
} from "../components/common";
import { TokenChart } from "../components/TokenChart";
import { usePoll } from "../usePoll";
import { useRequestUsage } from "../useRequestUsage";

export const USAGE_POLL_MS = 60000;

const WINDOWS = [
  { label: "1h", ms: 3600e3 },
  { label: "24h", ms: 24 * 3600e3 },
  { label: "7d", ms: 7 * 24 * 3600e3 },
] as const;

const usd = new Intl.NumberFormat("en-US", { style: "currency", currency: "USD", maximumFractionDigits: 2 });

// tokenCoverage says how many of a tenant's requests carry engine-reported tokens.
// Only engine_final and engine_partial records carry tokens, so the token columns undercount by the rest.
export function tokenCoverage(t: TenantUsage): number | null {
  if (t.requests === 0 || t.engineFinal === null || t.enginePartial === null) return null;
  return (t.engineFinal + t.enginePartial) / t.requests;
}

function pct(v: number | null): string {
  return v === null ? "—" : `${(v * 100).toFixed(1)}%`;
}

function counted(t: TenantUsage): string {
  if (t.engineFinal === null || t.enginePartial === null || t.estimated === null || t.unknown === null) return "not reported";
  return `${fmtInt(t.engineFinal)} final, ${fmtInt(t.enginePartial)} partial, ${fmtInt(t.estimated)} estimated, ${fmtInt(t.unknown)} unknown`;
}

// sumKnown is null when any tenant's figure is, because a sum over the rest would pass for the whole.
function sumKnown(tenants: TenantUsage[], f: (t: TenantUsage) => number | null): number | null {
  return tenants.reduce<number | null>((a, t) => {
    const v = f(t);
    return a === null || v === null ? null : a + v;
  }, 0);
}

function Table({ tenants }: { tenants: TenantUsage[] }) {
  return (
    <div className="table-wrap">
      <table>
        <caption className="visually-hidden">Usage per tenant</caption>
        <thead>
          <tr>
            <th scope="col">Tenant</th>
            <th scope="col">Requests</th>
            <th scope="col">Input tokens</th>
            <th scope="col">Output tokens</th>
            <th scope="col">
              <Term k="tokenCoverage" />
            </th>
            <th scope="col">Cost (USD)</th>
          </tr>
        </thead>
        <tbody>
          {tenants.map((t) => (
            <tr key={t.tenant}>
              <th scope="row">{t.tenant}</th>
              <td className="num">{fmtInt(t.requests)}</td>
              <td className="num">{fmtInt(t.inputTokens)}</td>
              <td className="num">{fmtInt(t.outputTokens)}</td>
              <td className="num">
                {pct(tokenCoverage(t))}
                <div className="sub">{counted(t)}</div>
              </td>
              <td className="num">
                {t.costUSD === null ? "unknown" : usd.format(t.costUSD)}
                {t.unpriced !== null && t.unpriced > 0 && <div className="sub">{fmtInt(t.unpriced)} unpriced records left out</div>}
              </td>
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  );
}

function totals(r: UsageReport) {
  const sum = (f: (t: TenantUsage) => number) => r.tenants.reduce((a, t) => a + f(t), 0);
  const requests = sum((t) => t.requests);
  const exact = sumKnown(r.tenants, (t) => (t.engineFinal === null || t.enginePartial === null ? null : t.engineFinal + t.enginePartial));
  const priced = r.tenants.filter((t) => t.costUSD !== null);
  return {
    requests,
    tokens: sum((t) => t.inputTokens + t.outputTokens),
    output: sum((t) => t.outputTokens),
    covered: requests === 0 || exact === null ? null : exact / requests,
    cost: priced.length === 0 ? null : priced.reduce((a, t) => a + (t.costUSD ?? 0), 0),
    // Counted per record, because a tenant with some priced records has a non-null cost that still leaves the rest out.
    unpricedRecords: sumKnown(r.tenants, (t) => t.unpriced),
  };
}

function Report({ api, windowMs, windowLabel }: { api: ConsoleApi; windowMs: number; windowLabel: string }) {
  const [asTable, toggle] = useViewToggle();
  const poll = usePoll(
    (signal) => {
      const to = new Date();
      return api.getUsage(new Date(to.getTime() - windowMs), to, signal);
    },
    USAGE_POLL_MS,
    `usage:${windowMs}`,
  );
  const report = poll.data?.data;
  const t = report ? totals(report) : undefined;
  const missingPrices = (t?.unpricedRecords ?? 0) > 0;
  return (
    <div className="stack" data-state={report ? "ready" : "loading"}>
      <div className="toolbar">
        <SourceBadge source={poll.data?.source} />
        <Updated at={poll.updatedAt} loading={poll.loading} onRefresh={poll.refresh} />
      </div>
      {poll.error && <ErrorState error={poll.error} staleSince={poll.updatedAt} onRetry={poll.refresh} />}
      {report === undefined && poll.loading && <LoadingState label="Loading the usage report" />}
      {report && t && (
        <>
          <KpiRow
            items={[
              { label: "Requests", value: fmtCompact(t.requests), hint: `in the last ${windowLabel}` },
              { label: "Tokens processed", value: fmtCompact(t.tokens), unit: "tokens", hint: `${fmtCompact(t.output)} of them generated` },
              {
                label: <Term k="tokenCoverage" />,
                value: pct(t.covered),
                tone: t.covered !== null && t.covered < 0.9 ? "warn" : undefined,
                hint: t.covered === null && t.requests > 0 ? "not reported by this source" : "requests with exact token counts",
              },
              {
                label: missingPrices ? "Cost, partial" : "Cost",
                value: t.cost === null ? "unknown" : usd.format(t.cost),
                tone: missingPrices ? "warn" : undefined,
                hint:
                  t.unpricedRecords === null
                    ? "requests with no price are left out and not counted"
                    : t.unpricedRecords === 0
                    ? "at the configured model prices"
                    : `leaves out ${fmtInt(t.unpricedRecords)} request${t.unpricedRecords === 1 ? "" : "s"} with no price set`,
              },
            ]}
          />
          {report.lostRecords !== null && report.lostRecords > 0 && (
            <p className="banner banner-warn" role="alert">
              <StatusPill tone="warn">Incomplete</StatusPill> {fmtInt(report.lostRecords)} records failed to write since the
              gateway started, so every total here is short by those requests.
            </p>
          )}
          {report.tenants.length === 0 ? (
            <EmptyState title="No requests in this window">
              The ledger recorded no request between {new Date(report.from).toLocaleString()} and{" "}
              {new Date(report.to).toLocaleString()}.
            </EmptyState>
          ) : (
            <div className="panel">
              <div className="panel-head">
                <h3>Tokens per tenant</h3>
                {toggle}
              </div>
              {asTable ? <Table tenants={report.tenants} /> : <TokenChart tenants={report.tenants} />}
              <p className="footnote">
                {report.notice}. Scope: {report.scope}.
              </p>
            </div>
          )}
        </>
      )}
    </div>
  );
}

// OneRequest is where a reply's link leads: every time the ledger counted that request id.
function OneRequest({ api, requestId }: { api: ConsoleApi; requestId: string }) {
  const { state, again } = useRequestUsage(api, requestId);
  return (
    <div className="panel">
      <div className="panel-head">
        <h3>One request</h3>
        <a href="#/usage">Close</a>
      </div>
      <p className="sub mono">{requestId}</p>
      {state.kind === "waiting" && <p role="status">Looking for its usage record…</p>}
      {state.kind === "missing" && (
        <EmptyState title="No usage record of this request">
          The ledger&apos;s copy is a few seconds behind the gateway, and a record can be lost.{" "}
          <button type="button" className="link" onClick={again}>
            Check again
          </button>
        </EmptyState>
      )}
      {state.kind === "error" && <ErrorState error={state.error} onRetry={again} />}
      {state.kind === "found" &&
        state.usage.records.map((r) => (
          <Facts
            key={r.id}
            items={[
              { label: "Outcome", value: r.outcome.replaceAll("_", " "), hint: `HTTP ${r.status}` },
              { label: "Model", value: r.model },
              { label: "Input tokens", value: r.inputTokens === null ? "not counted" : fmtInt(r.inputTokens) },
              { label: "Output tokens", value: r.outputTokens === null ? "not counted" : fmtInt(r.outputTokens) },
              { label: "Cost", value: r.costUSD === null ? "no price" : fmtSmallUsd(r.costUSD), hint: "at the model's price then, not an invoice" },
              {
                label: "At the gateway",
                value: fmtSeconds((Date.parse(r.endedAt) - Date.parse(r.startedAt)) / 1000),
                hint: `from ${new Date(r.startedAt).toLocaleString()}`,
              },
              ...(r.traceId ? [{ label: "Trace", value: <span className="mono">{r.traceId}</span> }] : []),
            ]}
          />
        ))}
    </div>
  );
}

// requestId is the one request a link asked for, if any.
export function Usage({ api, requestId }: { api: ConsoleApi; requestId?: string }) {
  const [win, setWin] = useState<(typeof WINDOWS)[number]>(WINDOWS[1]);
  return (
    <section aria-labelledby="usage-h">
      <PageHeader id="usage-h" title="Usage" headline="How much each tenant used, counted request by request at the gateway.">
        <fieldset className="segmented">
          <legend className="visually-hidden">Window</legend>
          {WINDOWS.map((w) => (
            <label key={w.label}>
              <input type="radio" name="usage-window" checked={win.ms === w.ms} onChange={() => setWin(w)} />
              {w.label}
            </label>
          ))}
        </fieldset>
      </PageHeader>
      {requestId && <OneRequest key={requestId} api={api} requestId={requestId} />}
      <Report api={api} windowMs={win.ms} windowLabel={win.label} />
    </section>
  );
}
