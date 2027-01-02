import { vi } from "vitest";
import type { ConsoleApi } from "./api/client";
import type { DataSource } from "./api/types";

export const LIVE: DataSource = { kind: "live", via: "test source" };

// fakeApi rejects every method not overridden, so a screen calling the wrong operation fails loudly.
export function fakeApi(overrides: Partial<ConsoleApi>): ConsoleApi {
  const unexpected = (name: string) => vi.fn(() => Promise.reject(new Error(`unexpected call to ${name}`)));
  return {
    listDeployments: unexpected("listDeployments"),
    getUsage: unexpected("getUsage"),
    getLatency: unexpected("getLatency"),
    listAuditEvents: unexpected("listAuditEvents"),
    listTenantDeployments: unexpected("listTenantDeployments"),
    listTenantAudit: unexpected("listTenantAudit"),
    listModels: unexpected("listModels"),
    chat: unexpected("chat"),
    getRequestUsage: unexpected("getRequestUsage"),
    listAlarms: unexpected("listAlarms"),
    getAlarmGraph: unexpected("getAlarmGraph"),
    searchLogs: unexpected("searchLogs"),
    listRequests: unexpected("listRequests"),
    explainRequest: unexpected("explainRequest"),
    listNodes: unexpected("listNodes"),
    listQueues: unexpected("listQueues"),
    listWaiting: unexpected("listWaiting"),
    listTrainingJobs: unexpected("listTrainingJobs"),
    listQuotas: unexpected("listQuotas"),
    listRecoveryTests: unexpected("listRecoveryTests"),
    getDeployment: unexpected("getDeployment"),
    listTenantTraining: unexpected("listTenantTraining"),
    listTenantQueues: unexpected("listTenantQueues"),
    getTenantQuota: unexpected("getTenantQuota"),
    getUsagePanel: unexpected("getUsagePanel"),
    listTenants:unexpected("listTenants"),
    listKeys: unexpected("listKeys"),
    getKeySnapshot: unexpected("getKeySnapshot"),
    listUsageSources: unexpected("listUsageSources"),
    listUsageGaps: unexpected("listUsageGaps"),
    listSettlements: unexpected("listSettlements"),
    listInvoices: unexpected("listInvoices"),
    getInvoice: unexpected("getInvoice"),
    ...overrides,
  };
}

// never is a promise that stays pending, for asserting the loading state.
export function never<T>(): Promise<T> {
  return new Promise<T>(() => undefined);
}
