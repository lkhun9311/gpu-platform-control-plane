import { useState } from "react";
import type { ConsoleApi } from "../api/client";
import type { TenantUsage, UsageReport } from "../api/types";
import {
  Choice,
  EmptyState,
  ErrorState,
  Facts,
  KpiRow,
  LoadingState,
  PageHeader,
  SourceBadge,
  SourceLine,
  StatusPill,
  Term,
  Updated,
  fmtCompact,
  fmtInt,
  fmtSeconds,
  fmtSmallUsd,
  useViewToggle,
} from "../components/common";
import { ShareBar } from "../components/ShareBar";
import { TenantPick, TenantTrouble, useTenant } from "../components/TenantPick";
import { TokenChart } from "../components/TokenChart";
import { UsagePanel } from "../components/UsagePanel";
import type { Route } from "../route";
import { fmtWhen } from "../time";
import { usePoll } from "../usePoll";
import { Cut } from "../components/Reading";
import { useRequestUsage } from "../useRequestUsage";

export const USAGE_POLL_MS = 60000;

const WINDOWS = [
  { id: "1h", text: "1h", ms: 3600e3 },
  { id: "24h", text: "24h", ms: 24 * 3600e3 },
  { id: "7d", text: "7d", ms: 7 * 24 * 3600e3 },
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
            <th scope="col" className="num">Requests</th>
            <th scope="col" className="num">Input tokens</th>
            <th scope="col" className="num">Output tokens</th>
            <th scope="col" className="num">
              <Term k="tokenCoverage" />
            </th>
            <th scope="col" className="num">Cost (USD)</th>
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

// CostShares names the tenants whose cost is not known and gives them no share, because a share of nothing would read as free.
function CostShares({ tenants, total }: { tenants: TenantUsage[]; total: string }) {
  const unknown = tenants.filter((t) => t.costUSD === null).map((t) => t.tenant);
  return (
    <ShareBar
      label="Cost per tenant"
      shares={tenants.flatMap((t) => (t.costUSD === null ? [] : [{ name: t.tenant, value: t.costUSD, text: usd.format(t.costUSD) }]))}
      total={total}
      note={unknown.length > 0 && `Left out, because no price is set for them: ${unknown.join(", ")}.`}
    />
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

// OneTenant puts one tenant's limits and budget before the report: a tenant's own, or the one an administrator picks.
function OneTenant({ api, own, route }: { api: ConsoleApi; own: string | undefined; route: Route }) {
  const state = useTenant(api, own, route);
  return (
    <>
      <TenantPick names={state.names} tenant={state.tenant} page="usage" />
      <TenantTrouble state={state} />
      {state.tenant !== undefined && <UsagePanel key={state.tenant} api={api} tenant={state.tenant} />}
    </>
  );
}

// requestId is the one request a link asked for, if any.
// Without a route there is no session, and so nobody to show a tenant's limits to.
export function Usage({ api, requestId, own, route }: { api: ConsoleApi; requestId?: string; own?: string; route?: Route }) {
  const [win, setWin] = useState<(typeof WINDOWS)[number]>(WINDOWS[1]);
  const { ms: windowMs, text: windowLabel } = win;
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
    <section aria-labelledby="usage-h" data-state={report ? "ready" : "loading"}>
      <PageHeader id="usage-h" title="Usage and cost" headline="What each tenant used, counted request by request at the gateway.">
        <Choice legend="Window" options={WINDOWS} value={win.id} onChange={(id) => setWin(WINDOWS.find((w) => w.id === id) ?? WINDOWS[1])} />
        <Updated at={poll.updatedAt} loading={poll.loading} onRefresh={poll.refresh} />
      </PageHeader>
      {requestId && <OneRequest key={requestId} api={api} requestId={requestId} />}
      <SourceBadge source={poll.data?.source} />
      {route && <OneTenant api={api} own={own} route={route} />}
      {poll.error &&<ErrorState error={poll.error} staleSince={poll.updatedAt} onRetry={poll.refresh} />}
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
          {t.cost !== null && report.tenants.length > 1 && (
            <div className="panel">
              <div className="panel-head">
                <h2>{missingPrices ? "Cost per tenant, partial" : "Cost per tenant"}</h2>
              </div>
              <CostShares tenants={report.tenants} total={usd.format(t.cost)} />
            </div>
          )}
          {report.tenants.length === 0 ? (
            <EmptyState title="No requests in this window">
              The ledger recorded no request between {fmtWhen(report.from)} and{" "}
              {fmtWhen(report.to)}.
            </EmptyState>
          ) : (
            <div className="panel">
              <div className="panel-head">
                <h2>Tokens per tenant</h2>
                {toggle}
              </div>
              {asTable ? <Table tenants={report.tenants} /> : <TokenChart tenants={report.tenants} />}
              <p className="footnote">
                {report.notice}. Scope: {report.scope}.
              </p>
            </div>
          )}
          <SourceLine source={poll.data?.source} />
        </>
      )}
    </section>
  );
}

// OneRequest is where a reply's link leads: every time the ledger counted that request id.
function OneRequest({ api, requestId }: { api: ConsoleApi; requestId: string }) {
  const { state, again } = useRequestUsage(api, requestId);
  return (
    <div className="panel">
      <div className="panel-head">
        <h2>One request</h2>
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
              { label: "Input tokens from the cache", value: r.cachedInputTokens === null ? "not reported" : fmtInt(r.cachedInputTokens) },
              { label: "Cost", value: r.costUSD === null ? "no price" : fmtSmallUsd(r.costUSD), hint: "at the model's price then, not an invoice" },
              {
                label: "At the gateway",
                value: fmtSeconds((Date.parse(r.endedAt) - Date.parse(r.startedAt)) / 1000),
                hint: `from ${fmtWhen(r.startedAt)}`,
              },
              ...(r.traceId ? [{ label: "Trace", value: <span className="mono">{r.traceId}</span> }] : []),
            ]}
          />
        ))}
      <Cut when={state.kind === "found" && state.usage.truncated} what="records of this request" />
    </div>
  );
}
