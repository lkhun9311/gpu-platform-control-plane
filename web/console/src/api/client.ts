import type { ComputeApi } from "./compute-types";
import type {
  AlarmGraph,
  AlarmList,
  AuditEvent,
  ChatRequest,
  Deployment,
  Incident,
  LatencySnapshot,
  LatencyWindow,
  LogAnswer,
  LogFilter,
  Page,
  PlaygroundModels,
  ReplyEnd,
  RequestFilter,
  RequestList,
  RequestUsage,
  Sourced,
  TenantAuditEntry,
  TenantDeployment,
  UsageReport,
} from "./types";

// ConsoleApi has one method per operationId in openapi.yaml.
// Screens depend on this interface only, so swapping the per-source adapters for the Spring management API changes one constructor.
export interface ConsoleApi extends ComputeApi {
  listDeployments(signal?: AbortSignal): Promise<Sourced<Deployment[]>>;
  getUsage(from: Date, to: Date, signal?: AbortSignal): Promise<Sourced<UsageReport>>;
  getLatency(window: LatencyWindow, signal?: AbortSignal): Promise<Sourced<LatencySnapshot>>;
  // Newest first, below the place a page's next names, or from the newest entry when before is undefined.
  listAuditEvents(before: number | undefined, signal?: AbortSignal): Promise<Sourced<Page<AuditEvent>>>;
  // The two reads of a signed-in tenant about itself.
  listTenantDeployments(signal?: AbortSignal): Promise<Sourced<TenantDeployment[]>>;
  listTenantAudit(before: number | undefined, signal?: AbortSignal): Promise<Sourced<Page<TenantAuditEntry>>>;
  listModels(signal?: AbortSignal): Promise<Sourced<PlaygroundModels>>;
  // text gets the seconds since sending beside each piece, by this browser's clock.
  // chat never rejects; aborting the signal ends the reply at the model server too.
  chat(
    request: ChatRequest,
    on: { start: (requestId: string | null) => void; text: (text: string, seconds: number) => void },
    signal: AbortSignal,
  ): Promise<ReplyEnd>;
  getRequestUsage(requestId: string, signal?: AbortSignal): Promise<Sourced<RequestUsage>>;
  // The operations pages' reads, which the server answers to administrators only.
  listAlarms(signal?: AbortSignal): Promise<Sourced<AlarmList>>;
  getAlarmGraph(name: string, range: { from: Date; to: Date }, signal?: AbortSignal): Promise<Sourced<AlarmGraph>>;
  searchLogs(filter: LogFilter, signal?: AbortSignal): Promise<Sourced<LogAnswer>>;
  listRequests(filter: RequestFilter, signal?: AbortSignal): Promise<Sourced<RequestList>>;
  // tenant and entryId narrow a request ID that several requests carry.
  explainRequest(ask: { requestId: string; tenant?: string; entryId?: string }, signal?: AbortSignal): Promise<Sourced<Incident>>;
}

export class ApiError extends Error {
  // 0 when no answer came at all.
  readonly status: number;
  // The server's own word for the cause, when it gave one.
  readonly code: string | undefined;
  // Seconds the server asked to wait.
  readonly retryAfter: number | undefined;

  constructor(status: number, message: string, more: { code?: string; retryAfter?: number } = {}) {
    super(message);
    this.name = "ApiError";
    this.status = status;
    this.code = more.code;
    this.retryAfter = more.retryAfter;
  }
}

// apiErrorOf keeps what a refusal says: its status, the code of the servers' error shape and the time to wait.
export async function apiErrorOf(res: Response, url: string): Promise<ApiError> {
  const body = (await res.text().catch(() => "")).trim();
  let code: string | undefined;
  try {
    // The gateway and the console put the code in an error object, and the control API beside its problem's status.
    const parsed = JSON.parse(body) as { code?: unknown; error?: { code?: unknown } } | null;
    const said = parsed?.error?.code ?? parsed?.code;
    if (typeof said === "string") code = said;
  } catch {
    // Not every source answers in JSON, and its text is kept below either way.
  }
  const after = res.headers.get("Retry-After") ?? "";
  return new ApiError(res.status, `${url} answered ${res.status}${body ? `: ${body.slice(0, 300)}` : ""}`, {
    code,
    retryAfter: /^\d{1,5}$/.test(after) ? Number(after) : undefined,
  });
}

export type Fetch = typeof fetch;

// getJson turns every non-2xx answer into an ApiError that keeps the status.
// The page tells an ended session (401) apart from an unreachable source, and a bare thrown Error would erase that.
export async function getJson<T>(
  fetchFn: Fetch,
  url: string,
  init: { signal?: AbortSignal } = {},
): Promise<T> {
  let res: Response;
  try {
    res = await fetchFn(url, { headers: { Accept: "application/json" }, signal: init.signal });
  } catch (err) {
    if (err instanceof DOMException && err.name === "AbortError") throw err;
    throw new ApiError(0, `could not reach ${url}: ${String(err)}`);
  }
  if (!res.ok) throw await apiErrorOf(res, url);
  return (await res.json()) as T;
}
