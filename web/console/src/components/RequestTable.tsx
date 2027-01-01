import type { RequestSummary } from "../api/types";
import { fmtMs, outcomeOf, shortId } from "../request-words";
import { link } from "../route";
import { fmtShortWhen } from "../time";
import { StatusPill } from "./common";
import { DataTable, type Column } from "./DataTable";

// A request ID is chosen by whoever sent the request, so a link also names its tenant and the one handling it means.
export const requestLink = (r: Pick<RequestSummary, "requestId" | "tenant" | "entryId">): string =>
  link("requests", r.requestId, { tenant: r.tenant, entryId: r.entryId });

function RequestLink({ r }: { r: RequestSummary }) {
  if (r.hashed)
    return (
      <span className="mono" title={`${r.requestId}: only this hash of its ID was kept, so its report cannot be opened`}>
        {shortId(r.requestId)}
      </span>
    );
  return (
    <a href={requestLink(r)} title={r.requestId} className="mono">
      {shortId(r.requestId)}
    </a>
  );
}

function Outcome({ r }: { r: RequestSummary }) {
  const { label, tone, cause } = outcomeOf(r.outcome, r.cause);
  return (
    <>
      <StatusPill tone={tone}>{label}</StatusPill>
      {cause && <div className="sub">{cause}</div>}
    </>
  );
}

const request: Column<RequestSummary> = { name: "Request", cell: (r) => <RequestLink r={r} /> };
const tenant: Column<RequestSummary> = { name: "Tenant", cell: (r) => <span className="wrap">{r.tenant || "—"}</span> };
const model: Column<RequestSummary> = { name: "Model", cell: (r) => <span className="wrap">{r.model || "—"}</span> };
const ended: Column<RequestSummary> = { name: "Ended, UTC", nowrap: true, cell: (r) => fmtShortWhen(r.endedAt) };
const ran: Column<RequestSummary> = { name: "Ran for", num: true, cell: (r) => fmtMs(r.durationMs) };
const outcome: Column<RequestSummary> = { name: "Outcome", cell: (r) => <Outcome r={r} /> };
const status: Column<RequestSummary> = { name: "Status sent", num: true, cell: (r) => r.status || "—" };

export function RequestTable({ requests, label, brief }: { requests: RequestSummary[]; label: string; brief?: boolean }) {
  return (
    <DataTable
      label={label}
      columns={brief ? [request, tenant, ended, ran] : [request, tenant, model, ended, ran, outcome, status]}
      rows={requests}
      keyOf={(r) => `${r.entryId}${r.requestId}${r.endedAt}`}
    />
  );
}
