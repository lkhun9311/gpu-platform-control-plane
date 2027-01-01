import type { ConsoleApi } from "../api/client";
import { DataTable } from "../components/DataTable";
import { Cut, Missing, Reading, orDash, sumAll, whenOr, restOf } from "../components/Reading";
import { StackRows } from "../components/StackRows";
import { EmptyState, KpiRow, StatusPill, answered, fmtInt, useViewToggle, type Tone } from "../components/common";
import { usePoll } from "../usePoll";
import { quotaRow } from "./Queues";

export const QUOTAS_POLL_MS = 60000;

const STATE: Record<string, { label: string; tone: Tone }> = {
  Synced: { label: "In force", tone: "ok" },
  Pending: { label: "Being set up", tone: "progress" },
  Degraded: { label: "Not fully set up", tone: "bad" },
  ACTIVE: { label: "In force", tone: "ok" },
  PENDING: { label: "Being set up", tone: "progress" },
  PROBLEM: { label: "Not fully set up", tone: "bad" },
};
const stateOf = (s: string) => STATE[s] ?? { label: "State not known", tone: "warn" as Tone };

const rate = (perMinute: number | null, burst: number | null) => (perMinute === null ? "No limit set" : `${fmtInt(perMinute)} a minute${burst === null ? "" : `, ${fmtInt(burst)} at once`}`);

// Quotas shows what each tenant may use and how much of it is in use.
export function Quotas({ api }: { api: ConsoleApi }) {
  const poll = usePoll((signal) => api.listQuotas(signal), QUOTAS_POLL_MS, "quotas");
  const [asTable, toggle] = useViewToggle();
  return (
    <Reading id="quotas-h" title="Quotas" headline="The GPUs and the request rate each tenant may use." poll={poll}>
      {({ quotas, sources, truncated }) => {
        const rows = quotas.flatMap((q) => quotaRow(q.tenant, q.gpusUsed, q.gpuLimit) ?? []);
        const silent = quotas.filter((q) => q.gpusUsed === null).map((q) => q.tenant);
        const full = quotas.filter((q) => q.gpusUsed !== null && q.gpuLimit > 0 && q.gpusUsed >= q.gpuLimit).length;
        // A tenant whose use nobody knows can be at its limit too, so then the ones seen are only some of them.
        const counted = !truncated && silent.length === 0;
        const bad = quotas.filter((q) => q.phase === "Degraded").length;
        // A policy that is being set up, or whose phase nobody can read, is not in force yet.
        const waiting = quotas.filter((q) => q.phase !== "Degraded" && stateOf(q.phase).label !== "In force").length;
        const used = sumAll(quotas, (q) => q.gpusUsed, truncated);
        return (
          <>
            <Missing sources={sources} />
            {answered(sources.quotaPolicies) && (
              <>
                <KpiRow
                  items={[
                    { label: "GPUs in use", value: orDash(used), unit: truncated ? undefined : `of ${sumAll(quotas, (q) => q.gpuLimit)}`, hint: used === null ? "not known for every tenant" : "of what all tenants may use" },
                    { label: "At their limit", value: counted ? String(full) : "—", unit: !counted ? undefined : full === 1 ? "tenant" : "tenants", tone: full > 0 ? "warn" : undefined, hint: counted ? "no room for more GPU work" : full > 0 ? `at least ${full} with no room left` : "not known for every tenant" },
                    { label: "Quotas", value: truncated ? "—" : String(quotas.length), tone: bad > 0 ? "bad" : undefined, hint: bad > 0 ? `${bad} not fully set up` : waiting > 0 ? `${waiting} not in force yet` : restOf(truncated, "all of them in force") },
                  ]}
                />
                {quotas.length === 0 ? (
                  <EmptyState title="No quota">A tenant without a quota gets no GPU and no request through.</EmptyState>
                ) : (
                  <>
                    {rows.length > 0 && (
                      <section className="panel" aria-labelledby="use-h">
                        <div className="panel-head">
                          <h2 id="use-h">GPUs in use against the limit</h2>
                          {toggle}
                        </div>
                        {asTable ? (
                          <DataTable
                            label="GPUs in use against the limit"
                            rows={quotas}
                            keyOf={(q) => q.name}
                            columns={[
                              { name: "Tenant", cell: (q) => q.tenant },
                              { name: "In use", num: true, cell: (q) => orDash(q.gpusUsed) },
                              { name: "Limit", num: true, cell: (q) => q.gpuLimit },
                              { name: "Counted from", cell: (q) => (q.usedFrom === "clusterQueue" ? "Its queue" : "Its namespace") },
                            ]}
                          />
                        ) : (
                          <StackRows label="GPUs in use against the limit" axis="GPUs" rows={rows} />
                        )}
                        {silent.length > 0 && <p className="footnote">Without a bar, because its use is not known: {silent.join(", ")}.</p>}
                      </section>
                    )}
                    <section className="panel" aria-labelledby="limits-h">
                      <div className="panel-head">
                        <h2 id="limits-h">Limits of each tenant</h2>
                      </div>
                      <DataTable
                        label="Limits of each tenant"
                        rows={quotas}
                        keyOf={(q) => q.name}
                        columns={[
                          { name: "Tenant", cell: (q) => <>{q.tenant}<div className="sub">namespace {q.namespace}</div></> },
                          { name: "State", cell: (q) => <><StatusPill tone={stateOf(q.phase).tone}>{stateOf(q.phase).label}</StatusPill>{q.message && q.phase !== "Synced" && <div className="sub wrap">{q.message}</div>}</> },
                          { name: "GPUs", num: true, cell: (q) => <>{q.gpuLimit}{q.gpuClass && <div className="sub">{q.gpuClass}</div>}</> },
                          { name: "Requests", cell: (q) => rate(q.requestsPerMinute, q.burst) },
                          { name: "Since", nowrap: true, cell: (q) => whenOr(q.phaseSince) },
                        ]}
                      />
                    </section>
                  </>
                )}
              </>
            )}
            <Cut when={truncated} what="quotas" />
          </>
        );
      }}
    </Reading>
  );
}

// TenantQuota shows a tenant what it may use and what is left of it.
export function TenantQuota({ api }: { api: ConsoleApi }) {
  const poll = usePoll((signal) => api.getTenantQuota(signal), QUOTAS_POLL_MS, "tenant-quota");
  return (
    <Reading id="quota-h" title="Quota" headline="What your tenant may use, and how much of it is in use." poll={poll}>
      {(q) => {
        const row = quotaRow("GPUs", q.gpusUsed, q.gpuLimit);
        const { label, tone } = stateOf(q.state);
        return (
          <>
            <KpiRow
              items={[
                { label: "GPUs in use", value: orDash(q.gpusUsed), unit: `of ${q.gpuLimit}`, hint: q.gpusUsed === null ? "not counted yet" : q.usedFrom === "TRAINING_QUEUE" ? "by your training queue" : "by everything your tenant runs" },
                { label: "GPUs left", value: q.gpusUsed === null ? "—" : String(Math.max(q.gpuLimit - q.gpusUsed, 0)), hint: "that new work can still take" },
                { label: "Requests", value: q.requestsPerMinute === null ? "—" : fmtInt(q.requestsPerMinute), unit: q.requestsPerMinute === null ? undefined : "a minute", hint: q.requestsPerMinute === null ? "no limit is set" : "a request over it is refused" },
                { label: "At once", value: orDash(q.burst), unit: q.burst === null ? undefined : "requests", hint: "after a quiet time" },
              ]}
            />
            <section className="panel" aria-labelledby="use-h">
              <div className="panel-head">
                <h2 id="use-h">GPUs in use against the limit</h2>
                <StatusPill tone={tone}>{label}</StatusPill>
              </div>
              {q.message && <p>{q.message}</p>}
              {row ? <StackRows label="GPUs in use against the limit" axis="GPUs" rows={[row]} /> : <EmptyState title="Use not known">Nothing has counted the GPUs in use yet.</EmptyState>}
              <p className="footnote">Ask a platform administrator to change a limit.</p>
            </section>
          </>
        );
      }}
    </Reading>
  );
}
