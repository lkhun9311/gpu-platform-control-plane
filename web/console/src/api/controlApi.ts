import { getJson, type ConsoleApi } from "./client";
import { createSourcesApi, type SourcesConfig } from "./sources";
import type { TenantUsage } from "./types";

// The rows of GET /api/v1/tenants and GET /api/v1/tenants/{tenant}/usage in services/control-api/openapi.json that the console reads.
interface ControlApiTenant {
  id: string;
}
interface ControlApiUsage {
  tenant: string;
  totals: { requests: number; inputTokens: number; outputTokens: number; costUsd: number | null };
}

function toTenantUsage(u: ControlApiUsage): TenantUsage {
  return {
    tenant: u.tenant,
    requests: u.totals.requests,
    inputTokens: u.totals.inputTokens,
    outputTokens: u.totals.outputTokens,
    costUSD: u.totals.costUsd,
    // The control API's totals do not say these, and a zero would claim that nothing is missing.
    engineFinal: null,
    enginePartial: null,
    estimated: null,
    unknown: null,
    unpriced: null,
  };
}

// createControlApi reads usage as the signed-in person, from the control API behind the console's server.
// The other screens show every tenant, so their sources are the operator's and the server gives them to administrators only.
export function createControlApi(cfg: SourcesConfig): ConsoleApi {
  return {
    ...createSourcesApi(cfg),
    async getUsage(from, to, signal) {
      // The list holds every tenant for an administrator and one for anyone else, so the page never names a tenant by itself.
      const tenants = await getJson<ControlApiTenant[]>(cfg.fetch, "/api/v1/tenants", { signal });
      const q = `from=${encodeURIComponent(from.toISOString())}&to=${encodeURIComponent(to.toISOString())}`;
      // One failed read fails the report, because totals over the tenants that did answer would look complete.
      const rows = await Promise.all(
        tenants.map((t) =>
          getJson<ControlApiUsage>(cfg.fetch, `/api/v1/tenants/${encodeURIComponent(t.id)}/usage?${q}`, { signal }),
        ),
      );
      return {
        data: {
          scope: "the control API's copy of the usage ledger",
          notice:
            "Best-effort usage telemetry, not a billing record; the control API does not say how many of these requests lack a token count or a price",
          from: from.toISOString(),
          to: to.toISOString(),
          lostRecords: null,
          tenants: rows.map(toTenantUsage).filter((t) => t.requests > 0),
        },
        source: { kind: "live", via: "control API (/api/v1/tenants/{tenant}/usage)" },
      };
    },
  };
}
