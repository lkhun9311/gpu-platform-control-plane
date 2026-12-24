import { describe, expect, it, vi } from "vitest";
import { ApiError } from "./client";
import { toDeployment } from "./kubernetes";
import { parseValue, readHistogram } from "./prometheus";
import { createSampleApi } from "./sample";
import { DEFAULT_BASES, createSourcesApi } from "./sources";
import { rolloutState } from "../screens/Deployments";

function json(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } });
}

function vector(samples: { metric?: Record<string, string>; value: string }[]) {
  return { status: "success", data: { resultType: "vector", result: samples.map((s) => ({ metric: s.metric ?? {}, value: [0, s.value] })) } };
}

describe("toDeployment", () => {
  it("leaves the target empty under an External replicas owner", () => {
    const d = toDeployment({ metadata: { name: "x" }, spec: { replicas: 1, replicasOwner: "External" } });
    expect(d.desiredReplicas).toBeNull();
  });
  // The CRD refuses autoscaling together with an External owner, so this is the only shape an autoscaled deployment has.
  // Mutation that turns this red: test only replicasOwner in toDeployment.
  it("leaves the target empty under spec.autoscaling, so a scaled-in deployment does not read as rolling out", () => {
    const d = toDeployment({
      metadata: { name: "x", generation: 4 },
      spec: { replicas: 3, autoscaling: { minReplicas: 1, maxReplicas: 4 } },
      status: { phase: "Ready", observedGeneration: 4, readyReplicas: 1 },
    });
    expect(d.desiredReplicas).toBeNull();
    expect(rolloutState(d)).toBe("ready");
  });
  it("takes the transition time from the Available condition the controller stamps", () => {
    const d = toDeployment({
      metadata: { name: "x" },
      status: { conditions: [{ type: "Available", status: "True", lastTransitionTime: "2026-12-04T09:00:00Z" }] },
    });
    expect(d.lastTransitionTime).toBe("2026-12-04T09:00:00Z");
  });
  it("treats a missing status as never observed", () => {
    const d = toDeployment({ metadata: { name: "x", generation: 1 }, spec: { replicas: 2 } });
    expect(d.observedGeneration).toBe(0);
    expect(d.desiredReplicas).toBe(2);
  });
});

describe("parseValue", () => {
  it("refuses NaN and infinity", () => {
    expect(parseValue("NaN")).toBeNull();
    expect(parseValue("+Inf")).toBeNull();
    expect(parseValue("0.25")).toBe(0.25);
  });
});

describe("readHistogram", () => {
  it("marks a metric with no samples in the window as not sampled", async () => {
    const fetchFn = vi.fn(async () => json(vector([])));
    const h = await readHistogram(fetchFn, "/prom", "m", "1h");
    expect(h.sampled).toBe(false);
    expect(h.quantiles.every((q) => q.seconds === null)).toBe(true);
  });

  it("keeps a series scraped once in the window as sampled with no observations", async () => {
    // increase() answers an empty vector for a single sample, while last_over_time() still finds the series.
    const fetchFn = vi.fn(async (url: string | URL | Request) =>
      decodeURIComponent(String(url)).includes("last_over_time") ? json(vector([{ value: "1" }])) : json(vector([])),
    );
    const h = await readHistogram(fetchFn, "/prom", "m", "1h");
    expect(h.sampled).toBe(true);
    expect(h.count).toBe(0);
  });

  it("orders buckets by bound and reports no quantile for zero observations", async () => {
    const fetchFn = vi.fn(async (url: string | URL | Request) => {
      const q = decodeURIComponent(String(url));
      if (q.includes("_count")) return json(vector([{ value: "0" }]));
      if (q.includes("histogram_quantile")) return json(vector([{ value: "0.3" }]));
      return json(vector([{ metric: { le: "+Inf" }, value: "0" }, { metric: { le: "0.5" }, value: "0" }]));
    });
    const h = await readHistogram(fetchFn, "/prom", "m", "1h");
    expect(h.sampled).toBe(true);
    expect(h.buckets.map((b) => b.le)).toEqual(["0.5", "+Inf"]);
    expect(h.quantiles.every((q) => q.seconds === null)).toBe(true);
  });
});

describe("createSampleApi", () => {
  it("labels every result as not measured", async () => {
    const api = createSampleApi();
    const results = await Promise.all([
      api.listDeployments(),
      api.getUsage(new Date(0), new Date(1)),
      api.getLatency("1h"),
      api.listAuditEvents(10),
    ]);
    for (const r of results) expect(r.source.kind).toBe("mock");
  });

  it("keeps its percentiles consistent with its own buckets", async () => {
    const { data } = await createSampleApi().getLatency("1h");
    for (const h of data.histograms) {
      const last = h.buckets[h.buckets.length - 1];
      expect(last?.cumulative).toBe(h.count);
      const [p50, p95, p99] = h.quantiles.map((q) => q.seconds ?? Number.NaN);
      expect(p50).toBeLessThanOrEqual(p95 ?? Number.NaN);
      expect(p95).toBeLessThanOrEqual(p99 ?? Number.NaN);
    }
  });
});

describe("createSourcesApi", () => {
  it("sends the token to the usage ledger and keeps a 401 as a 401", async () => {
    const fetchFn = vi.fn(async () => new Response("unauthorized", { status: 401 }));
    const api = createSourcesApi({ ...DEFAULT_BASES, fetch: fetchFn, token: () => "secret" });
    const err = await api.getUsage(new Date(0), new Date(3600e3)).catch((e: unknown) => e);
    expect(err).toBeInstanceOf(ApiError);
    expect((err as ApiError).status).toBe(401);
    const init = (fetchFn.mock.calls[0] as unknown as [string, RequestInit])[1];
    expect((init.headers as Record<string, string>).Authorization).toBe("Bearer secret");
  });

  it("never sends the token to the Kubernetes or Prometheus proxies", async () => {
    const fetchFn = vi.fn(async (url: string | URL | Request) =>
      String(url).startsWith("/k8s") ? json({ items: [] }) : json(vector([])),
    );
    const api = createSourcesApi({ ...DEFAULT_BASES, fetch: fetchFn, token: () => "secret" });
    await api.listDeployments();
    await api.getLatency("1h");
    for (const call of fetchFn.mock.calls as unknown as [string, RequestInit][]) {
      expect((call[1].headers as Record<string, string>).Authorization).toBeUndefined();
    }
  });

  it("serves audit events from the mock adapter, labelled as mock", async () => {
    const api = createSourcesApi({ ...DEFAULT_BASES, fetch: vi.fn(), token: () => "" });
    const res = await api.listAuditEvents(2);
    expect(res.source.kind).toBe("mock");
    expect(res.data).toHaveLength(2);
  });
});
