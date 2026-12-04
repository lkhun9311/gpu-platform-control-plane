import type { ConsoleApi } from "../api/client";
import { Empty, ErrorNotice, SourceBadge, Updated } from "../components/common";
import { usePoll } from "../usePoll";

export const AUDIT_POLL_MS = 30000;
export const AUDIT_LIMIT = 100;

export function Audit({ api }: { api: ConsoleApi }) {
  const poll = usePoll((signal) => api.listAuditEvents(AUDIT_LIMIT, signal), AUDIT_POLL_MS, "audit");
  const items = poll.data?.data;
  const mock = poll.data?.source.kind === "mock";
  return (
    <section aria-labelledby="audit-h">
      <h2 id="audit-h">Audit</h2>
      <SourceBadge source={poll.data?.source} />
      <Updated at={poll.updatedAt} loading={poll.loading} onRefresh={poll.refresh} />
      {poll.error && <ErrorNotice error={poll.error} stale={items !== undefined} />}
      {items === undefined && poll.loading && <p role="status">Loading audit events…</p>}
      {items !== undefined && items.length === 0 && <Empty>No key or deploy event has been recorded.</Empty>}
      {items !== undefined && items.length > 0 && (
        <div className="table-wrap">
          <table className={mock ? "mock" : undefined}>
            <caption className="visually-hidden">Key issue and revoke events and deploy events, newest first</caption>
            <thead>
              <tr>
                <th scope="col">Time</th>
                <th scope="col">Event</th>
                <th scope="col">Actor</th>
                <th scope="col">Target</th>
                <th scope="col">Detail</th>
              </tr>
            </thead>
            <tbody>
              {items.map((e) => (
                <tr key={e.id}>
                  <td>
                    {mock && <span className="tag-mock">MOCK </span>}
                    <time dateTime={e.at}>{new Date(e.at).toLocaleString()}</time>
                  </td>
                  <td className="mono">{e.type}</td>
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
