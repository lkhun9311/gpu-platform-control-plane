import type { ApiError } from "./client";

// These types mirror components.schemas in openapi.yaml.
// They are kept by hand because the contract is a handful of operations, and a generator would be the larger dependency.

export interface Condition {
  type: string;
  status: string;
  reason?: string;
  message?: string;
  lastTransitionTime?: string;
}

export interface Deployment {
  namespace: string;
  name: string;
  model: string;
  generation: number;
  observedGeneration: number;
  // Null under an External replicas owner or spec.autoscaling, whose target lives on the Deployment the autoscaler scales and not here.
  desiredReplicas: number | null;
  readyReplicas: number;
  engineProfile: string | null;
  routingPolicy: string | null;
  phase: string;
  lastTransitionTime: string | null;
  conditions: Condition[];
}

export interface TenantUsage {
  tenant: string;
  requests: number;
  // Null when the source does not say how its requests were counted, which is the case for the control API.
  engineFinal: number | null;
  enginePartial: number | null;
  estimated: number | null;
  unknown: number | null;
  inputTokens: number;
  outputTokens: number;
  costUSD: number | null;
  // Null when the source does not say how many records its cost leaves out.
  unpriced: number | null;
}

export interface UsageReport {
  scope: string;
  notice: string;
  from: string;
  to: string;
  // Null when the source does not say.
  lostRecords: number | null;
  tenants: TenantUsage[];
}

export const LATENCY_WINDOWS = ["15m", "1h", "6h", "24h"] as const;
export type LatencyWindow = (typeof LATENCY_WINDOWS)[number];

export interface Histogram {
  metric: string;
  // False when Prometheus holds no sample of the metric in the window, which is not the same as zero observations.
  // It cannot say why: the gateway may not export the metric, or Prometheus may not have scraped it in that time.
  sampled: boolean;
  // increase() extrapolates to the window edges, so this is an estimate and can be fractional.
  count: number;
  buckets: { le: string; cumulative: number }[];
  quantiles: { q: number; seconds: number | null }[];
}

export interface LatencySnapshot {
  window: LatencyWindow;
  histograms: Histogram[];
}

export type AuditEventType =
  | "key.issued"
  | "key.revoked"
  | "deployment.created"
  | "deployment.updated"
  | "deployment.deleted";

export interface AuditEvent {
  id: string;
  at: string;
  type: AuditEventType;
  actor: string;
  target: string;
  detail?: string;
}

// PlaygroundModels is what the signed-in person can chat with, and the tenant that pays for it.
export interface PlaygroundModels {
  tenant: string;
  models: string[];
}

export interface ChatRequest {
  // The tenant the conversation was held under; the server refuses the chat when the account belongs to another one by now.
  tenant: string;
  model: string;
  messages: { role: "user" | "assistant"; content: string }[];
}

// How a reply ended; only "complete" is a whole answer.
export type ReplyEnd =
  | { kind: "complete"; finish: string | null }
  | { kind: "stopped" }
  | { kind: "failed"; error: ApiError };

// One handling of a request, as the usage ledger counted it.
export interface RequestRecord {
  id: string;
  model: string;
  status: number;
  outcome: string;
  // Null when the engine did not report them, which is not zero tokens.
  inputTokens: number | null;
  outputTokens: number | null;
  // Null when the model had no price or the tokens are not known.
  costUSD: number | null;
  startedAt: string;
  endedAt: string;
  traceId: string | null;
}

export interface RequestUsage {
  requestId: string;
  // Empty until the ledger's copy has the request, and also when it never will.
  records: RequestRecord[];
}

// Where a screen's numbers came from.
// It travels with every result so no screen can render data without being able to say whether it is real.
export interface DataSource {
  kind: "live" | "mock";
  via: string;
}

export interface Sourced<T> {
  data: T;
  source: DataSource;
}
