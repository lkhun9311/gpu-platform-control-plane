import { getJson, type ConsoleApi, type Fetch } from "./client";
import { listInferenceDeployments } from "./kubernetes";
import { MOCK_AUDIT_SOURCE, mockAuditEvents } from "./mock";
import { readLatency } from "./prometheus";
import type { UsageReport } from "./types";

export interface SourcesConfig {
  fetch: Fetch;
  // Same-origin prefixes that vite.config.ts (or a production reverse proxy) forwards upstream.
  k8sBase: string;
  promBase: string;
  gatewayBase: string;
  // Read on every call, so a token typed after startup is used without rebuilding the client.
  token: () => string;
}

export const DEFAULT_BASES = { k8sBase: "/k8s", promBase: "/prom", gatewayBase: "/gateway" } as const;

// createSourcesApi serves the console contract from the sources that exist before the management API does.
export function createSourcesApi(cfg: SourcesConfig): ConsoleApi {
  return {
    async listDeployments(signal) {
      const data = await listInferenceDeployments(cfg.fetch, cfg.k8sBase, signal);
      return { data, source: { kind: "live", via: `Kubernetes API (${cfg.k8sBase} -> kubectl proxy)` } };
    },
    async getUsage(from, to, signal) {
      const q = `from=${encodeURIComponent(from.toISOString())}&to=${encodeURIComponent(to.toISOString())}`;
      const data = await getJson<UsageReport>(cfg.fetch, `${cfg.gatewayBase}/usage?${q}`, {
        token: cfg.token(),
        signal,
      });
      return { data, source: { kind: "live", via: `gateway usage ledger (${cfg.gatewayBase}/usage)` } };
    },
    async getLatency(window, signal) {
      const data = await readLatency(cfg.fetch, cfg.promBase, window, signal);
      return { data, source: { kind: "live", via: `Prometheus HTTP API (${cfg.promBase}/api/v1/query)` } };
    },
    async listAuditEvents(limit) {
      return { data: mockAuditEvents(limit), source: MOCK_AUDIT_SOURCE };
    },
  };
}
