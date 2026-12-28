import type { ConsoleApi } from "../api/client";
import type { AuditEvent } from "../api/types";
import { deedOf } from "../audit-words";
import { EmptyState, ErrorState, LoadingState, PageHeader, SourceBadge, SourceLine, Updated } from "../components/common";
import { PagedLog } from "../components/PagedLog";
import { fmtWhen } from "../time";
import { usePages } from "../usePages";

export const AUDIT_POLL_MS = 30000;

function range(events: AuditEvent[]): string {
  const oldest = events[events.length - 1];
  return oldest ? `${events.length} ${events.length === 1 ? "event" : "events"}, back to ${fmtWhen(oldest.at)}` : "No events";
}

// Audit is every tenant's log as it was written, for an administrator.
export function Audit({ api }: { api: ConsoleApi }) {
  const log = usePages((before, signal) => api.listAuditEvents(before, signal), AUDIT_POLL_MS, "audit");
  const items = log.data?.data.entries;
  const sample = log.data?.source.kind === "mock";
  return (
    <section aria-labelledby="audit-h" data-state={items ? "ready" : "loading"}>
      <PageHeader id="audit-h" title="Audit log" headline="Who issued or revoked API keys, and who changed a model deployment, newest first.">
        <Updated at={log.updatedAt} loading={log.loading} onRefresh={log.refresh} />
      </PageHeader>
      <SourceBadge source={log.data?.source} />
      <PagedLog log={log} label="Events, newest first" describe={range}>
        {log.error && <ErrorState error={log.error} staleSince={log.updatedAt} onRetry={log.refresh} />}
        {items === undefined && log.loading && <LoadingState label="Loading audit events" tiles={0} />}
        {items !== undefined && items.length === 0 && (
          <EmptyState title="No key or deployment events yet">
            Key changes and deployment changes appear here, newest first, as soon as they are recorded.
          </EmptyState>
        )}
        {items !== undefined && items.length > 0 && (
          <div className="panel table-wrap">
            <table>
              <caption className="visually-hidden">Key and deployment events, newest first</caption>
              <thead>
                <tr>
                  <th scope="col">When</th>
                  <th scope="col">What happened</th>
                  <th scope="col">Tenant</th>
                  <th scope="col">Who</th>
                  <th scope="col">On what</th>
                  <th scope="col">Detail</th>
                </tr>
              </thead>
              <tbody>
                {items.map((e) => (
                  <tr key={e.id}>
                    <td className="nowrap">
                      {sample && <span className="badge">Sample</span>} <time dateTime={e.at}>{fmtWhen(e.at)}</time>
                    </td>
                    <td>
                      {deedOf(e.action)}
                      <div className="sub mono">{e.action}</div>
                    </td>
                    <td className="wrap">{e.tenant ?? "—"}</td>
                    <td className="wrap">{e.actor}</td>
                    <td className="wrap">{e.target}</td>
                    <td>
                      {e.detail === "{}" ? (
                        "—"
                      ) : (
                        <details>
                          <summary aria-label={`Detail of event ${e.id}`}>Show</summary>
                          <div className="mono">{e.detail}</div>
                        </details>
                      )}
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        )}
      </PagedLog>
      <SourceLine source={log.data?.source} />
    </section>
  );
}
