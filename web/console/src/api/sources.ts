import { ApiError, getJson, type ConsoleApi, type Fetch } from "./client";
import { listInferenceDeployments } from "./kubernetes";
import { MOCK_AUDIT, MOCK_AUDIT_SOURCE } from "./mock";
import { readLatency } from "./prometheus";
import type { UsageReport } from "./types";

export interface SourcesConfig {
  fetch: Fetch;
  // Same-origin prefixes that vite.config.ts (or a production reverse proxy) forwards upstream.
  k8sBase: string;
  promBase: string;
  gatewayBase: string;
}

export const DEFAULT_BASES = { k8sBase: "/k8s", promBase: "/prom", gatewayBase: "/gateway" } as const;

const needsSession = () => new ApiError(403, "this needs a signed-in session of a tenant");

// createSourcesApi serves the console contract from the operator's own sources, whose credentials the proxy holds and this page never sees.
export function createSourcesApi(cfg: SourcesConfig): ConsoleApi {
  return {
    async listDeployments(signal) {
      const data = await listInferenceDeployments(cfg.fetch, cfg.k8sBase, signal);
      return { data, source: { kind: "live", via: `Kubernetes API (${cfg.k8sBase})` } };
    },
    async getUsage(from, to, signal) {
      const q = `from=${encodeURIComponent(from.toISOString())}&to=${encodeURIComponent(to.toISOString())}`;
      const data = await getJson<UsageReport>(cfg.fetch, `${cfg.gatewayBase}/usage?${q}`, { signal });
      return { data, source: { kind: "live", via: `gateway usage ledger (${cfg.gatewayBase}/usage)` } };
    },
    async getLatency(window, signal) {
      const data = await readLatency(cfg.fetch, cfg.promBase, window, signal);
      return { data, source: { kind: "live", via: `Prometheus HTTP API (${cfg.promBase}/api/v1/query)` } };
    },
    async listAuditEvents() {
      return { data: MOCK_AUDIT, source: MOCK_AUDIT_SOURCE };
    },
    // These are about one tenant, and only a signed-in session has one.
    listTenantDeployments: () => Promise.reject(needsSession()),
    listTenantAudit: () => Promise.reject(needsSession()),
    listModels: () => Promise.reject(needsSession()),
    chat: () => Promise.resolve({ kind: "failed", error: needsSession() }),
    getRequestUsage: () => Promise.reject(needsSession()),
    // The console's server answers these, and the dev server has none behind it.
    listAlarms: () => Promise.reject(needsSession()),
    getAlarmGraph: () => Promise.reject(needsSession()),
    searchLogs: () => Promise.reject(needsSession()),
    listRequests: () => Promise.reject(needsSession()),
    explainRequest: () => Promise.reject(needsSession()),
    listNodes: () => Promise.reject(needsSession()),
    listQueues: () => Promise.reject(needsSession()),
    listWaiting: () => Promise.reject(needsSession()),
    listTrainingJobs: () => Promise.reject(needsSession()),
    listQuotas: () => Promise.reject(needsSession()),
    listRecoveryTests: () => Promise.reject(needsSession()),
    getDeployment: () => Promise.reject(needsSession()),
    listTenantTraining: () => Promise.reject(needsSession()),
    listTenantQueues: () => Promise.reject(needsSession()),
    getTenantQuota: () => Promise.reject(needsSession()),
    getUsagePanel: () => Promise.reject(needsSession()),
    listTenants: () => Promise.reject(needsSession()),
    listKeys: () => Promise.reject(needsSession()),
    getKeySnapshot: () => Promise.reject(needsSession()),
    listUsageSources: () => Promise.reject(needsSession()),
    listUsageGaps: () => Promise.reject(needsSession()),
    listSettlements: () => Promise.reject(needsSession()),
    listInvoices: () => Promise.reject(needsSession()),
    getInvoice: () => Promise.reject(needsSession()),
  };
}
