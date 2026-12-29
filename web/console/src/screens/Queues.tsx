import type { ConsoleApi } from "../api/client";
import type { ClusterQueue, WaitingWorkload } from "../api/compute-types";
import { DataTable } from "../components/DataTable";
import { Cut, Missing, Reading, orDash, sumAll, restOf } from "../components/Reading";
import { StackRows, type StackRow } from "../components/StackRows";
import { EmptyState, ErrorState, KpiRow, LoadingState, StatusPill, answered, useViewToggle, type Tone } from "../components/common";
import { fmtSpan } from "../time";
import { usePoll } from "../usePoll";

export const QUEUES_POLL_MS = 30000;

// quotaRow draws a queue's use against its quota; a queue that does not say both has no bar, and the page names it.
export function quotaRow(name: string, used: number | null, quota: number | null, borrowed = 0): StackRow | undefined {
  if (used === null || quota === null) return undefined;
  const own = Math.max(used - borrowed, 0);
  const free = Math.max(quota - own, 0);
  return {
    name,
    parts: [
      { name: "In use, own quota", colour: "part-1", value: own },
      { name: "In use, borrowed", colour: "part-2", value: borrowed },
      { name: "Free quota", colour: "free", value: free },
    ],
    text: `${used} in use of a quota of ${quota}${borrowed > 0 ? `, ${borrowed} borrowed` : `, ${free} free`}`,
  };
}

export function queueState(active: boolean | null): { label: string; tone: Tone } {
  if (active === null) return { label: "State not known", tone: "warn" };
  return active ? { label: "Open", tone: "ok" } : { label: "Closed", tone: "bad" };
}

const STAGE: Record<string, { label: string; tone: Tone }> = {
  queued: { label: "Waiting for GPUs", tone: "warn" },
  admissionChecks: { label: "Has quota, waits for a check", tone: "progress" },
  deactivated: { label: "Switched off", tone: "bad" },
};
export const stageOf = (w: WaitingWorkload) => STAGE[w.stage] ?? { label: "Waiting", tone: "warn" as Tone };

// Work that is switched off, or that has its quota already, is on the list and waits for no GPU.
export const waitsForGpus = (w: WaitingWorkload): boolean => w.stage !== "deactivated" && w.stage !== "admissionChecks";

export const NOT_LOOKED = "Kueue has not looked at it yet.";

const rowsOf = (queues: ClusterQueue[]) => queues.flatMap((q) => quotaRow(q.name, q.gpusUsed, q.gpuQuota, q.gpusBorrowed ?? 0) ?? []);

function Waiting({ api }: { api: ConsoleApi }) {
  const poll = usePoll((signal) => api.listWaiting(signal), QUEUES_POLL_MS, "waiting");
  const data = poll.data?.data;
  const at = poll.updatedAt?.getTime() ?? 0;
  return (
    <section className="panel" aria-labelledby="waiting-h">
      <div className="panel-head">
        <h2 id="waiting-h">Waiting work, with the reason</h2>
      </div>
      {poll.error && <ErrorState error={poll.error} staleSince={poll.updatedAt} onRetry={poll.refresh} />}
      {!data && poll.loading && <LoadingState label="Loading the waiting work" tiles={0} />}
      <Missing sources={data?.sources} />
      {data && answered(data.sources.workloads) && data.workloads.length === 0 && <EmptyState title="Nothing waits">Every workload that asked for GPUs has them.</EmptyState>}
      {data && data.workloads.length > 0 && (
        <DataTable
          label="Waiting work"
          rows={data.workloads}
          keyOf={(w) => `${w.namespace}/${w.name}`}
          columns={[
            {
              name: "Work",
              cell: (w) => (
                <>
                  {w.ownerName ?? w.name}
                  <div className="sub">{[w.tenant ?? `namespace ${w.namespace}`, w.ownerKind].filter(Boolean).join(", ")}</div>
                </>
              ),
            },
            { name: "Queue", nowrap: true, cell: (w) => w.queue },
            { name: "GPUs", num: true, cell: (w) => w.gpus },
            { name: "Priority", num: true, cell: (w) => orDash(w.priority) },
            { name: "Waits for", nowrap: true, cell: (w) => <>{w.since || w.createdAt ? fmtSpan(at - Date.parse(w.since ?? w.createdAt)) : "—"}</> },
            {
              name: "Why",
              cell: (w) => (
                <>
                  <StatusPill tone={stageOf(w).tone}>{stageOf(w).label}</StatusPill>
                  <div className="sub wrap">{w.message || w.reason || NOT_LOOKED}</div>
                  {w.evictedFor && <div className="sub">It ran before and lost its GPUs: {w.evictedFor}</div>}
                </>
              ),
            },
          ]}
        />
      )}
      <Cut when={data?.truncated ?? false} what="waiting workloads" />
    </section>
  );
}

// Queues shows how much of each GPU quota is in use and what still waits.
export function Queues({ api }: { api: ConsoleApi }) {
  const poll = usePoll((signal) => api.listQueues(signal), QUEUES_POLL_MS, "queues");
  const [asTable, toggle] = useViewToggle();
  return (
    <Reading id="queues-h" title="Queues" headline="GPU quota per queue, and the work that waits for it." poll={poll}>
      {({ clusterQueues: queues, localQueues, sources, truncated }) => {
        const rows = rowsOf(queues);
        const silent = queues.filter((q) => q.gpusUsed === null || q.gpuQuota === null).map((q) => q.name);
        const used = sumAll(queues, (q) => q.gpusUsed, truncated);
        const quota = sumAll(queues, (q) => q.gpuQuota, truncated);
        const waiting = sumAll(queues, (q) => q.waiting, truncated);
        const borrowed = sumAll(queues, (q) => q.gpusBorrowed, truncated);
        const closed = queues.filter((q) => q.active === false).length;
        // Kueue has not written the state of a queue it has not looked at, and that queue is not known to be open.
        const unsaid = queues.filter((q) => q.active === null).length;
        return (
          <>
            <Missing sources={sources} />
            {answered(sources.clusterQueues) && (
              <>
                <KpiRow
                  items={[
                    { label: "GPUs in use", value: orDash(used), unit: quota === null ? undefined : `of ${quota}`, hint: "of the quota of every queue" },
                    { label: "Borrowed", value: orDash(borrowed), unit: borrowed === 1 ? "GPU" : "GPUs", hint: "quota that another queue left free" },
                    { label: "Waiting", value: orDash(waiting), unit: waiting === 1 ? "workload" : "workloads", tone: (waiting ?? 0) > 0 ? "warn" : undefined, hint: (waiting ?? 0) > 0 ? "the list below says why" : waiting === null ? "not known for every queue" : "nothing waits" },
                    { label: "Queues", value: truncated ? "—" : String(queues.length), tone: closed > 0 ? "bad" : undefined, hint: closed > 0 ? `${closed} let nothing start` : unsaid > 0 ? `${unsaid} not known to be open` : restOf(truncated, "all of them open") },
                  ]}
                />
                {queues.length === 0 ? (
                  <EmptyState title="No queue">A queue appears here when a quota is set up for a tenant.</EmptyState>
                ) : (
                  <section className="panel" aria-labelledby="quota-h">
                    <div className="panel-head">
                      <h2 id="quota-h">GPUs in use against the quota</h2>
                      {toggle}
                    </div>
                    {asTable || rows.length === 0 ? (
                      <DataTable
                        label="GPU quota of the queues"
                        rows={queues}
                        keyOf={(q) => q.name}
                        columns={[
                          { name: "Queue", cell: (q) => <>{q.name}<div className="sub">{q.tenant ?? "No tenant known"}</div></> },
                          { name: "State", cell: (q) => <><StatusPill tone={queueState(q.active).tone}>{queueState(q.active).label}</StatusPill>{q.active !== true && q.message && <div className="sub">{q.message}</div>}</> },
                          { name: "Shares with", cell: (q) => q.cohort ?? "—" },
                          { name: "GPUs in use", num: true, cell: (q) => orDash(q.gpusUsed) },
                          { name: "Borrowed", num: true, cell: (q) => orDash(q.gpusBorrowed) },
                          { name: "Quota", num: true, cell: (q) => orDash(q.gpuQuota) },
                          { name: "Running", num: true, cell: (q) => orDash(q.admitted) },
                          { name: "Waiting", num: true, cell: (q) => orDash(q.waiting) },
                        ]}
                      />
                    ) : (
                      <StackRows label="GPUs in use against the quota" axis="GPUs" rows={rows} />
                    )}
                    {silent.length > 0 && <p className="footnote">Without a bar, because its use or its quota is not known: {silent.join(", ")}.</p>}
                  </section>
                )}
              </>
            )}
            <Waiting api={api} />
            {localQueues.length > 0 && (
              <section className="panel" aria-labelledby="local-h">
                <div className="panel-head">
                  <h2 id="local-h">Where tenants submit</h2>
                </div>
                <DataTable
                  label="Queues in the namespaces"
                  rows={localQueues}
                  keyOf={(q) => `${q.namespace}/${q.name}`}
                  columns={[
                    { name: "Queue", cell: (q) => <><span className="ns">{q.namespace} /</span> {q.name}</> },
                    { name: "Tenant", cell: (q) => q.tenant ?? "—" },
                    { name: "Takes quota from", cell: (q) => q.clusterQueue },
                    { name: "State", cell: (q) => <StatusPill tone={queueState(q.active).tone}>{queueState(q.active).label}</StatusPill> },
                    { name: "GPUs in use", num: true, cell: (q) => orDash(q.gpusUsed) },
                    { name: "Running", num: true, cell: (q) => orDash(q.admitted) },
                    { name: "Waiting", num: true, cell: (q) => orDash(q.waiting) },
                  ]}
                />
              </section>
            )}
            <Cut when={truncated} what="queues" />
          </>
        );
      }}
    </Reading>
  );
}

const TENANT_STATE: Record<string, { label: string; tone: Tone }> = { OPEN: queueState(true), CLOSED: queueState(false) };

// TenantQueues shows a tenant's own queues and nothing of who else shares their quota.
export function TenantQueues({ api }: { api: ConsoleApi }) {
  const poll = usePoll((signal) => api.listTenantQueues(signal), QUEUES_POLL_MS, "tenant-queues");
  return (
    <Reading id="queues-h" title="Queues" headline="Where your training jobs wait for GPUs." poll={poll}>
      {({ items, truncated }) => {
        const waiting = sumAll(items, (q) => q.waiting, truncated);
        return (
          <>
            <KpiRow
              items={[
                { label: "GPUs in use", value: orDash(sumAll(items, (q) => q.gpusUsed, truncated)), hint: "by the work of your queues" },
                { label: "Running", value: orDash(sumAll(items, (q) => q.admitted, truncated)), unit: "in all", hint: "jobs that have their GPUs" },
                { label: "Waiting", value: orDash(waiting), unit: waiting === 1 ? "job" : "jobs", tone: (waiting ?? 0) > 0 ? "warn" : undefined, hint: <a href="#/training">Training jobs say why</a> },
              ]}
            />
            {items.length === 0 ? (
              <EmptyState title="No queue">A platform administrator sets up a queue with your GPU quota.</EmptyState>
            ) : (
              <div className="panel">
                <DataTable
                  label="Your queues"
                  rows={items}
                  keyOf={(q) => q.name}
                  columns={[
                    { name: "Queue", cell: (q) => q.name },
                    {
                      name: "State",
                      cell: (q) => {
                        const { label, tone } = TENANT_STATE[q.state] ?? queueState(null);
                        return (
                          <>
                            <StatusPill tone={tone}>{label}</StatusPill>
                            {q.message && <div className="sub">{q.message}</div>}
                          </>
                        );
                      },
                    },
                    { name: "GPUs in use", num: true, cell: (q) => orDash(q.gpusUsed) },
                    { name: "Running", num: true, cell: (q) => orDash(q.admitted) },
                    { name: "Waiting", num: true, cell: (q) => orDash(q.waiting) },
                  ]}
                />
              </div>
            )}
            <Cut when={truncated} what="queues" />
          </>
        );
      }}
    </Reading>
  );
}

