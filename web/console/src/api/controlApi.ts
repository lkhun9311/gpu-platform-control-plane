import { streamChat } from "./chat";
import { ApiError, getJson, type ConsoleApi } from "./client";
import { createSourcesApi, type SourcesConfig } from "./sources";
import type { PlaygroundModels, RequestUsage, TenantUsage } from "./types";

// The rows of GET /api/v1/tenants and GET /api/v1/tenants/{tenant}/usage in services/control-api/openapi.json that the console reads.
interface ControlApiTenant {
  id: string;
}
interface ControlApiUsage {
  tenant: string;
  totals: { requests: number; inputTokens: number; outputTokens: number; costUsd: number | null };
}

interface ControlApiRequestUsage {
  requestId: string;
  entries: {
    entryId: string;
    model: string;
    status: number;
    outcome: string;
    accuracy: string;
    inputTokens: number;
    outputTokens: number;
    costUsd: number | null;
    startedAt: string;
    endedAt: string;
    traceId: string | null;
  }[];
}

function toRequestUsage(u: ControlApiRequestUsage): RequestUsage {
  return {
    requestId: u.requestId,
    records: u.entries.map((e) => {
      // The ledger stores 0 beside any other accuracy, and shown as a count that would claim an empty answer.
      const counted = e.accuracy === "engine_final" || e.accuracy === "engine_partial";
      return {
        id: e.entryId,
        model: e.model,
        status: e.status,
        outcome: e.outcome,
        inputTokens: counted ? e.inputTokens : null,
        outputTokens: counted ? e.outputTokens : null,
        costUSD: e.costUsd,
        startedAt: e.startedAt,
        endedAt: e.endedAt,
        traceId: e.traceId || null,
      };
    }),
  };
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
// tenant is the one the session belongs to, and undefined for an administrator, who has no playground.
export function createControlApi(cfg: SourcesConfig, tenant?: string): ConsoleApi {
  return {
    ...createSourcesApi(cfg),
    async listModels(signal) {
      const models = await getJson<PlaygroundModels>(cfg.fetch, "/api/v1/playground/models", { signal });
      return { data: models, source: { kind: "live", via: "gateway, as your tenant (/v1/models)" } };
    },
    chat: (request, on, signal) => streamChat(cfg.fetch, "/api/v1/playground/chat", request, on, signal),
    async getRequestUsage(requestId, signal) {
      if (!tenant) throw new ApiError(403, "one request's record is read as the tenant it belongs to");
      const url = `/api/v1/tenants/${encodeURIComponent(tenant)}/usage/requests?requestId=${encodeURIComponent(requestId)}`;
      const data = toRequestUsage(await getJson<ControlApiRequestUsage>(cfg.fetch, url, { signal }));
      return { data, source: { kind: "live", via: "control API (/api/v1/tenants/{tenant}/usage/requests)" } };
    },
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
