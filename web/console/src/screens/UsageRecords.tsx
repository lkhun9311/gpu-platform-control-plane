import { useId, useState } from "react";
import type { ConsoleApi } from "../api/client";
import { DataTable } from "../components/DataTable";
import { Cut, Reading, restOf, whenOr } from "../components/Reading";
import { TenantPick, TenantTrouble, useTenant } from "../components/TenantPick";
import { EmptyState, ErrorState, KpiRow, LoadingState, NotKnown, StatusPill, answered, fmtInt, type Tone } from "../components/common";
import type { InvoiceRow, UsageSource } from "../api/compute-types";
import { fmtUsdText } from "../money";
import type { Route } from "../route";
import { HOUR, fmtRange, fmtShortWhen, fmtSpan, lastOf } from "../time";
import { usePoll } from "../usePoll";

const RECORDS_POLL_MS = 60000;
// The control API reads at most 31 days at once.
const DAYS = 30;

const window30 = () => {
  const { from, to } = lastOf(DAYS * 24 * HOUR);
  return { from: from.toISOString(), to: to.toISOString() };
};

export function sourceState(s: UsageSource): { label: string; tone: Tone } {
  // One that was retired and is configured again holds invoices again, so its configuration is asked first.
  if (!s.configured) return s.stoppedAt ? { label: "Stopped for good", tone: "neutral" } : { label: "Not read any more", tone: "warn" };
  return s.caughtUp ? { label: "Being read", tone: "ok" } : { label: "Never read", tone: "warn" };
}

// The gateways that are being read, and until when every one that counts was; null when one of them never was.
// One that is read no more still counts while an invoice waits for it, because the records it holds are missing.
function coverage(sources: UsageSource[]) {
  const read = sources.filter((s) => s.configured);
  const until = sources.filter((s) => s.holdsInvoices || s.configured).map((s) => s.caughtUp).sort((a, b) => (a ?? "").localeCompare(b ?? ""))[0] ?? null;
  return { read, until };
}

function Gaps({ api, tenant, until }: { api: ConsoleApi; tenant: string; until: string | null }) {
  const gaps = usePoll((signal) => api.listUsageGaps(tenant, window30(), signal), RECORDS_POLL_MS, `gaps:${tenant}`);
  const g = gaps.data?.data;
  return (
    <section className="panel" aria-labelledby="gaps-h">
      <div className="panel-head">
        <h2 id="gaps-h">Times without records, {DAYS} days</h2>
      </div>
      {gaps.error && <ErrorState error={gaps.error} staleSince={gaps.updatedAt} onRetry={gaps.refresh} />}
      {!g && gaps.loading && <LoadingState label="Loading the times without records" tiles={0} />}
      {/* A loss shows only once the gateway that had it is read past it, so an empty list alone proves nothing. */}
      {g?.gaps.length === 0 && (
        <EmptyState title="None recorded">
          No time without records was found for {tenant} in the last {DAYS} days.{" "}
          {until ? `The gateways are read until ${fmtShortWhen(until)} UTC, and a loss after that would not show yet.` : "Not every gateway is known to have been read, so a loss may not show."}
        </EmptyState>
      )}
      {g && g.gaps.length > 0 && (
        <DataTable
          label="Times without records"
          rows={g.gaps}
          keyOf={(x) => `${x.source}${x.key}${x.from}`}
          columns={[
            { name: "From", cell: (x) => whenOr(x.from) },
            { name: "To", cell: (x) => (x.to ? <>{fmtShortWhen(x.to)} UTC<div className="sub">{fmtSpan(Date.parse(x.to) - Date.parse(x.from))}</div></> : "Still going on") },
            { name: "Records lost", num: true, cell: (x) => (x.records === null || x.records === undefined ? "Not known" : fmtInt(x.records)) },
            { name: "Gateway", cell: (x) => <span className="wrap">{x.source ?? "—"}</span> },
            { name: "Why", cell: (x) => x.reason ?? "—" },
          ]}
        />
      )}
      <Cut when={g?.truncated ?? false} what="times without records" />
    </section>
  );
}

function SettledIn({ api, tenant, range }: { api: ConsoleApi; tenant: string; range: { from: string; to: string } }) {
  const settled = usePoll((signal) => api.listSettlements(tenant, range, signal), RECORDS_POLL_MS, `settled:${tenant}:${range.from}:${range.to}`);
  const s = settled.data?.data;
  return (
    <>
      {settled.error && <ErrorState error={settled.error} staleSince={settled.updatedAt} onRetry={settled.refresh} />}
      {!s && settled.loading && <LoadingState label="Loading the settlements" tiles={0} />}
      {s?.settlements.length === 0 && <EmptyState title="None">Nothing had to be settled by hand for this invoice.</EmptyState>}
      {s && s.settlements.length > 0 && (
        <DataTable
          label="Settlements"
          rows={s.settlements}
          keyOf={(x) => String(x.id ?? x.settledAt)}
          columns={[
            { name: "Settled", cell: (x) => <>{whenOr(x.settledAt)}{x.settledBy && <div className="sub">by {x.settledBy}</div>}</> },
            { name: "About", cell: (x) => (x.about === "gap" ? "A time without records" : `${x.uncountedRequests === null ? "Some" : fmtInt(x.uncountedRequests)} requests without a count`) },
            { name: "Added", num: true, cell: (x) => <span className="mono">{fmtUsdText(x.adjustment)}</span> },
            { name: "Reason", cell: (x) => <span className="wrap">{x.reason ?? "—"}</span> },
          ]}
        />
      )}
      <Cut when={s?.truncated ?? false} what="settlements" />
    </>
  );
}

// Settlements asks for one invoice at a time, because the control API finds them by an invoice's exact window.
function Settlements({ api, tenant }: { api: ConsoleApi; tenant: string }) {
  const id = useId();
  const list = usePoll((signal) => api.listInvoices(tenant, signal), RECORDS_POLL_MS, `records-invoices:${tenant}`);
  const [picked, setPicked] = useState<string>();
  const data = list.data?.data;
  const rows = data?.invoices ?? [];
  const keyOf = (i: InvoiceRow) => `${i.windowFrom}/${i.windowTo}`;
  const chosen = rows.find((i) => keyOf(i) === picked) ?? rows.find((i) => i.status === "SETTLED") ?? rows[0];
  return (
    <section className="panel" aria-labelledby="settled-h">
      <div className="panel-head">
        <h2 id="settled-h">Settlements of an invoice</h2>
        {chosen && (
          <div className="pick">
            <label htmlFor={id}>Invoice</label>
            <select id={id} value={keyOf(chosen)} onChange={(e) => setPicked(e.target.value)}>
              {rows.map((i) => (
                <option key={keyOf(i)} value={keyOf(i)}>
                  {fmtRange({ from: new Date(i.windowFrom), to: new Date(i.windowTo) })}
                </option>
              ))}
            </select>
          </div>
        )}
      </div>
      {list.error && <ErrorState error={list.error} staleSince={list.updatedAt} onRetry={list.refresh} />}
      {!data && list.loading && <LoadingState label="Loading the invoices" tiles={0} />}
      {data && !answered(data.source) && <NotKnown what="The invoices are" source={data.source} />}
      {data && answered(data.source) && !chosen && <EmptyState title="No invoice yet">A settlement belongs to an invoice, and {tenant} has none.</EmptyState>}
      {chosen && <SettledIn key={keyOf(chosen)} api={api} tenant={tenant} range={{ from: chosen.windowFrom, to: chosen.windowTo }} />}
    </section>
  );
}

// UsageRecords shows whether every gateway's records reached the ledger, because an invoice is only as complete as they are.
export function UsageRecords({ api, route }: { api: ConsoleApi; route: Route }) {
  const poll = usePoll((signal) => api.listUsageSources(signal), RECORDS_POLL_MS, "usage-sources");
  const picked = useTenant(api, undefined, route);
  return (
    <Reading
      id="records-h"
      title="Usage records"
      headline="How far the records behind the invoices are read, and which times have none."
      poll={poll}
      side={<TenantPick names={picked.names} tenant={picked.tenant} page="records" />}
      tiles={3}
    >
      {({ sources, truncated }, at) => {
        const { read, until: behind } = coverage(sources);
        const holding = sources.filter((s) => s.holdsInvoices).length;
        return (
          <>
            <KpiRow
              items={[
                { label: "Gateways being read", value: truncated ? "—" : String(read.length), unit: truncated ? undefined : `of ${sources.length}` },
                { label: "Records read until", value: truncated || !behind ? "—" : fmtShortWhen(behind), unit: truncated || !behind ? undefined : "UTC", hint: truncated ? restOf(truncated, "") : behind ? `${fmtSpan(at.getTime() - Date.parse(behind))} ago, by the slowest gateway; times without records are listed below` : "not known for every gateway" },
                { label: "Invoices depend on", value: truncated ? "—" : String(holding), unit: holding === 1 ? "gateway" : "gateways", hint: "an invoice stays open until they are read past its end" },
              ]}
            />
            <section className="panel" aria-labelledby="gateways-h">
              <div className="panel-head">
                <h2 id="gateways-h">Gateways that write records</h2>
              </div>
              {sources.length === 0 ? (
                <EmptyState title="No gateway">The control API has read no gateway&apos;s records yet.</EmptyState>
              ) : (
                <DataTable
                  label="Gateways that write records"
                  rows={sources}
                  keyOf={(s) => s.source}
                  columns={[
                    { name: "Gateway", cell: (s) => <span className="wrap">{s.source}</span> },
                    { name: "State", cell: (s) => <StatusPill tone={sourceState(s).tone}>{sourceState(s).label}</StatusPill> },
                    { name: "Read until", cell: (s) => <>{whenOr(s.caughtUp)}{s.stoppedAt && <div className="sub">said to have stopped {whenOr(s.stoppedAt)}</div>}</> },
                    { name: "Invoices", cell: (s) => (s.holdsInvoices ? "Wait for it" : "Do not wait for it") },
                  ]}
                />
              )}
              <Cut when={truncated} what="gateways" />
            </section>
            <TenantTrouble state={picked} />
            {picked.tenant && (
              <>
                <h2 className="split">{picked.tenant}</h2>
                <Gaps key={`gaps ${picked.tenant}`} api={api} tenant={picked.tenant} until={truncated ? null : behind} />
                <Settlements key={picked.tenant} api={api} tenant={picked.tenant} />
              </>
            )}
          </>
        );
      }}
    </Reading>
  );
}
