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

// A deployment as the control API shows it to the tenant's own people.
export interface TenantDeployment {
  name: string;
  model: string;
  // READY, STARTING, UPDATING, WAITING, FAILED, STOPPED, REMOVING or UNKNOWN; a newer server may say another.
  state: string;
  readyReplicas: number;
  // Null when an autoscaler sets the target.
  desiredReplicas: number | null;
  // By the cluster's clock.
  changedAt: string | null;
  // Null when it is ready.
  reason: { code: string; message: string; action: string } | null;
}

// One change as the control API shows it to the tenant it is about.
export interface TenantAuditEntry {
  // Its number in this tenant's own log, which never changes.
  position: number;
  at: string;
  action: string;
  actorKind: string;
  // Null for an administrator, who is not named.
  actor: string | null;
  target: string | null;
  detail: string | null;
}

// One entry of every tenant's log, as it was written.
export interface AuditEvent {
  id: number;
  at: string;
  action: string;
  actor: string;
  tenant: string | null;
  target: string;
  // JSON.
  detail: string;
}

export interface Page<T> {
  entries: T[];
  // Where the following page starts, or null at the end of the log.
  next: number | null;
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
  // How many of the input tokens came from the prefix cache; null when the engine did not say, which is not a miss.
  cachedInputTokens: number | null;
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
  // True when the request has more records than one answer holds.
  truncated: boolean;
}

// The types from here to Incident are the operations pages' own, which the console's server answers to administrators only.

// SourceState says whether the source behind an answer spoke at all, so an empty list is never read as "nothing happened".
export interface SourceState {
  state: string;
  // Plain words.
  detail?: string;
}

export interface Alarm {
  name: string;
  // firing, pending, inactive, or unknown when Prometheus could not evaluate the rule.
  state: string;
  severity: string;
  since?: string;
  labels: Record<string, string>;
  summary: string;
  description: string;
  runbook?: string;
  expr: string;
  forSeconds: number;
  // Whether the server has a graph for it.
  graph: boolean;
}

export interface AlarmList {
  source: SourceState;
  truncated: boolean;
  alarms: Alarm[];
}

export type GraphUnit = "ratio" | "seconds" | "count";

export interface GraphSeries {
  name: string;
  // What it was measured for, such as one model.
  labels: Record<string, string>;
  // Each window of a rule can have its own.
  limit: number | null;
  // A null value is a time the source has no value for.
  points: [string, number | null][];
}

// GraphPart is one cause's share of a value; all causes add up to it.
export interface GraphPart {
  cause: string;
  labels: Record<string, string>;
  points: [string, number | null][];
}

export interface AlarmGraph {
  source: SourceState;
  unit: GraphUnit;
  stepSeconds: number;
  // Null when the series have different ones.
  limit: number | null;
  // The whole rule in words, because a line above its limit alone does not fire it.
  condition: string;
  truncated: boolean;
  series: GraphSeries[];
  // Absent when the value has no causes that add up to it.
  // It has a source of its own, because the total can be known while its causes are not.
  parts?: { source: SourceState; of: string; series: GraphPart[] };
}

export interface LogFilter {
  from: Date;
  to: Date;
  component?: string;
  requestId?: string;
  tenant?: string;
  q?: string;
  limit?: number;
}

export interface LogLine {
  at: string;
  component: string;
  message: string;
  requestId?: string;
  tenant?: string;
  entryId?: string;
  fields: Record<string, unknown>;
}

export interface LogAnswer {
  source: SourceState;
  // Whether there are more lines than were sent.
  truncated: boolean;
  bucketSeconds: number;
  // cutShort is how many of the lines say that a response was cut short.
  // A time without a line has no bucket.
  buckets: { at: string; lines: number; cutShort: number }[];
  lines: LogLine[];
}

export type RequestOutcome = "cut" | "refused" | "failed" | "ended";

export interface RequestFilter {
  from: Date;
  to: Date;
  // Every request when it is not given.
  outcome?: RequestOutcome;
  limit?: number;
}

export interface RequestSummary {
  requestId: string;
  entryId: string;
  tenant: string;
  model: string;
  // Only the hash of the client's ID was kept, so no report can be asked for with it.
  hashed: boolean;
  startedAt?: string;
  endedAt: string;
  durationMs: number | null;
  // cut, refused, failed or ended.
  outcome: string;
  // What cut it short.
  cause?: string;
  status: number;
}

export interface RequestList {
  source: SourceState;
  truncated: boolean;
  bucketSeconds: number;
  // Counts of every outcome, whichever one is listed; a bucket nothing ended in is left out.
  buckets: { at: string; cut: number; refused: number; failed: number; ended: number }[];
  requests: RequestSummary[];
}

export interface Judged {
  // charged, not charged, unknown or no verdict.
  verdict: string;
  why: string;
}

// Incident is internal/incident's Report as it is, with the changes of the hour before it.
export interface Incident extends Judged {
  requestId: string;
  tenant?: string;
  entryId?: string;
  // Keyed by logs, usage, invoice, trace and, when neighbours' lines were asked for, "logs around it".
  sources: Record<string, { state: string; reason?: string }>;
  ledgerGaps: string[] | null;
  ledgerReadTo?: string;
  leftOut: string[] | null;
  timeline: { at: string; source: string; entryId?: string; text: string }[] | null;
  handlings: ({ entryId: string; tenant: string; cause: string } & Judged)[] | null;
  // Whether the timeline was cut, on which no verdict rests.
  truncated: boolean;
  // From an hour before the request began to its last evidence.
  changes?: { source: SourceState; truncated: boolean; from?: string; to?: string; entries: IncidentChange[] };
}

// IncidentChange is an audit entry as the control API sends it to an administrator.
export interface IncidentChange {
  id: number;
  at: string;
  actor: string;
  action: string;
  tenantId: string | null;
  targetId: string;
  detail: string;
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
