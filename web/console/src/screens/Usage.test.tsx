import { render, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { describe, expect, it, vi } from "vitest";
import { ApiError } from "../api/client";
import type { TenantUsage, UsageReport } from "../api/types";
import { LIVE, fakeApi, never } from "../test-helpers";
import { parseRoute } from "../route";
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
  it("says so when a source does not report coverage or missing prices, and shows no zero for them", async () => {
    const unknown = { engineFinal: null, enginePartial: null, estimated: null, unknown: null, unpriced: null };
    const data = report({ lostRecords: null, tenants: [tenant({}), tenant({ tenant: "tenant-b", ...unknown })] });
    render(<Usage api={fakeApi({ getUsage: () => Promise.resolve({ data, source: LIVE }) })} />);
    const figures = await screen.findByRole("list", { name: "Key figures" });
    expect(figures).toHaveTextContent("not reported by this source");
    expect(figures).toHaveTextContent("requests with no price are left out and not counted");
    await userEvent.click(screen.getByRole("button", { name: "Table" }));
    expect(screen.getByRole("row", { name: /tenant-b/ })).toHaveTextContent("not reported");
  });

  it("shows a loading state", () => {
    render(<Usage api={fakeApi({ getUsage: () => never() })} />);
    expect(screen.getByRole("status", { name: "Loading the usage report" })).toBeInTheDocument();
  });

  it("tells a refusal apart from other failures", async () => {
    const api = fakeApi({ getUsage: () => Promise.reject(new ApiError(401, "/gateway/usage answered 401")) });
    render(<Usage api={api} />);
    expect(await screen.findByRole("alert")).toHaveTextContent("The source refused the request");
  });

  it("shows an empty window", async () => {
    render(<Usage api={fakeApi({ getUsage: () => Promise.resolve({ data: report({}), source: LIVE }) })} />);
    expect(await screen.findByText("No requests in this window")).toBeInTheDocument();
  });

  it("shows KPI totals and a two-series chart with a legend", async () => {
    const data = report({ tenants: [tenant({}), tenant({ tenant: "tenant-b", costUSD: null, unpriced: 4 })] });
    render(<Usage api={fakeApi({ getUsage: () => Promise.resolve({ data, source: LIVE }) })} />);
    const kpis = await screen.findByRole("list", { name: "Key figures" });
    expect(kpis).toHaveTextContent("Requests20");
    expect(kpis).toHaveTextContent("leaves out 4 requests with no price set");
  });

  it("marks cost partial when a priced tenant still has unpriced records", async () => {
    const data = report({ tenants: [tenant({ costUSD: 1.5, unpriced: 2 })] });
    render(<Usage api={fakeApi({ getUsage: () => Promise.resolve({ data, source: LIVE }) })} />);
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
    render(<Usage api={fakeApi({ getUsage: () => Promise.resolve({ data, source: LIVE }) })} />);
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

  it("shows the one request a link asked for, and nothing of it without one", async () => {
    const record = {
      id: "e1", model: "small", status: 200, outcome: "cut_short", inputTokens: 5, outputTokens: 9, cachedInputTokens: null, costUSD: null,
      startedAt: "2026-12-28T00:00:00Z", endedAt: "2026-12-28T00:00:01.5Z", traceId: "t1",
    };
    const getRequestUsage = vi.fn((requestId: string) => Promise.resolve({ data: { requestId, records: [record], truncated: false }, source: LIVE }));
    const api = fakeApi({ getUsage: () => Promise.resolve({ data: report({}), source: LIVE }), getRequestUsage });
    const { rerender } = render(<Usage api={api} />);
    await screen.findByText("No requests in this window");
    expect(getRequestUsage).not.toHaveBeenCalled();
    rerender(<Usage api={api} requestId="console-1" />);
    expect(await screen.findByText("cut short")).toBeInTheDocument();
    expect(getRequestUsage).toHaveBeenCalledWith("console-1", expect.anything());
    expect(screen.getByText("no price")).toBeInTheDocument();
    expect(screen.getByText("1.5s")).toBeInTheDocument();
    expect(screen.queryByText(/more records of this request/)).toBeNull();
  });

  // Mutation that turns it red: take the tenant from the address before the person's own.
  it("shows a tenant's person its own limits, and an administrator those of the tenant the address names", async () => {
    const getUsagePanel = vi.fn(() => never<never>());
    const listTenants = vi.fn(() => Promise.resolve({ data: ["team-a", "team-b"].map((id) => ({ id, displayName: id, createdAt: "2026-12-01T00:00:00Z" })), source: LIVE }));
    const api = fakeApi({ getUsage: () => Promise.resolve({ data: report({}), source: LIVE }), getUsagePanel, listTenants });
    const route = parseRoute("#/usage?tenant=team-b");
    const { unmount } = render(<Usage api={api} own="team-a" route={route} />);
    await screen.findByText("Limits and budget of team-a");
    expect(getUsagePanel.mock.calls.map((c) => (c as unknown[])[0])).toEqual(["team-a"]);
    expect(listTenants).not.toHaveBeenCalled();
    expect(screen.queryByLabelText("Tenant")).toBeNull();
    unmount();
    render(<Usage api={api} route={route} />);
    await screen.findByText("Limits and budget of team-b");
    expect(screen.getByLabelText("Tenant")).toHaveValue("team-b");
  });

  it("says when a request has more records than the answer holds", async () => {
    const record = {
      id: "e1", model: "small", status: 200, outcome: "completed", inputTokens: 5, outputTokens: 9, cachedInputTokens: 0, costUSD: 0.1,
      startedAt: "2026-12-28T00:00:00Z", endedAt: "2026-12-28T00:00:01Z", traceId: null,
    };
    const getRequestUsage = (requestId: string) => Promise.resolve({ data: { requestId, records: [record], truncated: true }, source: LIVE });
    render(<Usage api={fakeApi({ getUsage: () => Promise.resolve({ data: report({}), source: LIVE }), getRequestUsage })} requestId="r1" />);
    expect(await screen.findByText(/more records of this request/)).toBeInTheDocument();
  });

  it("asks for the chosen window", async () => {
    const getUsage = vi.fn(() => Promise.resolve({ data: report({}), source: LIVE }));
    render(<Usage api={fakeApi({ getUsage })} />);
    await userEvent.click(screen.getByLabelText("1h"));
    await screen.findByText("No requests in this window");
    const calls = getUsage.mock.calls as unknown as [Date, Date][];
    const [from, to] = calls[calls.length - 1] ?? [];
    expect(to && from && to.getTime() - from.getTime()).toBe(3600e3);
  });
});
