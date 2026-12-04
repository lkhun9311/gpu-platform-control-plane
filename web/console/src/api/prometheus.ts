import { ApiError, getJson, type Fetch } from "./client";
import type { Histogram, LatencySnapshot, LatencyWindow } from "./types";

// The gateway histograms the Latency screen reads, by their full Prometheus names as internal/gateway/metrics.go registers them.
// time_to_first_content and inter_chunk_gap arrived with PR #758, so a Prometheus scraping an older gateway has no samples of them and the screen says so.
export const LATENCY_METRICS = [
  "gpuaas_gateway_time_to_first_content_seconds",
  "gpuaas_gateway_inter_chunk_gap_seconds",
  "gpuaas_gateway_admission_wait_seconds",
] as const;

export const QUANTILES = [0.5, 0.95, 0.99] as const;

interface VectorSample {
  metric: Record<string, string>;
  value: [number, string];
}

interface QueryResponse {
  status: "success" | "error";
  data?: { resultType: string; result: VectorSample[] };
  error?: string;
}

async function instant(fetchFn: Fetch, base: string, query: string, signal?: AbortSignal): Promise<VectorSample[]> {
  const url = `${base}/api/v1/query?query=${encodeURIComponent(query)}`;
  const res = await getJson<QueryResponse>(fetchFn, url, { signal });
  if (res.status !== "success" || !res.data) {
    throw new ApiError(200, `Prometheus refused ${query}: ${res.error ?? "no data"}`);
  }
  return res.data.result;
}

// parseValue reads a sample value and returns null for NaN or infinity.
// histogram_quantile answers NaN for a window with no observations, and rendering that as a number would invent a latency.
export function parseValue(raw: string | undefined): number | null {
  if (raw === undefined) return null;
  const v = Number(raw);
  return Number.isFinite(v) ? v : null;
}

function leOrder(le: string): number {
  return le === "+Inf" ? Number.POSITIVE_INFINITY : Number(le);
}

export async function readHistogram(
  fetchFn: Fetch,
  base: string,
  metric: string,
  window: LatencyWindow,
  signal?: AbortSignal,
): Promise<Histogram> {
  const buckets = `sum by (le) (increase(${metric}_bucket[${window}]))`;
  const [existsRes, countRes, bucketRes, ...quantileRes] = await Promise.all([
    // Existence is asked separately because increase() needs two samples, so a series scraped once in the window would read as absent.
    instant(fetchFn, base, `count(last_over_time(${metric}_count[${window}]))`, signal),
    instant(fetchFn, base, `sum(increase(${metric}_count[${window}]))`, signal),
    instant(fetchFn, base, buckets, signal),
    ...QUANTILES.map((q) => instant(fetchFn, base, `histogram_quantile(${q}, ${buckets})`, signal)),
  ]);
  const count = parseValue(countRes?.[0]?.value[1]) ?? 0;
  return {
    metric,
    // count() over no samples returns an empty vector rather than 0, which is how a window without the metric is told apart.
    sampled: (existsRes?.length ?? 0) > 0,
    count,
    buckets: (bucketRes ?? [])
      .map((s) => ({ le: s.metric.le ?? "", cumulative: parseValue(s.value[1]) ?? 0 }))
      .sort((a, b) => leOrder(a.le) - leOrder(b.le)),
    // With no observations there is no latency to report, whatever the quantile query returned.
    quantiles: QUANTILES.map((q, i) => ({
      q,
      seconds: count > 0 ? parseValue(quantileRes[i]?.[0]?.value[1]) : null,
    })),
  };
}

export async function readLatency(fetchFn: Fetch, base: string, window: LatencyWindow, signal?: AbortSignal): Promise<LatencySnapshot> {
  const histograms = await Promise.all(LATENCY_METRICS.map((m) => readHistogram(fetchFn, base, m, window, signal)));
  return { window, histograms };
}
