import { getJson, type Fetch } from "./client";
import type { ComputeApi } from "./compute-types";
import type { DataSource, Sourced } from "./types";

const OPS = "/api/v1/ops";
const CLUSTER = "the cluster";

// createComputeApi reads the cluster and the records through the console's server, which decides what an account may see.
export function createComputeApi(fetchFn: Fetch, ownPath: (path: string) => string): ComputeApi {
  const read = async <T>(url: string, via: string, signal?: AbortSignal): Promise<Sourced<T>> => {
    const source: DataSource = { kind: "live", via };
    return { data: await getJson<T>(fetchFn, url, { signal }), source };
  };
  const of = (tenant: string, what: string) => `/api/v1/tenants/${encodeURIComponent(tenant)}/${what}`;
  const within = ({ from, to }: { from: string; to: string }) => `?from=${encodeURIComponent(from)}&to=${encodeURIComponent(to)}`;
  return {
    listNodes: (signal) => read(`${OPS}/nodes`, CLUSTER, signal),
    listQueues: (signal) => read(`${OPS}/queues`, "Kueue in the cluster", signal),
    listWaiting: (signal) => read(`${OPS}/waiting-workloads`, "Kueue in the cluster", signal),
    listTrainingJobs: (signal) => read(`${OPS}/training-jobs`, CLUSTER, signal),
    listQuotas: (signal) => read(`${OPS}/quotas`, CLUSTER, signal),
    listRecoveryTests: (signal) => read(`${OPS}/recovery-tests`, CLUSTER, signal),
    getDeployment: (namespace, name, signal) => read(`${OPS}/deployments/${encodeURIComponent(namespace)}/${encodeURIComponent(name)}`, CLUSTER, signal),
    listTenantTraining: async (signal) => read(ownPath("training-jobs"), "the control API", signal),
    listTenantQueues: async (signal) => read(ownPath("queues"), "the control API", signal),
    getTenantQuota: async (signal) => read(ownPath("quota"), "the control API", signal),
    getUsagePanel: (tenant, signal) => read(of(tenant, "usage/panel"), "the control API, billing and Prometheus", signal),
    listTenants: (signal) => read("/api/v1/tenants", "the control API", signal),
    listKeys: (tenant, signal) => read(of(tenant, "keys"), "the control API", signal),
    getKeySnapshot: (signal) => read("/api/v1/key-snapshot", "the control API", signal),
    listUsageSources: (signal) => read("/api/v1/usage/sources", "the control API", signal),
    listUsageGaps: (tenant, range, signal) => read(of(tenant, "usage/gaps") + within(range), "the control API", signal),
    listSettlements: (tenant, range, signal) => read(of(tenant, "usage/settlements") + within(range), "the control API", signal),
    listInvoices: (tenant, signal) => read(of(tenant, "invoices"), "billing", signal),
    getInvoice: (tenant, range, signal) => read(of(tenant, "invoices/window") + within(range), "billing", signal),
  };
}
