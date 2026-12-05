import type { AuditEvent, Deployment, Sourced, LatencySnapshot, LatencyWindow, UsageReport } from "./types";

// ConsoleApi has one method per operationId in openapi.yaml.
// Screens depend on this interface only, so swapping the per-source adapters for the Spring management API changes one constructor.
export interface ConsoleApi {
  listDeployments(signal?: AbortSignal): Promise<Sourced<Deployment[]>>;
  getUsage(from: Date, to: Date, signal?: AbortSignal): Promise<Sourced<UsageReport>>;
  getLatency(window: LatencyWindow, signal?: AbortSignal): Promise<Sourced<LatencySnapshot>>;
  listAuditEvents(limit: number, signal?: AbortSignal): Promise<Sourced<AuditEvent[]>>;
}

export class ApiError extends Error {
  readonly status: number;

  constructor(status: number, message: string) {
    super(message);
    this.name = "ApiError";
    this.status = status;
  }
}

export type Fetch = typeof fetch;

// getJson turns every non-2xx answer into an ApiError that keeps the status.
// Screens tell a refused token (401) apart from an unreachable source, and a bare thrown Error would erase that.
export async function getJson<T>(
  fetchFn: Fetch,
  url: string,
  init: { token?: string; signal?: AbortSignal } = {},
): Promise<T> {
  const headers: Record<string, string> = { Accept: "application/json" };
  if (init.token) headers.Authorization = `Bearer ${init.token}`;
  let res: Response;
  try {
    res = await fetchFn(url, { headers, signal: init.signal });
  } catch (err) {
    if (err instanceof DOMException && err.name === "AbortError") throw err;
    throw new ApiError(0, `could not reach ${url}: ${String(err)}`);
  }
  if (!res.ok) {
    const body = (await res.text().catch(() => "")).trim();
    throw new ApiError(res.status, `${url} answered ${res.status}${body ? `: ${body.slice(0, 300)}` : ""}`);
  }
  return (await res.json()) as T;
}
