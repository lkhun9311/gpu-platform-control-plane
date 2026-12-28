import { render, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { describe, expect, it } from "vitest";
import { ApiError } from "../api/client";
import type { Histogram, LatencySnapshot } from "../api/types";
import { markerX } from "../components/HistogramChart";
import { LIVE, fakeApi, never } from "../test-helpers";
import { Metrics, perBucket } from "./Metrics";

const TTFC = "gpuaas_gateway_time_to_first_content_seconds";
const GAP = "gpuaas_gateway_inter_chunk_gap_seconds";
const WAIT = "gpuaas_gateway_admission_wait_seconds";

function hist(metric: string, over: Partial<Histogram>): Histogram {
  return {
    metric,
    sampled: true,
    count: 100,
    buckets: [
      { le: "0.1", cumulative: 40 },
      { le: "0.5", cumulative: 90 },
      { le: "+Inf", cumulative: 100 },
    ],
    quantiles: [
      { q: 0.5, seconds: 0.18 },
      { q: 0.95, seconds: 0.7 },
      { q: 0.99, seconds: 1.25 },
    ],
    ...over,
  };
}

function snap(histograms: Histogram[]): LatencySnapshot {
  return { window: "1h", histograms };
}

describe("perBucket", () => {
  it("turns cumulative counts into per-bucket counts", () => {
    expect(perBucket(hist(TTFC, {})).map((r) => r.count)).toEqual([40, 50, 10]);
  });
});

describe("markerX", () => {
  it("places a quantile inside its bucket in proportion to its bounds", () => {
    const rows = perBucket(hist(TTFC, {}));
    // 0.3s is halfway between 0.1 and 0.5, so it sits halfway through the second band.
    const left = markerX(rows, 0.1, 100);
    const mid = markerX(rows, 0.3, 100);
    expect(mid !== null && left !== null && mid - left).toBeCloseTo(50);
  });
});

describe("Metrics page", () => {
  it("states what it measures without claiming an objective", () => {
    render(<Metrics api={fakeApi({ getLatency: () => never() })} />);
    expect(screen.getByRole("heading", { level: 1 })).toHaveTextContent("Metrics");
    expect(screen.getByText(/p50, p95 and p99 of first content/)).toBeInTheDocument();
    expect(screen.queryByText(/SLO/)).toBeNull();
  });

  it("shows a loading state", () => {
    render(<Metrics api={fakeApi({ getLatency: () => never() })} />);
    expect(screen.getByRole("status", { name: "Querying Prometheus" })).toBeInTheDocument();
  });

  it("shows an error", async () => {
    render(<Metrics api={fakeApi({ getLatency: () => Promise.reject(new ApiError(502, "/prom answered 502")) })} />);
    expect(await screen.findByRole("alert")).toHaveTextContent("/prom answered 502");
  });

  it("separates a metric with no samples from one with no traffic", async () => {
    const data = snap([
      hist(TTFC, { sampled: false, count: 0, buckets: [] }),
      hist(GAP, { count: 0, buckets: [], quantiles: [{ q: 0.5, seconds: null }] }),
      hist(WAIT, {}),
    ]);
    render(<Metrics api={fakeApi({ getLatency: () => Promise.resolve({ data, source: LIVE }) })} />);
    const ttfc = await screen.findByRole("article", { name: /Time to first content/ });
    expect(ttfc).toHaveTextContent("No samples in this window");
    expect(ttfc).toHaveTextContent("or it was not scraped in that time");
    const gap = screen.getByRole("article", { name: /Inter-event gap/ });
    expect(gap).toHaveTextContent("No traffic in this window");
    expect(within(gap).queryByText("p50")).toBeNull();
  });

  it("shows p95 KPI tiles with units and labelled percentile markers", async () => {
    const data = snap([hist(TTFC, {}), hist(GAP, {}), hist(WAIT, {})]);
    render(<Metrics api={fakeApi({ getLatency: () => Promise.resolve({ data, source: LIVE }) })} />);
    const kpis = await screen.findByRole("list", { name: "Key figures" });
    const first = within(kpis).getAllByRole("listitem")[0];
    expect(first).toHaveTextContent(/^p95 time to first content/);
    expect(first?.querySelector(".kpi-value")).toHaveTextContent(/^700\s*ms$/);
    const ttfc = screen.getByRole("article", { name: /Time to first content/ });
    expect(within(ttfc).getByRole("img", { name: /p50 180ms, p95 700ms, p99 1.25s/ })).toBeInTheDocument();
    expect(within(ttfc).getByText("Latency bucket (upper bound)")).toBeInTheDocument();
  });

  it("shows per-bucket counts in the table view", async () => {
    const data = snap([hist(TTFC, {}), hist(GAP, {}), hist(WAIT, {})]);
    render(<Metrics api={fakeApi({ getLatency: () => Promise.resolve({ data, source: LIVE }) })} />);
    const ttfc = await screen.findByRole("article", { name: /Time to first content/ });
    await userEvent.click(within(ttfc).getByRole("button", { name: "Table" }));
    const row = within(ttfc).getByRole("rowheader", { name: "≤ 500ms" }).closest("tr");
    if (!row) throw new Error("no bucket row");
    expect(within(row).getByText("50")).toBeInTheDocument();
    expect(within(row).getByText("50.0%")).toBeInTheDocument();
  });
});
