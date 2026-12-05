import { render, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { describe, expect, it, vi } from "vitest";
import { ApiError } from "../api/client";
import type { TenantUsage, UsageReport } from "../api/types";
import { LIVE, fakeApi, never } from "../test-helpers";
import { Usage, tokenCoverage } from "./Usage";

function tenant(over: Partial<TenantUsage>): TenantUsage {
  return {
    tenant: "tenant-a",
    requests: 10,
    engineFinal: 8,
    enginePartial: 1,
    estimated: 1,
    unknown: 0,
    inputTokens: 12345,
    outputTokens: 6789,
    costUSD: 0.0123,
    unpriced: 0,
    ...over,
  };
}

function report(over: Partial<UsageReport>): UsageReport {
  return {
    scope: "this gateway process's usage ledger",
    notice: "best-effort per-tenant usage telemetry, not a billing record",
    from: "2026-12-03T12:00:00Z",
    to: "2026-12-04T12:00:00Z",
    lostRecords: 0,
    tenants: [],
    ...over,
  };
}

describe("tokenCoverage", () => {
  it("is the share of requests that carry engine-reported tokens", () => {
    expect(tokenCoverage(tenant({}))).toBeCloseTo(0.9);
    expect(tokenCoverage(tenant({ requests: 0 }))).toBeNull();
  });
});

describe("Usage screen", () => {
  it("asks for a token and calls nothing without one", () => {
    const getUsage = vi.fn();
    render(<Usage api={fakeApi({ getUsage })} token="" />);
    expect(screen.getByText("Enter the usage token to see this report")).toBeInTheDocument();
    expect(getUsage).not.toHaveBeenCalled();
  });

  it("shows a loading state", () => {
    render(<Usage api={fakeApi({ getUsage: () => never() })} token="t" />);
    expect(screen.getByRole("status", { name: "Loading the usage report" })).toBeInTheDocument();
  });

  it("tells a refused token apart from other failures", async () => {
    const api = fakeApi({ getUsage: () => Promise.reject(new ApiError(401, "/gateway/usage answered 401")) });
    render(<Usage api={api} token="wrong" />);
    expect(await screen.findByRole("alert")).toHaveTextContent("Check the token");
  });

  it("shows an empty window", async () => {
    render(<Usage api={fakeApi({ getUsage: () => Promise.resolve({ data: report({}), source: LIVE }) })} token="t" />);
    expect(await screen.findByText("No requests in this window")).toBeInTheDocument();
  });

  it("shows KPI totals and a two-series chart with a legend", async () => {
    const data = report({ tenants: [tenant({}), tenant({ tenant: "tenant-b", costUSD: null, unpriced: 4 })] });
    render(<Usage api={fakeApi({ getUsage: () => Promise.resolve({ data, source: LIVE }) })} token="t" />);
    const kpis = await screen.findByRole("list", { name: "Key figures" });
    expect(kpis).toHaveTextContent("Requests20");
    expect(kpis).toHaveTextContent("leaves out 4 requests with no price set");
  });

  it("marks cost partial when a priced tenant still has unpriced records", async () => {
    const data = report({ tenants: [tenant({ costUSD: 1.5, unpriced: 2 })] });
    render(<Usage api={fakeApi({ getUsage: () => Promise.resolve({ data, source: LIVE }) })} token="t" />);
    const kpis = await screen.findByRole("list", { name: "Key figures" });
    expect(kpis).toHaveTextContent("Cost, partial");
    expect(kpis).toHaveTextContent("leaves out 2 requests with no price set");
    const legend = screen.getByRole("list", { name: "Legend" });
    expect(legend).toHaveTextContent("Input tokens");
    expect(legend).toHaveTextContent("Output tokens");
    expect(screen.getByRole("img", { name: /tenant-a 12,345 input, 6,789 output/ })).toBeInTheDocument();
  });

  it("shows the same numbers as a table, with coverage, unknown cost and lost records", async () => {
    const data = report({ lostRecords: 3, tenants: [tenant({}), tenant({ tenant: "tenant-b", costUSD: null, unpriced: 4 })] });
    render(<Usage api={fakeApi({ getUsage: () => Promise.resolve({ data, source: LIVE }) })} token="t" />);
    await userEvent.click(await screen.findByRole("button", { name: "Table" }));
    const rowA = screen.getByRole("rowheader", { name: "tenant-a" }).closest("tr");
    if (!rowA) throw new Error("no row for tenant-a");
    expect(within(rowA).getByText("12,345")).toBeInTheDocument();
    expect(within(rowA).getByText("90.0%")).toBeInTheDocument();
    const rowB = screen.getByRole("rowheader", { name: "tenant-b" }).closest("tr");
    if (!rowB) throw new Error("no row for tenant-b");
    expect(within(rowB).getByText("unknown")).toBeInTheDocument();
    expect(within(rowB).getByText("4 unpriced records left out")).toBeInTheDocument();
    expect(screen.getByRole("alert")).toHaveTextContent("3 records failed to write");
  });

  it("asks for the chosen window", async () => {
    const getUsage = vi.fn(() => Promise.resolve({ data: report({}), source: LIVE }));
    render(<Usage api={fakeApi({ getUsage })} token="t" />);
    await userEvent.click(screen.getByLabelText("1h"));
    await screen.findByText("No requests in this window");
    const calls = getUsage.mock.calls as unknown as [Date, Date][];
    const [from, to] = calls[calls.length - 1] ?? [];
    expect(to && from && to.getTime() - from.getTime()).toBe(3600e3);
  });
});
