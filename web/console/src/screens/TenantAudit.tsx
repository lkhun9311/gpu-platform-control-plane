import type { ReactNode } from "react";
import type { ConsoleApi } from "../api/client";
import type { TenantAuditEntry } from "../api/types";
import { EmptyState, ErrorState, Icon, LoadingState, PageHeader, SourceBadge, Updated } from "../components/common";
import { PagedLog } from "../components/PagedLog";
import { fmtClock, fmtFullDay } from "../time";
import { usePages } from "../usePages";

export const TENANT_AUDIT_POLL_MS = 30000;

function who(e: TenantAuditEntry): string {
  if (e.actorKind === "YOU") return "You";
  if (e.actorKind === "ADMINISTRATOR" || e.actor === null) return "An administrator";
  return e.actor.startsWith("service account ") ? `Service account ${e.actor.slice("service account ".length)}` : `Member ${e.actor}`;
}

// A release is told as asked for, because the line below it says whether it was applied.
function deed(e: TenantAuditEntry): { icon: string; words: ReactNode } {
  const target = e.target && <b>{e.target}</b>;
  switch (e.action) {
    case "tenant.create":
      return { icon: "info", words: "created this tenant" };
    case "key.issue":
      return { icon: "key", words: <>issued the API key {target}</> };
    case "key.revoke":
      return { icon: "key", words: <>revoked the API key {target}</> };
    case "usage.settle":
      return { icon: "usage", words: "settled a gap in your usage record" };
    case "release.outcome":
      return { icon: "release", words: target ? <>asked for a release of {target}</> : "asked for a release" };
    default:
      return { icon: "info", words: <>made a change this page has no words for, {e.action}</> };
  }
}

// The days are dates and never "today", because that would be this browser's clock judging the server's.
function byDay(entries: TenantAuditEntry[]): { day: string; entries: TenantAuditEntry[] }[] {
  const days: { day: string; entries: TenantAuditEntry[] }[] = [];
  for (const e of entries) {
    const day = fmtFullDay(e.at);
    const last = days[days.length - 1];
    if (last?.day === day) last.entries.push(e);
    else days.push({ day, entries: [e] });
  }
  return days;
}

function Entry({ e }: { e: TenantAuditEntry }) {
  const { icon, words } = deed(e);
  return (
    <li>
      <time dateTime={e.at}>{fmtClock(e.at)}</time>
      <Icon name={icon} />
      <div className="wrap">
        <b>{who(e)}</b> {words}
        {e.detail && <div className="sub">{e.detail}</div>}
      </div>
      <span className="pos">#{e.position}</span>
    </li>
  );
}

function range(entries: TenantAuditEntry[]): string {
  const newest = entries[0]?.position;
  const oldest = entries[entries.length - 1]?.position;
  return newest === oldest ? `Entry ${newest}` : `Entries ${oldest} to ${newest}`;
}

// TenantAudit is the tenant's own part of the audit log, in the fields the control API decided it may see.
export function TenantAudit({ api }: { api: ConsoleApi }) {
  const log = usePages((before, signal) => api.listTenantAudit(before, signal), TENANT_AUDIT_POLL_MS, "tenant-audit");
  const entries = log.data?.data.entries;
  return (
    <section aria-labelledby="audit-h" data-state={entries ? "ready" : "loading"}>
      <PageHeader id="audit-h" title="Audit log" headline="Who changed your API keys and deployments, newest first.">
        <Updated at={log.updatedAt} loading={log.loading} onRefresh={log.refresh} />
      </PageHeader>
      <SourceBadge source={log.data?.source} />
      <PagedLog log={log} label="Changes, newest first" describe={range}>
        {log.error && <ErrorState error={log.error} staleSince={log.updatedAt} onRetry={log.refresh} />}
        {entries === undefined && log.loading && <LoadingState label="Loading the audit log" tiles={0} />}
        {entries?.length === 0 && (
          <EmptyState title="Nothing has been changed yet">
            A key that is issued or revoked and a release of a model appear here, newest first.
          </EmptyState>
        )}
        {entries !== undefined && entries.length > 0 && (
          <div className="panel day-log">
            {byDay(entries).map((d) => (
              <section key={d.entries[0]?.position} aria-label={d.day}>
                <h2 className="day">{d.day}</h2>
                <ol>
                  {d.entries.map((e) => (
                    <Entry key={e.position} e={e} />
                  ))}
                </ol>
              </section>
            ))}
          </div>
        )}
      </PagedLog>
      <p className="footnote">Times are in UTC. A change made outside the console and its API is not in this log.</p>
    </section>
  );
}
