import { render, screen, within } from "@testing-library/react";
import { describe, expect, it } from "vitest";
import { ApiError } from "../api/client";
import type { Histogram, SloSnapshot } from "../api/types";
import { LIVE, fakeApi, never } from "../test-helpers";
import { Slo, perBucket } from "./Slo";

const TTFC = "gpuaas_gateway_time_to_first_content_seconds";
const GAP = "gpuaas_gateway_inter_chunk_gap_seconds";
const WAIT = "gpuaas_gateway_admission_wait_seconds";

function hist(metric: string, over: Partial<Histogram>): Histogram {
  return {
    metric,
    exported: true,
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

function snap(histograms: Histogram[]): SloSnapshot {
  return { window: "1h", histograms };
}

describe("perBucket", () => {
  it("turns cumulative counts into per-bucket counts", () => {
    expect(perBucket(hist(TTFC, {})).map((r) => r.count)).toEqual([40, 50, 10]);
  });
});

describe("SLO screen", () => {
  it("shows a loading state", () => {
    render(<Slo api={fakeApi({ getSlo: () => never() })} />);
    expect(screen.getByText("Querying Prometheus…")).toBeInTheDocument();
  });

  it("shows an error", async () => {
    render(<Slo api={fakeApi({ getSlo: () => Promise.reject(new ApiError(502, "/prom answered 502")) })} />);
    expect(await screen.findByRole("alert")).toHaveTextContent("/prom answered 502");
  });

  it("separates a metric that is not exported from one with no observations", async () => {
    const data = snap([
      hist(TTFC, { exported: false, count: 0, buckets: [] }),
      hist(GAP, { count: 0, buckets: [], quantiles: [{ q: 0.5, seconds: null }] }),
      hist(WAIT, {}),
    ]);
    render(<Slo api={fakeApi({ getSlo: () => Promise.resolve({ data, source: LIVE }) })} />);
    const ttfc = await screen.findByRole("article", { name: "Time to first content" });
    expect(ttfc).toHaveTextContent("Prometheus has no series named");
    const gap = screen.getByRole("article", { name: "Inter-event gap" });
    expect(gap).toHaveTextContent("No observations in this window.");
    expect(within(gap).queryByText("p50")).toBeNull();
  });

  it("shows measured quantiles and per-bucket counts", async () => {
    const data = snap([hist(TTFC, {}), hist(GAP, {}), hist(WAIT, {})]);
    render(<Slo api={fakeApi({ getSlo: () => Promise.resolve({ data, source: LIVE }) })} />);
    const ttfc = await screen.findByRole("article", { name: "Time to first content" });
    expect(within(ttfc).getByText("180ms")).toBeInTheDocument();
    expect(within(ttfc).getByText("700ms")).toBeInTheDocument();
    expect(within(ttfc).getByText("1.25s")).toBeInTheDocument();
    const row = within(ttfc).getByRole("rowheader", { name: "0.1–0.5s" }).closest("tr");
    if (!row) throw new Error("no bucket row");
    expect(within(row).getByText("50")).toBeInTheDocument();
    expect(screen.getByLabelText("data source")).toHaveTextContent("Live");
  });
});
