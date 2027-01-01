import type { ReactNode } from "react";
import type { ConsoleApi } from "../api/client";
import type { InvoiceRow } from "../api/compute-types";
import { DataTable } from "../components/DataTable";
import { Cut, Reading, orDash, restOf, whenOr } from "../components/Reading";
import { ShareBar } from "../components/ShareBar";
import { TenantPick, TenantTrouble, useTenant } from "../components/TenantPick";
import { EmptyState, Facts, KpiRow, NotKnown, PageHeader, StatusPill, answered, fmtCompact, fmtInt, type Tone } from "../components/common";
import { fmtKrwText, fmtUsdText } from "../money";
import { link, rangeOf, type Route } from "../route";
import { fmtRange } from "../time";
import { usePoll } from "../usePoll";

const INVOICES_POLL_MS = 60000;

export function invoiceState(i: Pick<InvoiceRow, "status" | "final">): { label: string; tone: Tone; text: string } {
  switch (i.status) {
    case "RECONCILED":
      return i.final ? { label: "Final", tone: "ok", text: "The numbers agree and no longer change." } : { label: "Checked, not final", tone: "progress", text: "The numbers agree and may still change." };
    case "SETTLED":
      return { label: "Final, settled", tone: "ok", text: "An administrator settled what could not be counted." };
    case "MISMATCH":
      return { label: "Does not add up", tone: "bad", text: "The lines and the total disagree, so it has no total." };
    case "OPEN":
      return { label: "Open", tone: "progress", text: "Its total is not set until it is final." };
    default:
      return { label: "State not known", tone: "warn", text: "This page has no words for its state." };
  }
}

const windowText = (i: InvoiceRow) => fmtRange({ from: new Date(i.windowFrom), to: new Date(i.windowTo) });

function List({ api, tenant, side }: { api: ConsoleApi; tenant: string; side: ReactNode }) {
  const poll = usePoll((signal) => api.listInvoices(tenant, signal), INVOICES_POLL_MS, `invoices:${tenant}`);
  return (
    <Reading id="invoices-h" title="Invoices" headline="What was charged for each time window, and whether it can still change." poll={poll} side={side} tiles={3}>
      {({ source, invoices, truncated }) => {
        if (!answered(source)) return <NotKnown what="The invoices are" source={source} />;
        const newest = [...invoices].sort((a, b) => b.windowFrom.localeCompare(a.windowFrom));
        const last = newest.find((i) => i.final);
        const open = invoices.filter((i) => !i.final).length;
        return (
          <>
            <KpiRow
              items={[
                { label: "Last final invoice", value: last ? fmtUsdText(last.totalUsd) : "—", hint: last ? windowText(last) : restOf(truncated, "none is final yet") },
                { label: "In won", value: last ? fmtKrwText(last.totalKrw) : "—", hint: "at the rate written on the invoice" },
                { label: "Not final", value: truncated ? "—" : String(open), hint: open > 0 ? "their totals are not set yet" : restOf(truncated, "every invoice is final") },
              ]}
            />
            {newest.length === 0 ? (
              <EmptyState title="No invoice yet">Billing writes one when it runs after a time window has ended, and keeps it open while records are missing.</EmptyState>
            ) : (
              <div className="panel">
                <DataTable
                  label="Invoices, newest first"
                  rows={newest}
                  keyOf={(i) => `${i.windowFrom}/${i.windowTo}`}
                  columns={[
                    { name: "Time window", cell: (i) => <a href={link("invoices", "window", { from: i.windowFrom, to: i.windowTo, tenant })}>{windowText(i)}</a> },
                    { name: "State", cell: (i) => <><StatusPill tone={invoiceState(i).tone}>{invoiceState(i).label}</StatusPill><div className="sub">{invoiceState(i).text}</div></> },
                    { name: "US dollars", num: true, cell: (i) => <b>{fmtUsdText(i.totalUsd)}</b> },
                    { name: "Won", num: true, cell: (i) => fmtKrwText(i.totalKrw) },
                  ]}
                />
              </div>
            )}
            <Cut when={truncated} what="invoices" />
          </>
        );
      }}
    </Reading>
  );
}

const ACCURACY: Record<string, string> = { engine_final: "Counted to the end", engine_partial: "Counted up to where it broke off", estimated: "Estimated", unknown: "Not counted" };

function Detail({ api, tenant, range }: { api: ConsoleApi; tenant: string; range: { from: string; to: string } }) {
  const poll = usePoll((signal) => api.getInvoice(tenant, range, signal), INVOICES_POLL_MS, `invoice:${tenant}:${range.from}:${range.to}`);
  const when = fmtRange({ from: new Date(range.from), to: new Date(range.to) });
  return (
    <Reading
      id="invoices-h"
      title="Invoice"
      headline={`${tenant}, ${when}`}
      crumbs={[{ text: "Invoices", href: link("invoices", null, { tenant }) }, { text: when }]}
      poll={poll}
    >
      {({ source, invoice: i }) => {
        if (!answered(source) || !i) return <NotKnown what="This invoice is" source={source} />;
        const { label, tone, text } = invoiceState(i);
        return (
          <>
            <KpiRow
              items={[
                { label: "Total", value: fmtUsdText(i.totalUsd), hint: i.vatIncluded ? "with VAT" : "without VAT" },
                { label: "In won", value: fmtKrwText(i.totalKrw), hint: i.fx ? `at ${i.fx.krwPerUsd} won for a dollar` : "no rate is written on it" },
                { label: "Requests", value: i.requests === null ? "—" : fmtCompact(i.requests) },
                { label: "Output tokens", value: i.outputTokens === null ? "—" : fmtCompact(i.outputTokens), hint: i.inputTokens === null ? undefined : `${fmtInt(i.inputTokens)} input tokens` },
              ]}
            />
            <section className="panel" aria-labelledby="state-h">
              <div className="panel-head">
                <h2 id="state-h">State</h2>
                <StatusPill tone={tone}>{label}</StatusPill>
              </div>
              <p>{text}</p>
              <Facts
                items={[
                  { label: "Exact amount", value: <span className="mono">{fmtUsdText(i.amountUsdExact)}</span>, hint: "before it is rounded to cents" },
                  { label: "Price list", value: `Version ${i.priceVersion}` },
                  { label: "Rate from", value: i.fx ? `${i.fx.source}, ${i.fx.rateDate}` : "—" },
                ]}
              />
            </section>
            <section className="panel" aria-labelledby="models-h">
              <div className="panel-head">
                <h2 id="models-h">Amount per model</h2>
              </div>
              {i.byModel.length > 1 && (
                <ShareBar
                  label="Amount per model"
                  shares={i.byModel.map((m) => ({ name: m.model, value: Number(m.amountUsdExact), text: fmtUsdText(m.amountUsdExact) }))}
                  // The invoice's total holds its settlements as well, and no model has a part in those.
                  total={i.settlements.length > 0 ? undefined : fmtUsdText(i.amountUsdExact)}
                  note={i.settlements.length > 0 && "What an administrator settled is not in it, because it belongs to no model."}
                />
              )}
              <DataTable
                label="Amount per model"
                rows={i.byModel}
                keyOf={(m) => m.model}
                columns={[
                  { name: "Model", cell: (m) => m.model },
                  { name: "Requests", num: true, cell: (m) => fmtInt(m.lines) },
                  { name: "Input tokens", num: true, cell: (m) => fmtInt(m.inputTokens) },
                  { name: "Output tokens", num: true, cell: (m) => fmtInt(m.outputTokens) },
                  { name: "Exact amount", num: true, cell: (m) => <span className="mono">{fmtUsdText(m.amountUsdExact)}</span> },
                ]}
              />
            </section>
            <section className="panel" aria-labelledby="counted-h">
              <div className="panel-head">
                <h2 id="counted-h">How the tokens were counted</h2>
              </div>
              <DataTable
                label="How the tokens were counted"
                rows={i.byAccuracy}
                keyOf={(a) => a.accuracy ?? ""}
                columns={[
                  { name: "Counted", cell: (a) => (a.accuracy === null ? "Not said" : (ACCURACY[a.accuracy] ?? a.accuracy)) },
                  { name: "Requests", num: true, cell: (a) => fmtInt(a.lines) },
                  { name: "Output tokens", num: true, cell: (a) => orDash(a.outputTokens) },
                  { name: "Exact amount", num: true, cell: (a) => <span className="mono">{fmtUsdText(a.amountUsdExact)}</span> },
                ]}
              />
            </section>
            {i.settlements.length > 0 && (
              <section className="panel" aria-labelledby="settled-h">
                <div className="panel-head">
                  <h2 id="settled-h">Settled by an administrator</h2>
                </div>
                <DataTable
                  label="Settled by an administrator"
                  rows={i.settlements}
                  keyOf={(s) => `${s.about}${s.settledAt}${s.adjustment}`}
                  columns={[
                    { name: "About", cell: (s) => (s.about === "gap" ? "A time without records" : `${s.uncountedRequests === null ? "Some" : fmtInt(s.uncountedRequests)} requests without a count`) },
                    { name: "Settled", cell: (s) => whenOr(s.settledAt) },
                    { name: "Added", num: true, cell: (s) => <span className="mono">{fmtUsdText(s.adjustment)}</span> },
                  ]}
                />
              </section>
            )}
          </>
        );
      }}
    </Reading>
  );
}

// Invoices shows one tenant's invoices, or the one that the address names by its exact window.
export function Invoices({ api, own, route }: { api: ConsoleApi; own: string | undefined; route: Route }) {
  const picked = useTenant(api, own, route);
  const { tenant } = picked;
  const from = route.query.get("from");
  const to = route.query.get("to");
  if (tenant === undefined)
    return (
      <section aria-labelledby="invoices-h" data-state={picked.error || picked.none ? "ready" : "loading"}>
        <PageHeader id="invoices-h" title="Invoices" />
        <TenantTrouble state={picked} />
      </section>
    );
  // Another tenant can have an invoice with the same window, and it must not be shown under the name that was asked for.
  if (route.item && picked.asked !== undefined)
    return (
      <section aria-labelledby="invoices-h" data-state="ready">
        <PageHeader id="invoices-h" title="Invoice" />
        <p role="status">There is no tenant named {picked.asked}, so its invoice cannot be shown.</p>
      </section>
    );
  // The first tenant is only a default for the list, and its invoice of the same window is another one than the link was made for.
  if (route.item && own === undefined && route.query.get("tenant") === null)
    return (
      <section aria-labelledby="invoices-h" data-state="ready">
        <PageHeader id="invoices-h" title="Invoice" />
        <p role="status">
          This link does not say whose invoice it is. <a href={link("invoices", null, {})}>Choose a tenant</a> to find it.
        </p>
      </section>
    );
  // The window is passed on as it was written, because billing knows an invoice by its exact ends.
  if (route.item && from && to && rangeOf(route.query)) return <Detail key={`${tenant}${from}${to}`} api={api} tenant={tenant} range={{ from, to }} />;
  return (
    <>
      <List key={tenant} api={api} tenant={tenant} side={own === undefined && <TenantPick names={picked.names} tenant={tenant} page="invoices" />} />
      <TenantTrouble state={picked} />
    </>
  );
}
