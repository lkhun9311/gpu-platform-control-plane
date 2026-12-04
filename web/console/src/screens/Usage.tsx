import { useState } from "react";
import type { ConsoleApi } from "../api/client";
import type { TenantUsage, UsageReport } from "../api/types";
import {
  EmptyState,
  ErrorState,
  KpiRow,
  LoadingState,
  PageHeader,
  SourceBadge,
  StatusPill,
  Term,
  Updated,
  fmtCompact,
  fmtInt,
  useViewToggle,
} from "../components/common";
import { TokenChart } from "../components/TokenChart";
import { usePoll } from "../usePoll";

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
  if (t.requests === 0) return null;
  return (t.engineFinal + t.enginePartial) / t.requests;
}

function pct(v: number | null): string {
  return v === null ? "—" : `${(v * 100).toFixed(1)}%`;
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
                <div className="sub">
                  {fmtInt(t.engineFinal)} final, {fmtInt(t.enginePartial)} partial, {fmtInt(t.estimated)} estimated,{" "}
                  {fmtInt(t.unknown)} unknown
                </div>
              </td>
              <td className="num">
                {t.costUSD === null ? "unknown" : usd.format(t.costUSD)}
                {t.unpriced > 0 && <div className="sub">{fmtInt(t.unpriced)} unpriced records left out</div>}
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
  const priced = r.tenants.filter((t) => t.costUSD !== null);
  return {
    requests,
    tokens: sum((t) => t.inputTokens + t.outputTokens),
    output: sum((t) => t.outputTokens),
    covered: requests === 0 ? null : sum((t) => t.engineFinal + t.enginePartial) / requests,
    cost: priced.length === 0 ? null : priced.reduce((a, t) => a + (t.costUSD ?? 0), 0),
    // Counted per record, because a tenant with some priced records has a non-null cost that still leaves the rest out.
    unpricedRecords: sum((t) => t.unpriced),
  };
}

function Report({ api, token, windowMs, windowLabel }: { api: ConsoleApi; token: string; windowMs: number; windowLabel: string }) {
  const [asTable, toggle] = useViewToggle();
  const poll = usePoll(
    (signal) => {
      const to = new Date();
      return api.getUsage(new Date(to.getTime() - windowMs), to, signal);
    },
    USAGE_POLL_MS,
    // The token is part of the key so a report fetched with another credential is dropped, not shown under the new one.
    `usage:${windowMs}:${token}`,
  );
  const report = poll.data?.data;
  const t = report ? totals(report) : undefined;
  return (
    <div className="stack" data-state={report ? "ready" : "loading"}>
      <div className="toolbar">
        <SourceBadge source={poll.data?.source} />
        <Updated at={poll.updatedAt} loading={poll.loading} onRefresh={poll.refresh} />
      </div>
      {poll.error && <ErrorState error={poll.error} stale={report !== undefined} onRetry={poll.refresh} />}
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
                hint: "requests with exact token counts",
              },
              {
                label: t.unpricedRecords > 0 ? "Cost, partial" : "Cost",
                value: t.cost === null ? "unknown" : usd.format(t.cost),
                tone: t.unpricedRecords > 0 ? "warn" : undefined,
                hint:
                  t.unpricedRecords === 0
                    ? "at the configured model prices"
                    : `leaves out ${fmtInt(t.unpricedRecords)} request${t.unpricedRecords === 1 ? "" : "s"} with no price set`,
              },
            ]}
          />
          {report.lostRecords > 0 && (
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

export function Usage({ api, token }: { api: ConsoleApi; token: string }) {
  const [win, setWin] = useState<(typeof WINDOWS)[number]>(WINDOWS[1]);
  return (
    <section aria-labelledby="usage-h">
      <PageHeader title="Usage" headline="How much each tenant used, counted request by request at the gateway.">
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
      {token ? (
        <Report api={api} token={token} windowMs={win.ms} windowLabel={win.label} />
      ) : (
        <EmptyState title="Enter the usage token to see this report">
          The gateway serves per-tenant usage only to a bearer token. Paste it in the token field at the top; it is kept in
          this tab&apos;s memory and never stored.
        </EmptyState>
      )}
    </section>
  );
}
