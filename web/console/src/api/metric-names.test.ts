// @vitest-environment node
import { readFileSync } from "node:fs";
import { join } from "node:path";
import { describe, expect, it } from "vitest";
import { LATENCY_METRICS } from "./prometheus";

// The console queries Prometheus by name, so a renamed gateway histogram would turn every panel into "No samples" without failing anything.
// Reading the gateway's own registration keeps the two in step at test time.
// Vitest runs from web/console, so the repository root is two levels up.
const METRICS_GO = join(process.cwd(), "..", "..", "internal", "gateway", "metrics.go");

describe("latency metric names", () => {
  it("match histograms the gateway registers", () => {
    const src = readFileSync(METRICS_GO, "utf8");
    const prefix = /const metricPrefix = "([^"]+)"/.exec(src)?.[1];
    expect(prefix).toBe("gpuaas_gateway_");
    for (const metric of LATENCY_METRICS) {
      expect(src).toContain(`Name:    metricPrefix + "${metric.slice(prefix?.length ?? 0)}"`);
    }
  });
});
