import type { ConsoleApi } from "../api/client";
import { DataTable } from "../components/DataTable";
import { Reading, whenOr } from "../components/Reading";
import { EmptyState, KpiRow, answered, fmtInt } from "../components/common";
import { link } from "../route";
import { usePoll } from "../usePoll";

const TENANTS_POLL_MS = 60000;

// Tenants lists who uses the platform, with the way to each tenant's keys, invoices and records.
export function Tenants({ api }: { api: ConsoleApi }) {
  const poll = usePoll((signal) => api.listTenants(signal), TENANTS_POLL_MS, "tenants");
  const quotas = usePoll((signal) => api.listQuotas(signal), TENANTS_POLL_MS, "tenants-quotas");
  const list = quotas.data?.data;
  const known = !quotas.error && list && answered(list.sources.quotaPolicies) ? list : undefined;
  return (
    <Reading id="tenants-h" title="Tenants" headline="Everyone who uses the platform, and what each may use." poll={poll} tiles={3}>
      {(tenants) => {
        const quotaOf = (id: string) => known?.quotas.find((q) => q.tenant === id);
        const without = known && !known.truncated ? tenants.filter((t) => !quotaOf(t.id)).length : undefined;
        return (
          <>
            <KpiRow
              items={[
                { label: "Tenants", value: String(tenants.length), hint: "registered in the control API" },
                { label: "Without a quota", value: without === undefined ? "—" : String(without), tone: without ? "warn" : undefined, hint: without === undefined ? "the quotas are not known now" : without > 0 ? "no request of theirs gets through" : "every tenant has one" },
              ]}
            />
            {tenants.length === 0 ? (
              <EmptyState title="No tenant">A tenant appears here when an administrator registers it.</EmptyState>
            ) : (
              <div className="panel">
                <DataTable
                  label="Tenants"
                  rows={[...tenants].sort((a, b) => a.id.localeCompare(b.id))}
                  keyOf={(t) => t.id}
                  columns={[
                    { name: "Tenant", cell: (t) => <>{t.id}{t.displayName !== t.id && <div className="sub">{t.displayName}</div>}</> },
                    {
                      name: "GPUs in use",
                      num: true,
                      cell: (t) => {
                        const q = quotaOf(t.id);
                        return q ? `${q.gpusUsed ?? "—"} of ${q.gpuLimit}` : "—";
                      },
                    },
                    {
                      name: "Requests a minute",
                      num: true,
                      cell: (t) => {
                        const q = quotaOf(t.id);
                        return q ? (q.requestsPerMinute === null ? "No limit set" : fmtInt(q.requestsPerMinute)) : "—";
                      },
                    },
                    { name: "Registered", cell: (t) => <>{whenOr(t.createdAt)}{t.createdBy && <div className="sub">by {t.createdBy}</div>}</> },
                    {
                      name: "More",
                      cell: (t) => (
                        <span className="links">
                          <a href={link("keys", null, { tenant: t.id })}>API keys</a>
                          <a href={link("invoices", null, { tenant: t.id })}>Invoices</a>
                          <a href={link("records", null, { tenant: t.id })}>Records</a>
                        </span>
                      ),
                    },
                  ]}
                />
              </div>
            )}
          </>
        );
      }}
    </Reading>
  );
}
