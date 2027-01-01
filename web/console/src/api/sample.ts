import type { ConsoleApi } from "./client";
import { QUANTILES, LATENCY_METRICS } from "./prometheus";
import { sampleCompute, sampleTenantDeployments } from "./sample-compute";
import { sampleAlarms, sampleChanges, sampleGraph, sampleIncident, sampleLogs, sampleRequests } from "./sample-ops";
import type { DataSource, Deployment, Histogram, LatencyWindow, RequestRecord, UsageReport } from "./types";

// Sample mode feeds every screen from these fixtures, for screenshots and for a demo with no cluster behind it.
// Every result carries kind "mock", so each screen shows the Sample data badge and nothing here can pass for a measurement.
export const SAMPLE_SOURCE: DataSource = {
  kind: "mock",
  via: "Fixed example values for screenshots and demos (VITE_CONSOLE_DATA=sample), not read from any cluster.",
};

const DEPLOYMENTS: Deployment[] = [
  {
    namespace: "tenant-a",
    name: "chat-8b",
    model: "llama-3.1-8b-instruct",
    generation: 7,
    observedGeneration: 7,
    desiredReplicas: 3,
    readyReplicas: 3,
    engineProfile: "v0.27.1-a10g-prefix-cache",
    routingPolicy: "PrefixAffinity",
    phase: "Ready",
    lastTransitionTime: "2026-12-04T08:12:00Z",
    conditions: [{ type: "Available", status: "True", reason: "MinimumReplicasAvailable" }],
  },
  {
    namespace: "tenant-a",
    name: "summarize-8b",
    model: "llama-3.1-8b-instruct",
    generation: 4,
    observedGeneration: 4,
    desiredReplicas: 3,
    readyReplicas: 2,
    engineProfile: "v0.27.1-a10g",
    routingPolicy: "LeastQueue",
    phase: "Progressing",
    lastTransitionTime: "2026-12-04T09:41:00Z",
    conditions: [{ type: "Available", status: "True", reason: "MinimumReplicasAvailable" }],
  },
  {
    namespace: "tenant-b",
    name: "code-7b",
    model: "qwen2.5-coder-7b",
    generation: 2,
    observedGeneration: 2,
    desiredReplicas: 1,
    readyReplicas: 0,
    engineProfile: "v0.27.1-a10g",
    routingPolicy: "RoundRobin",
    phase: "Degraded",
    lastTransitionTime: "2026-12-04T09:05:00Z",
    conditions: [
      { type: "Available", status: "False", reason: "ProgressDeadlineExceeded", message: "no replica became ready in 10m" },
    ],
  },
  {
    namespace: "tenant-c",
    name: "embed-small",
    model: "bge-small-en",
    generation: 3,
    observedGeneration: 3,
    desiredReplicas: null,
    readyReplicas: 2,
    engineProfile: null,
    routingPolicy: null,
    phase: "Ready",
    lastTransitionTime: "2026-12-03T22:30:00Z",
    conditions: [{ type: "Available", status: "True", reason: "MinimumReplicasAvailable" }],
  },
];

const USAGE: UsageReport = {
  scope: "sample ledger",
  notice: "best-effort per-tenant usage telemetry, not a billing record",
  from: "2026-12-03T10:00:00Z",
  to: "2026-12-04T10:00:00Z",
  lostRecords: 0,
  tenants: [
    { tenant: "tenant-a", requests: 18420, engineFinal: 17890, enginePartial: 310, estimated: 160, unknown: 60, inputTokens: 21450000, outputTokens: 6120000, costUSD: 4.82, unpriced: 0 },
    { tenant: "tenant-b", requests: 6210, engineFinal: 5480, enginePartial: 120, estimated: 540, unknown: 70, inputTokens: 5830000, outputTokens: 2970000, costUSD: 1.61, unpriced: 0 },
    { tenant: "tenant-c", requests: 2950, engineFinal: 2950, enginePartial: 0, estimated: 0, unknown: 0, inputTokens: 1180000, outputTokens: 0, costUSD: null, unpriced: 2950 },
  ],
};

// interpolate applies histogram_quantile's linear rule, so the fixture's percentiles agree with its own buckets.
function interpolate(edges: number[], counts: number[], q: number): number | null {
  const total = counts.reduce((a, b) => a + b, 0);
  if (total === 0) return null;
  const rank = q * total;
  let cum = 0;
  for (let i = 0; i < counts.length; i++) {
    const c = counts[i] ?? 0;
    if (cum + c >= rank) {
      const lower = i === 0 ? 0 : (edges[i - 1] ?? 0);
      const upper = edges[i] ?? lower;
      if (!Number.isFinite(upper)) return lower;
      return lower + (upper - lower) * ((rank - cum) / (c || 1));
    }
    cum += c;
  }
  return null;
}

function histogram(metric: string, edges: number[], counts: number[]): Histogram {
  let cum = 0;
  return {
    metric,
    sampled: true,
    count: counts.reduce((a, b) => a + b, 0),
    buckets: edges.map((e, i) => {
      cum += counts[i] ?? 0;
      return { le: Number.isFinite(e) ? String(e) : "+Inf", cumulative: cum };
    }),
    quantiles: QUANTILES.map((q) => ({ q, seconds: interpolate(edges, counts, q) })),
  };
}

const INF = Number.POSITIVE_INFINITY;

// Bucket edges are the gateway's own, from internal/gateway/metrics.go.
const LATENCY = [
  histogram(LATENCY_METRICS[0], [0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 1.5, 2.5, 5, 10, 30, INF], [0, 0, 12, 160, 2410, 3920, 1260, 310, 120, 40, 9, 2, 0]),
  histogram(LATENCY_METRICS[1], [0.001, 0.005, 0.01, 0.02, 0.03, 0.05, 0.075, 0.1, 0.15, 0.25, 0.5, 1, 2.5, 5, INF], [9200, 1800, 2400, 31000, 52000, 18400, 4100, 1300, 620, 240, 80, 22, 4, 1, 0]),
  histogram(LATENCY_METRICS[2], [0.001, 0.01, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 25, 30, INF], [7300, 420, 260, 190, 150, 96, 41, 12, 3, 0, 0, 0, 0]),
];

const SAMPLE_REQUEST = "console-SAMPLE0000000000000000000";
const SAMPLE_REPLY =
  "A prefix cache keeps the computed start of recent prompts.\n\nWhen a new request begins with the same text, the model server skips that part and starts answering sooner.";
const SAMPLE_RECORD: RequestRecord = {
  id: "sample-1",
  model: "llama-3.1-8b-instruct",
  status: 200,
  outcome: "completed",
  inputTokens: 21,
  outputTokens: 34,
  cachedInputTokens: 16,
  costUSD: 0.0000089,
  startedAt: "2026-12-04T09:59:58Z",
  endedAt: "2026-12-04T10:00:00Z",
  traceId: null,
};

// tenant makes it one tenant's view, with only that tenant's figures in it.
export function createSampleApi(tenant?: string): ConsoleApi {
  return {
    ...sampleCompute(SAMPLE_SOURCE, DEPLOYMENTS, tenant),
    async listDeployments() {
      return { data: DEPLOYMENTS, source: SAMPLE_SOURCE };
    },
    async getUsage() {
      return { data: tenant ? { ...USAGE, tenants: USAGE.tenants.filter((t) => t.tenant === tenant) } : USAGE, source: SAMPLE_SOURCE };
    },
    async getLatency(window: LatencyWindow) {
      return { data: { window, histograms: LATENCY }, source: SAMPLE_SOURCE };
    },
    async listAuditEvents() {
      return { data: { entries: sampleChanges(Date.now()), next: null }, source: SAMPLE_SOURCE };
    },
    async listTenantDeployments() {
      return { data: sampleTenantDeployments(DEPLOYMENTS, tenant ?? "tenant-a"), source: SAMPLE_SOURCE };
    },
    async listTenantAudit() {
      const at = "2026-12-04T09:26:00Z";
      return { data: { entries: [{ position: 12, at, actorKind: "ADMINISTRATOR", action: "key.issue", target: "key-0007", actor: null, detail: null }, { position: 11, at: "2026-12-04T08:10:00Z", actorKind: "YOU", action: "release.outcome", target: "chat-8b", actor: "you", detail: null }], next: null }, source: SAMPLE_SOURCE };
    },
    async listModels() {
      return { data: { tenant: "tenant-a", models: ["llama-3.1-8b-instruct", "summarize-8b"] }, source: SAMPLE_SOURCE };
    },
    async chat(_request, on, signal) {
      on.start(SAMPLE_REQUEST);
      for (const word of SAMPLE_REPLY.split(/(?<= )/)) {
        await new Promise((resolve) => setTimeout(resolve, 15));
        if (signal.aborted) return { kind: "stopped" };
        on.text(word, 0.21);
      }
      return { kind: "complete", finish: "stop" };
    },
    async listAlarms() {
      return { data: sampleAlarms(Date.now()), source: SAMPLE_SOURCE };
    },
    async getAlarmGraph(_name, range) {
      return { data: sampleGraph(range.from, range.to, Date.now()), source: SAMPLE_SOURCE };
    },
    async searchLogs(filter) {
      return { data: sampleLogs(filter, Date.now()), source: SAMPLE_SOURCE };
    },
    async listRequests(filter) {
      return { data: sampleRequests(filter, Date.now()), source: SAMPLE_SOURCE };
    },
    async explainRequest({ requestId }) {
      return { data: sampleIncident(requestId, Date.now()), source: SAMPLE_SOURCE };
    },
    async getRequestUsage(requestId) {
      return { data: { requestId, records: [SAMPLE_RECORD], truncated: false }, source: SAMPLE_SOURCE };
    },
  };
}
