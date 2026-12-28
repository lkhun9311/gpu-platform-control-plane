import type { ConsoleApi } from "../api/client";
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

// Actions read as plain words; the raw action stays beside them for anyone matching logs.
const VERB: Record<string, string> = {
  "tenant.create": "Tenant created",
  "key.issue": "API key issued",
  "key.revoke": "API key revoked",
  "usage.settle": "Usage gap settled",
  "usage.source.retire": "Usage source retired",
  "release.intent": "Release started",
  "release.outcome": "Release ended",
  "release.unsettled": "Release outcome not known",
};

export function Audit({ api }: { api: ConsoleApi }) {
  const poll = usePoll((signal) => api.listAuditEvents(undefined, signal), AUDIT_POLL_MS, "audit");
  const items = poll.data?.data.entries;
  const sample = poll.data?.source.kind === "mock";
  const count = (action: string) => String(items?.filter((e) => e.action === action).length ?? 0);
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
            { label: "Events shown", value: String(items.length), hint: poll.data?.data.next ? "the newest; older ones are not shown" : "all there are" },
            { label: "Keys issued", value: count("key.issue") },
            { label: "Keys revoked", value: count("key.revoke") },
            { label: "Releases ended", value: count("release.outcome") },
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
                <th scope="col">Tenant</th>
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
                    {VERB[e.action] ?? "Another change"}
                    <div className="sub mono">{e.action}</div>
                  </td>
                  <td>{e.tenant ?? "—"}</td>
                  <td>{e.actor}</td>
                  <td className="mono">{e.target}</td>
                  <td className="mono">{e.detail === "{}" ? "—" : e.detail}</td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}
    </section>
  );
}
