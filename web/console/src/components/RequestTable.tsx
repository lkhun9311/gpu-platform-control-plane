import type { RequestSummary } from "../api/types";
import { fmtMs, outcomeOf, shortId } from "../request-words";
import { link } from "../route";
import { fmtShortWhen } from "../time";
import { StatusPill } from "./common";

// A request ID is chosen by whoever sent the request, so a link also names its tenant and the one handling it means.
export const requestLink = (r: Pick<RequestSummary, "requestId" | "tenant" | "entryId">): string =>
  link("requests", r.requestId, { tenant: r.tenant, entryId: r.entryId });

export function RequestTable({ requests, label, brief }: { requests: RequestSummary[]; label: string; brief?: boolean }) {
  return (
    <div className="table-wrap">
      <table>
        <caption className="visually-hidden">{label}</caption>
        <thead>
          <tr>
            <th scope="col">Request</th>
            <th scope="col">Tenant</th>
            {!brief && <th scope="col">Model</th>}
            <th scope="col">Ended, UTC</th>
            <th scope="col" className="num">
              Ran for
            </th>
            {!brief && <th scope="col">Outcome</th>}
            {!brief && (
              <th scope="col" className="num">
                Status sent
              </th>
            )}
          </tr>
        </thead>
        <tbody>
          {requests.map((r) => {
            const { label: words, tone, cause } = outcomeOf(r.outcome, r.cause);
            return (
              <tr key={`${r.entryId}${r.requestId}${r.endedAt}`}>
                <th scope="row">
                  {r.hashed ? (
                    <span className="mono" title={`${r.requestId}: only this hash of its ID was kept, so its report cannot be opened`}>
                      {shortId(r.requestId)}
                    </span>
                  ) : (
                    <a href={requestLink(r)} title={r.requestId} className="mono">
                      {shortId(r.requestId)}
                    </a>
                  )}
                </th>
                <td className="wrap">{r.tenant || "—"}</td>
                {!brief && <td className="wrap">{r.model || "—"}</td>}
                <td className="nowrap">{fmtShortWhen(r.endedAt)}</td>
                <td className="num">{fmtMs(r.durationMs)}</td>
                {!brief && (
                  <td>
                    <StatusPill tone={tone}>{words}</StatusPill>
                    {cause && <div className="sub">{cause}</div>}
                  </td>
                )}
                {!brief && <td className="num">{r.status || "—"}</td>}
              </tr>
            );
          })}
        </tbody>
      </table>
    </div>
  );
}
