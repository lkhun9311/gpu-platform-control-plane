import { useState } from "react";
import type { ConsoleApi } from "../api/client";
import type { TenantUsage } from "../api/types";
import { Empty, ErrorNotice, SourceBadge, Updated, fmtInt } from "../components/common";
import { usePoll } from "../usePoll";

export const USAGE_POLL_MS = 60000;

const WINDOWS = [
  { label: "1h", ms: 3600e3 },
  { label: "24h", ms: 24 * 3600e3 },
  { label: "7d", ms: 7 * 24 * 3600e3 },
] as const;

const usd = new Intl.NumberFormat("en-US", { style: "currency", currency: "USD", maximumFractionDigits: 4 });

// tokenCoverage says how many of a tenant's requests carry engine-reported tokens.
// Only engine_final and engine_partial records carry tokens, so the token columns undercount by the rest.
export function tokenCoverage(t: TenantUsage): number | null {
  if (t.requests === 0) return null;
  return (t.engineFinal + t.enginePartial) / t.requests;
}

function Table({ tenants }: { tenants: TenantUsage[] }) {
  return (
    <div className="table-wrap">
      <table>
        <thead>
          <tr>
            <th scope="col">Tenant</th>
            <th scope="col">Requests</th>
            <th scope="col">Input tokens</th>
            <th scope="col">Output tokens</th>
            <th scope="col">Token coverage</th>
            <th scope="col">Cost (USD)</th>
          </tr>
        </thead>
        <tbody>
          {tenants.map((t) => {
            const cov = tokenCoverage(t);
            return (
              <tr key={t.tenant}>
                <th scope="row">{t.tenant}</th>
                <td className="num">{fmtInt(t.requests)}</td>
                <td className="num">{fmtInt(t.inputTokens)}</td>
                <td className="num">{fmtInt(t.outputTokens)}</td>
                <td className="num">
                  {cov === null ? "—" : `${(cov * 100).toFixed(1)}%`}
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
            );
          })}
        </tbody>
      </table>
    </div>
  );
}

function Report({ api, token, windowMs }: { api: ConsoleApi; token: string; windowMs: number }) {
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
  return (
    <>
      <SourceBadge source={poll.data?.source} />
      <Updated at={poll.updatedAt} loading={poll.loading} onRefresh={poll.refresh} />
      {poll.error && <ErrorNotice error={poll.error} stale={report !== undefined} />}
      {report === undefined && poll.loading && <p role="status">Loading the usage report…</p>}
      {report && (
        <>
          <p className="summary">
            {new Date(report.from).toLocaleString()} to {new Date(report.to).toLocaleString()}; scope: {report.scope}
          </p>
          {report.lostRecords > 0 && (
            <p className="warn" role="alert">
              {fmtInt(report.lostRecords)} records failed to write since the gateway started, so every total below is short.
            </p>
          )}
          <p className="notice">{report.notice}</p>
          {report.tenants.length === 0 ? (
            <Empty>The ledger holds no request in this window.</Empty>
          ) : (
            <Table tenants={report.tenants} />
          )}
        </>
      )}
    </>
  );
}

export function Usage({ api, token }: { api: ConsoleApi; token: string }) {
  const [windowMs, setWindowMs] = useState<number>(WINDOWS[1].ms);
  return (
    <section aria-labelledby="usage-h">
      <h2 id="usage-h">Usage</h2>
      <fieldset className="segmented">
        <legend>Window</legend>
        {WINDOWS.map((w) => (
          <label key={w.label}>
            <input
              type="radio"
              name="usage-window"
              checked={windowMs === w.ms}
              onChange={() => setWindowMs(w.ms)}
            />
            {w.label}
          </label>
        ))}
      </fieldset>
      {token ? (
        <Report api={api} token={token} windowMs={windowMs} />
      ) : (
        <Empty>
          The gateway serves the usage report only to a bearer token. Enter it in the token field above; it is kept in
          this tab&apos;s memory only.
        </Empty>
      )}
    </section>
  );
}
