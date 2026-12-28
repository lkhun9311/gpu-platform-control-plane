import type { ConsoleApi } from "../api/client";
import type { AuditEventType } from "../api/types";
import {
  EmptyState,
  ErrorState,
  KpiRow,
  LoadingState,
  PageHeader,
  SourceBadge,
  Updated,
} from "../components/common";
import { usePoll } from "../usePoll";

export const AUDIT_POLL_MS = 30000;
export const AUDIT_LIMIT = 100;

// Event types read as plain verbs; the raw type stays beside them for anyone matching logs.
const VERB: Record<AuditEventType, string> = {
  "key.issued": "API key issued",
  "key.revoked": "API key revoked",
  "deployment.created": "Deployment created",
  "deployment.updated": "Deployment changed",
  "deployment.deleted": "Deployment deleted",
};

export function Audit({ api }: { api: ConsoleApi }) {
  const poll = usePoll((signal) => api.listAuditEvents(AUDIT_LIMIT, signal), AUDIT_POLL_MS, "audit");
  const items = poll.data?.data;
  const sample = poll.data?.source.kind === "mock";
  const count = (f: (t: AuditEventType) => boolean) => items?.filter((e) => f(e.type)).length ?? 0;
  return (
    <section aria-labelledby="audit-h" data-state={items ? "ready" : "loading"}>
      <PageHeader id="audit-h" title="Audit" headline="Who issued or revoked API keys, and who changed a model deployment.">
        <Updated at={poll.updatedAt} loading={poll.loading} onRefresh={poll.refresh} />
      </PageHeader>
      <SourceBadge source={poll.data?.source} />
      {poll.error && <ErrorState error={poll.error} staleSince={poll.updatedAt} onRetry={poll.refresh} />}
      {items === undefined && poll.loading && <LoadingState label="Loading audit events" />}
      {items !== undefined && (
        <KpiRow
          items={[
            { label: "Events shown", value: String(items.length), hint: `newest ${AUDIT_LIMIT} at most` },
            { label: "Keys issued", value: String(count((t) => t === "key.issued")) },
            { label: "Keys revoked", value: String(count((t) => t === "key.revoked")) },
            { label: "Deployment changes", value: String(count((t) => t.startsWith("deployment."))) },
          ]}
        />
      )}
      {items !== undefined && items.length === 0 && (
        <EmptyState title="No key or deployment events yet">
          Key changes and deployment changes appear here, newest first, as soon as they are recorded.
        </EmptyState>
      )}
      {items !== undefined && items.length > 0 && (
        <div className={`panel table-wrap${sample ? " panel-sample" : ""}`}>
          <table>
            <caption className="visually-hidden">Key and deployment events, newest first</caption>
            <thead>
              <tr>
                <th scope="col">When</th>
                <th scope="col">What happened</th>
                <th scope="col">Who</th>
                <th scope="col">On what</th>
                <th scope="col">Detail</th>
              </tr>
            </thead>
            <tbody>
              {items.map((e) => (
                <tr key={e.id}>
                  <td>
                    {sample && <span className="badge badge-sample badge-inline">Sample</span>}{" "}
                    <time dateTime={e.at}>{new Date(e.at).toLocaleString()}</time>
                  </td>
                  <td>
                    {VERB[e.type]}
                    <div className="sub mono">{e.type}</div>
                  </td>
                  <td>{e.actor}</td>
                  <td className="mono">{e.target}</td>
                  <td>{e.detail ?? "—"}</td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}
    </section>
  );
}
