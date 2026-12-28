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
    ...overrides,
  };
}

// never is a promise that stays pending, for asserting the loading state.
export function never<T>(): Promise<T> {
  return new Promise<T>(() => undefined);
}
