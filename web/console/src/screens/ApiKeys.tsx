import type { ReactNode } from "react";
import type { ConsoleApi } from "../api/client";
import type { ApiKey } from "../api/compute-types";
import { DataTable } from "../components/DataTable";
import { Cut, Reading, whenOr } from "../components/Reading";
import { TenantPick, TenantTrouble, useTenant } from "../components/TenantPick";
import { EmptyState, ErrorState, KpiRow, PageHeader, StatusPill, type Tone } from "../components/common";
import type { Route } from "../route";
import { fmtSpan } from "../time";
import { usePoll } from "../usePoll";

const KEYS_POLL_MS = 60000;

const PROBLEM: Record<string, string> = {
  publishing_off: "The control API does not write a copy for the gateway.",
  database_unreadable: "The control API cannot read its keys.",
  gateway_copy_unwritable: "The control API cannot write the gateway's copy.",
  gateway_copy_ahead: "The gateway's copy is newer than the keys in the database, as after a restore from an old backup.",
  other: "The control API reported a problem that this page has no words for.",
};

const stateOf = (k: ApiKey): { label: string; tone: Tone } =>
  k.status === "active" ? { label: "Active", tone: "ok" } : k.revokedAt || k.status === "revoked" ? { label: "Revoked", tone: "neutral" } : { label: k.status, tone: "warn" };

// GatewayCopy says whether the keys below are written where the gateway reads them.
// The gateway loads that copy a little later and nothing reports when, so the page does not say that it has them.
function GatewayCopy({ api }: { api: ConsoleApi }) {
  const poll = usePoll((signal) => api.getKeySnapshot(signal), KEYS_POLL_MS, "key-snapshot");
  const s = poll.data?.data;
  if (poll.error) return <ErrorState error={poll.error} staleSince={poll.updatedAt} onRetry={poll.refresh} />;
  if (!s) return null;
  return (
    <section className="panel calm" aria-label="The gateway's copy of the keys">
      <StatusPill tone={s.problem ? "bad" : s.inStep ? "ok" : "warn"}>{s.problem ? "The gateway's copy has a problem" : s.inStep ? "Every change is written for the gateway" : "The last change is not written for the gateway yet"}</StatusPill>
      <span className="sub">
        {s.problem ? `${PROBLEM[s.problem] ?? PROBLEM.other} ` : ""}
        Version {s.publishedVersion} of {s.databaseVersion}, written {whenOr(s.publishedAt, "never")}. The gateway loads it shortly after, and a revoked key works until then.
      </span>
    </section>
  );
}

function Keys({ api, tenant, side, admin }: { api: ConsoleApi; tenant: string; side: ReactNode; admin: boolean }) {
  const poll = usePoll((signal) => api.listKeys(tenant, signal), KEYS_POLL_MS, `keys:${tenant}`);
  return (
    <Reading id="keys-h" title="API keys" headline={admin ? "The keys a tenant's programs call the gateway with." : "The keys your programs call the gateway with."} poll={poll} side={side} tiles={3}>
      {({ keys, truncated }, at) => {
        const active = keys.filter((k) => k.status === "active");
        const oldest = active.map((k) => k.createdAt).sort()[0];
        return (
          <>
            <KpiRow
              items={[
                { label: "Active", value: truncated ? "—" : String(active.length), hint: "usable once the gateway has them" },
                { label: "Revoked", value: truncated ? "—" : String(keys.length - active.length), hint: "refused once the gateway has the change" },
                { label: "Oldest active key", value: truncated || !oldest ? "—" : fmtSpan(at.getTime() - Date.parse(oldest)), hint: "a key does not run out by itself" },
              ]}
            />
            {admin && <GatewayCopy api={api} />}
            {keys.length === 0 ? (
              <EmptyState title="No API key">{admin ? "This tenant has no key, so no program of it can call the gateway." : "Your tenant has no key yet, so no program can call the gateway."}</EmptyState>
            ) : (
              <div className="panel">
                <DataTable
                  label="API keys"
                  rows={[...keys].sort((a, b) => Number(b.status === "active") - Number(a.status === "active") || b.createdAt.localeCompare(a.createdAt))}
                  keyOf={(k) => k.id}
                  columns={[
                    { name: "Key", cell: (k) => <><span className="mono">{k.keyPrefix}…</span><div className="sub">{k.id}</div></> },
                    { name: "State", cell: (k) => <StatusPill tone={stateOf(k).tone}>{stateOf(k).label}</StatusPill> },
                    { name: "May do", cell: (k) => k.scopes.join(", ") || "—" },
                    { name: "Issued", cell: (k) => <>{whenOr(k.createdAt)}{k.createdBy && <div className="sub">by {k.createdBy}</div>}</> },
                    { name: "Revoked", cell: (k) => <>{whenOr(k.revokedAt)}{k.revokedBy && <div className="sub">by {k.revokedBy}</div>}</> },
                  ]}
                />
                <p className="footnote">Only the start of a key is kept, so a lost key cannot be read here. This page only shows keys and changes none. The gateway keeps its own copy of the keys, so a key marked as revoked here works until that copy has the change.</p>
              </div>
            )}
            <Cut when={truncated} what="keys" />
          </>
        );
      }}
    </Reading>
  );
}

// ApiKeys shows one tenant's keys, and to an administrator whether the gateway has them as well.
export function ApiKeys({ api, own, route }: { api: ConsoleApi; own: string | undefined; route: Route }) {
  const picked = useTenant(api, own, route);
  if (picked.tenant === undefined)
    return (
      <section aria-labelledby="keys-h" data-state={picked.error || picked.none ? "ready" : "loading"}>
        <PageHeader id="keys-h" title="API keys" />
        <TenantTrouble state={picked} />
      </section>
    );
  return (
    <>
      <Keys key={picked.tenant} api={api} tenant={picked.tenant} admin={own === undefined} side={own === undefined && <TenantPick names={picked.names} tenant={picked.tenant} page="keys" />} />
      <TenantTrouble state={picked} />
    </>
  );
}
