import { ApiError, getJson, type ConsoleApi, type Fetch } from "./client";
import { forThePage } from "../report-words";
import type { AlarmGraph, AlarmList, DataSource, Incident, LogAnswer, RequestList } from "./types";

const BASE = "/api/v1/ops";

type Ops = Pick<ConsoleApi, "listAlarms" | "getAlarmGraph" | "searchLogs" | "listRequests" | "explainRequest">;

// query leaves out what was not asked, because an empty filter could be read as a filter for the empty value.
function query(settings: Record<string, string | number | Date | undefined>): string {
  const q = new URLSearchParams();
  for (const [k, v] of Object.entries(settings)) {
    if (v === undefined || v === "") continue;
    q.set(k, v instanceof Date ? v.toISOString() : String(v));
  }
  const s = q.toString();
  return s ? `?${s}` : "";
}

const from = (via: string): DataSource => ({ kind: "live", via });

// createOpsApi reads alarms, logs and requests through the console's server.
// The page sends names and times only; every query to Prometheus and the log store is the server's own.
export function createOpsApi(fetchFn: Fetch): Ops {
  return {
    async listAlarms(signal) {
      return { data: await getJson<AlarmList>(fetchFn, `${BASE}/alarms`, { signal }), source: from("Prometheus alerting rules") };
    },
    async getAlarmGraph(name, range, signal) {
      const url = `${BASE}/alarms/${encodeURIComponent(name)}/graph${query({ from: range.from, to: range.to })}`;
      return { data: await getJson<AlarmGraph>(fetchFn, url, { signal }), source: from("Prometheus") };
    },
    async searchLogs(filter, signal) {
      return { data: await getJson<LogAnswer>(fetchFn, `${BASE}/logs${query({ ...filter })}`, { signal }), source: from("the log store") };
    },
    async listRequests(filter, signal) {
      return { data: await getJson<RequestList>(fetchFn, `${BASE}/requests${query({ ...filter })}`, { signal }), source: from("the gateway's request log") };
    },
    async explainRequest({ requestId, tenant, entryId }, signal) {
      // A browser takes these two out of an address, so another route would be asked and its answer shown as this request's.
      if (/^\.{1,2}$/.test(requestId)) throw new ApiError(422, "a request ID of only dots cannot be asked for", { code: "request_id_not_kept" });
      const url = `${BASE}/requests/${encodeURIComponent(requestId)}${query({ tenant, entryId })}`;
      return { data: forThePage(await getJson<Incident>(fetchFn, url, { signal })), source: from("the sources marked as answering above") };
    },
  };
}
