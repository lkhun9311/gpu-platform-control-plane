import type { SourceState, Sourced } from "./types";

// What the server answers about the cluster and the records, field by field.
// A count that is null is not known, which is never the same as none.

// One answer can rest on several reads, and each says for itself whether it answered.
export type Sources = Record<string, SourceState>;

interface FromCluster {
  sources: Sources;
  truncated: boolean;
}

export interface GpuHolder {
  // Null when no quota says whose namespace it is.
  tenant: string | null;
  namespace: string;
  pod: string;
  gpus: number;
}

export interface GpuNode {
  name: string;
  ready: boolean | null;
  schedulable: boolean;
  gpuClass?: string;
  gpuProduct?: string;
  machineType?: string;
  gpus: number | null;
  gpusAllocatable: number | null;
  gpusHeld: number | null;
  // Null when the platform does not watch this node for GPU faults.
  health: { phase: string; signalSource?: string; signalCode?: string; since: string | null } | null;
  holders: GpuHolder[];
}

export interface NodeList extends FromCluster {
  nodes: GpuNode[];
}

interface QueueState {
  // Null while Kueue has not said.
  active: boolean | null;
  reason?: string;
  message?: string;
}

export interface ClusterQueue extends QueueState {
  name: string;
  tenant: string | null;
  cohort?: string;
  gpuQuota: number | null;
  // The borrowed ones are part of these.
  gpusUsed: number | null;
  gpusBorrowed: number | null;
  waiting: number | null;
  admitted: number | null;
}

export interface LocalQueue extends QueueState {
  namespace: string;
  name: string;
  tenant: string | null;
  clusterQueue: string;
  gpusUsed: number | null;
  waiting: number | null;
  admitted: number | null;
}

export interface QueueList extends FromCluster {
  clusterQueues: ClusterQueue[];
  localQueues: LocalQueue[];
}

export interface WaitingWorkload {
  namespace: string;
  name: string;
  tenant: string | null;
  queue: string;
  ownerKind?: string;
  ownerName?: string;
  gpus: number;
  priority: number | null;
  // queued, admissionChecks or deactivated.
  stage: string;
  reason: string;
  message: string;
  evictedFor?: string;
  createdAt: string;
  since: string | null;
}

export interface WaitingList extends FromCluster {
  workloads: WaitingWorkload[];
}

export interface TrainingAttempt {
  number: number;
  state: string;
  trigger?: string;
  waitingFor?: string;
  nodes: string[];
  createdAt: string | null;
  allRanksReadyAt: string | null;
  failureObservedAt: string | null;
  stopConfirmedAt: string | null;
}

export interface TrainingJob {
  namespace: string;
  name: string;
  tenant: string | null;
  queue: string;
  phase: string;
  gpuClass?: string;
  pods: number;
  gpusPerPod: number;
  gpus: number;
  distributed: boolean;
  readyRanks: number | null;
  maxRestarts: number;
  attempts: TrainingAttempt[];
  createdAt: string;
  admittedAt: string | null;
  runningAt: string | null;
  admitToRunningSeconds: string | null;
  phaseSince: string | null;
}

export interface TrainingList extends FromCluster {
  jobs: TrainingJob[];
}

export interface Quota {
  name: string;
  tenant: string;
  namespace: string;
  gpuClass?: string;
  gpuLimit: number;
  gpusUsed: number | null;
  usedFrom: string;
  requestsPerMinute: number | null;
  burst: number | null;
  phase: string;
  reason?: string;
  message?: string;
  phaseSince: string | null;
}

export interface QuotaList extends FromCluster {
  quotas: Quota[];
}

export interface RecoveryTest {
  namespace: string;
  name: string;
  scenario: string;
  targetKind: string;
  targetName: string;
  targetNamespace?: string;
  phase: string;
  verdict: string | null;
  reason?: string;
  windowSeconds: number;
  recoversWithinSeconds: number;
  observedUnhealthy: boolean;
  recoveredAtSeconds: number | null;
  relapsedAtSeconds: number | null;
  createdAt: string;
  startedAt: string | null;
  lastObservedAt: string | null;
}

export interface RecoveryList extends FromCluster {
  tests: RecoveryTest[];
}

export interface DeploymentDetail {
  namespace: string;
  name: string;
  model: string;
  backend?: string;
  generation: number;
  observedGeneration: number;
  deleting: boolean;
  phase: string;
  desiredReplicas: number | null;
  readyReplicas: number;
  createdAt: string;
  phaseSince: string | null;
  engine: {
    kind: string;
    profile?: string;
    modelRevision?: string;
    rollout?: string;
    capacityPolicy?: string;
    silentNodeSeconds?: number;
    transport?: string;
    liveTransport?: string;
    gpuClass?: string;
    gpusPerReplica: number;
  };
  release: { owner?: string; id?: string; generation?: number; current: boolean; previousId?: string };
  autoscaling: {
    minReplicas: number;
    maxReplicas: number;
    targetWaitingPerReplica?: number;
    targetKVCacheUsagePercent?: number;
    lastReading: {
      desiredReplicas: number;
      enginesRead: number;
      waitingRequests: number;
      kvCacheUsagePercent: number;
      lastScaleTime: string | null;
      scaleDownSince: string | null;
    } | null;
  } | null;
  routing: { policy?: string; endpointSelection?: string; liveEndpointSelection?: string };
  admission: { mode: string; maxHold: string | null; liveMode?: string } | null;
  conditions: { type: string; status: string; reason: string; message: string; observedGeneration: number; lastTransitionTime: string | null }[];
}

export interface DeploymentAnswer {
  sources: Sources;
  deployment: DeploymentDetail | null;
}

export interface Tenant {
  id: string;
  displayName: string;
  createdAt: string;
  // Only an administrator is told.
  createdBy?: string;
}

export interface ApiKey {
  id: string;
  keyPrefix: string;
  scopes: string[];
  status: string;
  createdAt: string;
  revokedAt: string | null;
  createdBy?: string;
  revokedBy?: string;
}

export interface KeyList {
  truncated: boolean;
  keys: ApiKey[];
}

export interface KeySnapshot {
  databaseVersion: number;
  publishedVersion: number;
  publishedAt: string | null;
  inStep: boolean;
  problem: string | null;
}

export interface UsageSource {
  source: string;
  configured: boolean;
  holdsInvoices: boolean;
  caughtUp: string | null;
  stoppedAt: string | null;
}

export interface UsageGap {
  from: string;
  to: string | null;
  source?: string;
  key?: string;
  records?: number | null;
  reason?: string;
}

export interface Settlement {
  about: string;
  uncountedRequests: number | null;
  // Exact decimal text, because a JSON number would be rounded.
  adjustment: string;
  unit: string;
  settledAt: string;
  id?: number;
  source?: string;
  gapKey?: string;
  reason?: string;
  settledBy?: string;
}

export interface InvoiceRow {
  windowFrom: string;
  windowTo: string;
  status: string;
  final: boolean;
  totalUsd: string | null;
  totalKrw: string | null;
}

export interface InvoiceList {
  source: SourceState;
  truncated: boolean;
  invoices: InvoiceRow[];
}

export interface Invoice extends InvoiceRow {
  tenant: string;
  priceVersion: number;
  requests: number | null;
  inputTokens: number | null;
  outputTokens: number | null;
  amountUsdExact: string | null;
  fx: { rateDate: string; krwPerUsd: string; source: string; sourceDate: string } | null;
  vatIncluded: boolean;
  byModel: { model: string; lines: number; inputTokens: number; outputTokens: number; amountUsdExact: string }[];
  byAccuracy: { accuracy: string | null; lines: number; inputTokens: number; outputTokens: number; amountUsdExact: string }[];
  settlements: Settlement[];
}

export interface InvoiceAnswer {
  source: SourceState;
  invoice: Invoice | null;
}

export interface TenantTrainingJob {
  name: string;
  queue: string;
  // WAITING, STARTING, RUNNING, SUCCEEDED, FAILED, REMOVING or UNKNOWN; a newer server may say another.
  state: string;
  pods: number;
  gpusPerPod: number;
  gpus: number;
  readyRanks: number | null;
  attempts: number;
  maxRestarts: number;
  createdAt: string | null;
  admittedAt: string | null;
  runningAt: string | null;
  secondsToStart: string | null;
  changedAt: string | null;
  reason: { code: string; message: string; action: string } | null;
}

export interface TenantQueue {
  name: string;
  // OPEN, CLOSED or UNKNOWN.
  state: string;
  gpusUsed: number | null;
  waiting: number | null;
  admitted: number | null;
  message: string | null;
}

export interface TenantQuota {
  // ACTIVE, PENDING or PROBLEM.
  state: string;
  gpuLimit: number;
  gpusUsed: number | null;
  // TRAINING_QUEUE or NAMESPACE.
  usedFrom: string;
  requestsPerMinute: number | null;
  burst: number | null;
  message: string | null;
}

// A part is one source's share of an answer, and its value is null when that source did not answer.
export interface Part<T> {
  source: SourceState;
  value: T | null;
}

export interface CacheUse {
  reportingRows: number;
  // The rows that say nothing of the cache.
  silentRows: number;
  // Both are of the reporting rows alone, and null when there is none.
  inputTokens: number | null;
  cachedTokens: number | null;
}

// UsagePanel is what one tenant may use and has used; from and to are the calendar month in UTC its money and tokens are of.
export interface UsagePanel {
  tenant: string;
  from: string;
  to: string;
  limits: Part<{
    // ACTIVE, PENDING or PROBLEM.
    state: string;
    gpuLimit: number | null;
    gpusUsed: number | null;
    requestsPerMinute: number | null;
    burst: number | null;
    maxOutputTokens: number | null;
    maxOpenRequests: number | null;
    message: string | null;
    // The limits that the control API does not know of, whose null is not "no limit".
    notReported: ("maxOutputTokens" | "maxOpenRequests")[];
  }>;
  // The requests the rate limit let through, averaged over the window.
  // countedApart says that gateway replicas each allowed the whole limit within it.
  requestRate: Part<{ perMinute: number | null; windowSeconds: number; countedApart: boolean }>;
  budget: Part<{ monthlyUsd: string | null }>;
  // chargedUsd is the sum of the month's final invoices, and null until there is one.
  charged: Part<{ chargedUsd: string | null; invoices: number; notCounted: number; through: string | null }>;
  tokens: Part<{ requests: number; inputTokens: number; outputTokens: number; cache: CacheUse }>;
}

type Read<T> = Promise<Sourced<T>>;

// ComputeApi reads the GPU side of the platform and its records.
export interface ComputeApi {
  listNodes(signal?: AbortSignal): Read<NodeList>;
  listQueues(signal?: AbortSignal): Read<QueueList>;
  listWaiting(signal?: AbortSignal): Read<WaitingList>;
  listTrainingJobs(signal?: AbortSignal): Read<TrainingList>;
  listQuotas(signal?: AbortSignal): Read<QuotaList>;
  listRecoveryTests(signal?: AbortSignal): Read<RecoveryList>;
  getDeployment(namespace: string, name: string, signal?: AbortSignal): Read<DeploymentAnswer>;
  // The three reads of a tenant's own people, in the control API's words and without a name from another tenant.
  listTenantTraining(signal?: AbortSignal): Read<{ truncated: boolean; items: TenantTrainingJob[] }>;
  listTenantQueues(signal?: AbortSignal): Read<{ truncated: boolean; items: TenantQueue[] }>;
  getTenantQuota(signal?: AbortSignal): Read<TenantQuota>;
  getUsagePanel(tenant: string, signal?: AbortSignal): Read<UsagePanel>;
  listTenants(signal?: AbortSignal): Read<Tenant[]>;
  listKeys(tenant: string, signal?: AbortSignal): Read<KeyList>;
  getKeySnapshot(signal?: AbortSignal): Read<KeySnapshot>;
  listUsageSources(signal?: AbortSignal): Read<{ truncated: boolean; sources: UsageSource[] }>;
  listUsageGaps(tenant: string, range: { from: string; to: string }, signal?: AbortSignal): Read<{ truncated: boolean; gaps: UsageGap[] }>;
  listSettlements(tenant: string, range: { from: string; to: string }, signal?: AbortSignal): Read<{ truncated: boolean; settlements: Settlement[] }>;
  listInvoices(tenant: string, signal?: AbortSignal): Read<InvoiceList>;
  getInvoice(tenant: string, range: { from: string; to: string }, signal?: AbortSignal): Read<InvoiceAnswer>;
}
