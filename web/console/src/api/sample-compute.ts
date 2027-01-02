import type { ComputeApi, DeploymentDetail, GpuNode, TrainingJob } from "./compute-types";
import type { Deployment, DataSource, TenantDeployment } from "./types";

const OK = { state: "answered" };
const HOUR = 3600e3;

const node = (name: string, over: Partial<GpuNode>): GpuNode => ({
  name,
  ready: true,
  schedulable: true,
  gpuClass: "a10g",
  machineType: "g5.12xlarge",
  gpus: 4,
  gpusAllocatable: 4,
  gpusHeld: 0,
  health: { phase: "Ready", since: "2026-12-01T06:00:00Z" },
  holders: [],
  ...over,
});
const holder = (tenant: string, pod: string, gpus: number) => ({ tenant, namespace: tenant, pod, gpus });

const NODES: GpuNode[] = [
  node("gpu-node-1", { gpusHeld: 4, holders: [holder("tenant-a", "chat-8b-0", 1), holder("tenant-a", "chat-8b-1", 1), holder("tenant-a", "summarize-8b-0", 1), holder("tenant-c", "embed-small-0", 1)] }),
  node("gpu-node-2", { gpusHeld: 3, holders: [holder("tenant-a", "chat-8b-2", 1), holder("tenant-a", "summarize-8b-1", 1), holder("tenant-c", "embed-small-1", 1)] }),
  node("gpu-node-3", { gpusHeld: 4, holders: [holder("tenant-b", "finetune-code-0", 4)] }),
  node("gpu-node-4", { gpusHeld: 4, holders: [holder("tenant-b", "finetune-code-1", 4)] }),
  node("gpu-node-5", { gpusHeld: 0, gpusAllocatable: 3, schedulable: false, health: { phase: "Quarantine", signalSource: "XID", signalCode: "79", since: "2026-12-04T08:47:00Z" } }),
  node("gpu-node-6", { machineType: "g5.2xlarge", gpus: 1, gpusAllocatable: 1, gpusHeld: 1, holders: [holder("tenant-a", "eval-nightly-0", 1)] }),
];

const job = (name: string, over: Partial<TrainingJob>): TrainingJob => ({
  namespace: "tenant-b",
  name,
  tenant: "tenant-b",
  queue: "training",
  phase: "Running",
  gpuClass: "a10g",
  pods: 1,
  gpusPerPod: 1,
  gpus: 1,
  distributed: false,
  readyRanks: null,
  maxRestarts: 0,
  attempts: [],
  createdAt: "2026-12-04T07:10:00Z",
  admittedAt: null,
  runningAt: null,
  admitToRunningSeconds: null,
  phaseSince: null,
  ...over,
});
const attempt = (number: number, state: string, trigger?: string) => ({ number, state, trigger, nodes: [], createdAt: null, allRanksReadyAt: null, failureObservedAt: null, stopConfirmedAt: null });

const JOBS: TrainingJob[] = [
  job("finetune-code", { pods: 2, gpusPerPod: 4, gpus: 8, distributed: true, readyRanks: 2, maxRestarts: 2, attempts: [attempt(1, "Stopped", "NodeFault"), attempt(2, "Active")], admittedAt: "2026-12-04T08:58:00Z", runningAt: "2026-12-04T09:01:20Z", admitToRunningSeconds: "200" }),
  job("eval-nightly", { namespace: "tenant-a", tenant: "tenant-a", admittedAt: "2026-12-04T09:40:00Z", runningAt: "2026-12-04T09:41:05Z", admitToRunningSeconds: "65", createdAt: "2026-12-04T09:39:00Z" }),
  job("finetune-chat", { namespace: "tenant-a", tenant: "tenant-a", phase: "Pending", pods: 2, gpusPerPod: 2, gpus: 4, distributed: true, createdAt: "2026-12-04T09:18:00Z" }),
  job("distill-small", { namespace: "tenant-c", tenant: "tenant-c", phase: "Failed", createdAt: "2026-12-04T05:30:00Z", admittedAt: "2026-12-04T05:31:00Z", runningAt: "2026-12-04T05:33:00Z", phaseSince: "2026-12-04T06:02:00Z", maxRestarts: 1, attempts: [attempt(1, "Stopped", "RankFailed"), attempt(2, "Stopped", "RankFailed")] }),
  job("tokenizer-test", { phase: "Succeeded", createdAt: "2026-12-04T04:00:00Z", admittedAt: "2026-12-04T04:00:30Z", runningAt: "2026-12-04T04:01:10Z", phaseSince: "2026-12-04T04:22:00Z" }),
];

const queue = (tenant: string, gpuQuota: number, gpusUsed: number, gpusBorrowed: number, waiting: number, admitted: number) => ({ name: `${tenant}-gpu`, tenant, cohort: "shared", active: true, gpuQuota, gpusUsed, gpusBorrowed, waiting, admitted });
const quota = (tenant: string, gpuLimit: number, gpusUsed: number, usedFrom: string, requestsPerMinute: number, burst: number) => ({ name: tenant, tenant, namespace: tenant, gpuClass: "a10g", gpuLimit, gpusUsed, usedFrom, requestsPerMinute, burst, phase: "Synced", phaseSince: "2026-12-01T06:10:00Z" });

const WINDOWS = [
  { windowFrom: "2026-12-04T00:00:00Z", windowTo: "2026-12-05T00:00:00Z", status: "OPEN", final: false, totalUsd: null, totalKrw: null },
  { windowFrom: "2026-12-03T00:00:00Z", windowTo: "2026-12-04T00:00:00Z", status: "RECONCILED", final: true, totalUsd: "4.82", totalKrw: "6893" },
  { windowFrom: "2026-12-02T00:00:00Z", windowTo: "2026-12-03T00:00:00Z", status: "SETTLED", final: true, totalUsd: "4.37", totalKrw: "6249" },
  { windowFrom: "2026-12-01T00:00:00Z", windowTo: "2026-12-02T00:00:00Z", status: "RECONCILED", final: true, totalUsd: "3.96", totalKrw: "5663" },
];

function detailOf(d: Deployment): DeploymentDetail {
  const scaled = d.desiredReplicas === null;
  return {
    namespace: d.namespace,
    name: d.name,
    model: d.model,
    backend: "vllm",
    generation: d.generation,
    observedGeneration: d.observedGeneration,
    deleting: false,
    phase: d.phase,
    desiredReplicas: d.desiredReplicas,
    readyReplicas: d.readyReplicas,
    createdAt: "2026-11-20T02:00:00Z",
    phaseSince: d.lastTransitionTime,
    engine: { kind: "vLLM", profile: d.engineProfile ?? undefined, modelRevision: "0e9e39f249a1", rollout: "Surge", gpuClass: "a10g", gpusPerReplica: 1 },
    release: { owner: "control-api", id: `rel-${d.name}-${d.generation}`, generation: d.generation, current: d.phase === "Ready", previousId: `rel-${d.name}-${d.generation - 1}` },
    autoscaling: scaled
      ? { minReplicas: 1, maxReplicas: 4, targetWaitingPerReplica: 8, targetKVCacheUsagePercent: 80, lastReading: { desiredReplicas: 2, enginesRead: 2, waitingRequests: 5, kvCacheUsagePercent: 41, lastScaleTime: "2026-12-04T07:55:00Z", scaleDownSince: null } }
      : null,
    routing: { policy: d.routingPolicy ?? undefined, endpointSelection: "Gateway" },
    admission: { mode: "Enforce", maxHold: "2s", liveMode: "Enforce" },
    conditions: d.conditions.map((c) => ({ type: c.type, status: c.status, reason: c.reason ?? "", message: c.message ?? "", observedGeneration: d.observedGeneration, lastTransitionTime: d.lastTransitionTime ?? "" })),
  };
}

// The tenant's own view of the same deployments that the administrator's fixtures hold.
export const sampleTenantDeployments = (all: Deployment[], tenant: string): TenantDeployment[] =>
  all
    .filter((d) => d.namespace === tenant)
    .map((d) => ({ name: d.name, model: d.model, state: d.phase === "Ready" ? "READY" : "UPDATING", readyReplicas: d.readyReplicas, desiredReplicas: d.desiredReplicas, changedAt: d.lastTransitionTime, reason: null }));

export function sampleCompute(source: DataSource, deployments: Deployment[], own?: string): ComputeApi {
  const tenant = own ?? "tenant-a";
  // The server names whoever issued a key to an administrator only.
  const by = own === undefined ? "platform-admin" : undefined;
  const give = <T>(data: T) => Promise.resolve({ data, source });
  const ago = (hours: number) => new Date(Date.now() - hours * HOUR).toISOString();
  return {
    listNodes: () => give({ sources: { nodes: OK, nodeHealth: OK, pods: OK, quotaPolicies: OK }, truncated: false, nodes: NODES }),
    listQueues: () =>
      give({
        sources: { clusterQueues: OK, localQueues: OK, quotaPolicies: OK },
        truncated: false,
        clusterQueues: [queue("tenant-a", 4, 1, 0, 1, 1), queue("tenant-b", 6, 8, 2, 0, 1), queue("tenant-c", 2, 0, 0, 0, 0)],
        localQueues: ["tenant-a", "tenant-b", "tenant-c"].map((t, i) => ({ namespace: t, name: "training", tenant: t, clusterQueue: `${t}-gpu`, active: true, gpusUsed: [1, 8, 0][i] ?? 0, waiting: i === 0 ? 1 : 0, admitted: i === 2 ? 0 : 1 })),
      }),
    listWaiting: () =>
      give({
        sources: { workloads: OK, quotaPolicies: OK },
        truncated: false,
        workloads: [{ namespace: "tenant-a", name: "job-finetune-chat-7c1f2", tenant: "tenant-a", queue: "training", ownerKind: "Job", ownerName: "finetune-chat", gpus: 4, priority: 0, stage: "queued", reason: "Pending", message: "couldn't assign flavors to pod set main: insufficient unused quota for nvidia.com/gpu in flavor a10g, 1 more needed", createdAt: "2026-12-04T09:18:00Z", since: "2026-12-04T09:18:00Z" }],
      }),
    listTrainingJobs: () => give({ sources: { trainingJobs: OK, quotaPolicies: OK }, truncated: false, jobs: JOBS }),
    listQuotas: () =>
      give({
        sources: { quotaPolicies: OK, clusterQueues: OK, resourceQuotas: OK },
        truncated: false,
        quotas: [quota("tenant-a", 8, 6, "resourceQuota", 600, 60), quota("tenant-b", 8, 8, "resourceQuota", 300, 30), quota("tenant-c", 4, 2, "resourceQuota", 1200, 120)],
      }),
    listRecoveryTests: () =>
      give({
        sources: { recoveryTests: OK },
        truncated: false,
        tests: [
          { namespace: "tenant-a", name: "kill-chat-copy-3", scenario: "ServingPodKilled", targetKind: "InferenceDeployment", targetName: "chat-8b", targetNamespace: "tenant-a", phase: "Complete", verdict: "Recovered", windowSeconds: 300, recoversWithinSeconds: 180, observedUnhealthy: true, recoveredAtSeconds: 94, relapsedAtSeconds: null, createdAt: "2026-12-03T14:00:00Z", startedAt: "2026-12-03T14:00:05Z", lastObservedAt: "2026-12-03T14:05:05Z" },
          { namespace: "tenant-b", name: "bad-gpu-2", scenario: "DegradedNode", targetKind: "NodeHealth", targetName: "gpu-node-5", phase: "Complete", verdict: "NotRecovered", windowSeconds: 600, recoversWithinSeconds: 300, observedUnhealthy: true, recoveredAtSeconds: null, relapsedAtSeconds: null, createdAt: "2026-12-02T10:00:00Z", startedAt: "2026-12-02T10:00:04Z", lastObservedAt: "2026-12-02T10:10:04Z" },
          { namespace: "tenant-a", name: "kill-chat-copy-2", scenario: "ServingPodKilled", targetKind: "InferenceDeployment", targetName: "chat-8b", targetNamespace: "tenant-a", phase: "Refused", verdict: null, reason: "Nobody watched the target for 40 seconds, so nothing can be said about that time.", windowSeconds: 300, recoversWithinSeconds: 180, observedUnhealthy: false, recoveredAtSeconds: null, relapsedAtSeconds: null, createdAt: "2026-12-01T14:00:00Z", startedAt: "2026-12-01T14:00:05Z", lastObservedAt: "2026-12-01T14:01:00Z" },
        ],
      }),
    getDeployment: (namespace, name) => {
      const d = deployments.find((x) => x.namespace === namespace && x.name === name);
      return give({ sources: { deployment: d ? OK : { state: "missing", detail: "the sample has no such deployment" } }, deployment: d ? detailOf(d) : null });
    },
    listTenantTraining: () =>
      give({
        truncated: false,
        items: JOBS.filter((j) => j.tenant === tenant).map((j) => ({
          name: j.name,
          queue: j.queue,
          state: j.phase === "Pending" ? "WAITING" : "RUNNING",
          pods: j.pods,
          gpusPerPod: j.gpusPerPod,
          gpus: j.gpus,
          readyRanks: j.readyRanks,
          attempts: j.attempts.length,
          maxRestarts: j.maxRestarts,
          createdAt: j.createdAt,
          admittedAt: j.admittedAt,
          runningAt: j.runningAt,
          secondsToStart: j.admitToRunningSeconds,
          changedAt: j.phaseSince,
          reason: j.phase === "Pending" ? { code: "WAITING_FOR_QUOTA", message: "It is in its queue and has no GPUs yet.", action: "Wait. It starts by itself when the queue has room. Stopping another job of your tenant can make room." } : null,
        })),
      }),
    listTenantQueues: () => give({ truncated: false, items: [{ name: "training", state: "OPEN", gpusUsed: 1, waiting: 1, admitted: 1, message: null }] }),
    getTenantQuota: () => give({ state: "ACTIVE", gpuLimit: 8, gpusUsed: 6, usedFrom: "NAMESPACE", requestsPerMinute: 600, burst: 60, message: null }),
    getUsagePanel: (of) =>
      give({
        tenant: of,
        from: "2026-12-01T00:00:00Z",
        to: "2027-01-01T00:00:00Z",
        limits: { source: OK, value: { state: "ACTIVE", gpuLimit: 8, gpusUsed: 6, requestsPerMinute: 600, burst: 60, maxOutputTokens: 4096, maxOpenRequests: null, message: null, notReported: [] } },
        requestRate: { source: OK, value: { perMinute: 212.5, windowSeconds: 120, countedApart: false } },
        budget: { source: OK, value: { monthlyUsd: "50.00" } },
        charged: { source: OK, value: { chargedUsd: "42.18", invoices: 3, notCounted: 1, through: "2026-12-04T00:00:00Z" } },
        tokens: { source: OK, value: { requests: 1840, inputTokens: 2410300, outputTokens: 611200, cache: { reportingRows: 1702, silentRows: 138, inputTokens: 2301100, cachedTokens: 1288600 } } },
      }),
    listTenants: () => give(["a", "b", "c"].map((x) => ({ id: `tenant-${x}`, displayName: { a: "Assistant team", b: "Code team", c: "Search team" }[x] ?? x, createdAt: "2026-11-02T01:00:00Z", createdBy: "platform-admin" }))),
    listKeys: (of) =>
      give({
        truncated: false,
        keys: [
          { id: "key-0007", keyPrefix: `gpk_${of.slice(-1)}7Qx`, scopes: ["inference"], status: "active", createdAt: "2026-12-04T09:26:00Z", revokedAt: null, createdBy: by },
          { id: "key-0004", keyPrefix: `gpk_${of.slice(-1)}2Lm`, scopes: ["inference"], status: "active", createdAt: "2026-11-18T03:12:00Z", revokedAt: null, createdBy: by },
          { id: "key-0002", keyPrefix: `gpk_${of.slice(-1)}9Rt`, scopes: ["inference"], status: "revoked", createdAt: "2026-11-02T01:30:00Z", revokedAt: "2026-11-18T03:20:00Z", createdBy: by, revokedBy: by },
        ],
      }),
    getKeySnapshot: () => give({ databaseVersion: 41, publishedVersion: 41, publishedAt: "2026-12-04T09:26:02Z", inStep: true, problem: null }),
    listUsageSources: () =>
      give({
        truncated: false,
        sources: [
          { source: "gateway-0", configured: true, holdsInvoices: true, caughtUp: "2026-12-04T09:59:40Z", stoppedAt: null },
          { source: "gateway-1", configured: true, holdsInvoices: true, caughtUp: "2026-12-04T09:59:31Z", stoppedAt: null },
          { source: "gateway-old", configured: false, holdsInvoices: false, caughtUp: "2026-11-29T00:00:00Z", stoppedAt: "2026-11-29T00:00:00Z" },
        ],
      }),
    listUsageGaps: (of) => give({ truncated: false, gaps: of === "tenant-a" ? [{ from: ago(44), to: ago(43.8), source: "gateway-1", key: "gap-1", records: 12, reason: "overflow" }] : [] }),
    // A settlement belongs to one invoice's exact window, as on the server.
    listSettlements: (of, { from }) => give({ truncated: false, settlements: of === "tenant-a" && WINDOWS.some((w) => w.windowFrom === from && w.status === "SETTLED") ? [{ about: "gap", uncountedRequests: null, adjustment: "0.013", unit: "USD", settledAt: ago(30), id: 3, source: "gateway-1", gapKey: "gap-1", reason: "Twelve records lost while the disk was full", settledBy: "platform-admin" }] : [] }),
    listInvoices: () => give({ source: OK, truncated: false, invoices: WINDOWS }),
    getInvoice: (of, { from }) => {
      const row = WINDOWS.find((w) => w.windowFrom === from);
      const settled = row?.status === "SETTLED";
      if (!row?.final || row.totalUsd === "3.96") return give({ source: { state: "missing", detail: "the sample has no invoice for this window" }, invoice: null });
      return give({
        source: OK,
        invoice: {
          ...row,
          tenant: of,
          priceVersion: 3,
          requests: 18420,
          inputTokens: 21450000,
          outputTokens: 6120000,
          amountUsdExact: settled ? "4.3702" : "4.8213",
          fx: { rateDate: "2026-12-03", krwPerUsd: "1430", source: "sample rate", sourceDate: "2026-12-03" },
          vatIncluded: false,
          byModel: [{ model: "llama-3.1-8b-instruct", lines: 14210, inputTokens: 16900000, outputTokens: 4870000, amountUsdExact: settled ? "3.4771" : "3.8365" }, { model: "summarize-8b", lines: 4210, inputTokens: 4550000, outputTokens: 1250000, amountUsdExact: settled ? "0.8801" : "0.9848" }],
          byAccuracy: [{ accuracy: "engine_final", lines: 18110, inputTokens: 21180000, outputTokens: 6061000, amountUsdExact: settled ? "4.3107" : "4.7748" }, { accuracy: "engine_partial", lines: 310, inputTokens: 270000, outputTokens: 59000, amountUsdExact: "0.0465" }],
          settlements: settled ? [{ about: "gap", uncountedRequests: null, adjustment: "0.013", unit: "USD", settledAt: "2026-12-03T04:00:00Z" }] : [],
        },
      });
    },
  };
}
