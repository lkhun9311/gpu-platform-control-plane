import { cleanup, render, screen, within } from "@testing-library/react";
import { describe, expect, it, vi } from "vitest";
import { createComputeApi } from "../api/compute";
import type { UsagePanel as Panel } from "../api/compute-types";
import type { RequestRecord } from "../api/types";
import { LIVE, fakeApi } from "../test-helpers";
import { fmtShare, levelOf } from "../usage-panel";
import { UsageBrief, UsagePanel } from "./UsagePanel";

const OK = { state: "answered" };
const DOWN = (name: string) => ({ source: { state: "missing", detail: `${name}: it could not be reached` }, value: null });

const LIMITS = { state: "ACTIVE", gpuLimit: 8, gpusUsed: 5, requestsPerMinute: 30, burst: 10, maxOutputTokens: 4096, maxOpenRequests: 4, message: null, notReported: [] };
const CHARGED = { chargedUsd: "401.20", invoices: 24, notCounted: 1, through: "2026-12-25T00:00:00Z" };
const TOKENS = { requests: 5, inputTokens: 1160, outputTokens: 90, cache: { reportingRows: 2, silentRows: 3, inputTokens: 160, cachedTokens: 64 } };
const PANEL: Panel = {
  tenant: "team-a",
  from: "2026-12-01T00:00:00Z",
  to: "2027-01-01T00:00:00Z",
  limits: { source: OK, value: LIMITS },
  requestRate: { source: OK, value: { perMinute: 12.5, windowSeconds: 120, countedApart: false } },
  budget: { source: OK, value: { monthlyUsd: "500.50" } },
  charged: { source: OK, value: CHARGED },
  tokens: { source: OK, value: TOKENS },
};
const limits = (over: { [K in keyof typeof LIMITS]?: (typeof LIMITS)[K] | null }): Pick<Panel, "limits"> => ({ limits: { source: OK, value: { ...LIMITS, ...over, state: LIMITS.state, notReported: [] } } });
const money = (chargedUsd: string | null, monthlyUsd: string | null): Pick<Panel, "budget" | "charged"> => ({
  budget: { source: OK, value: { monthlyUsd } },
  charged: { source: OK, value: { ...CHARGED, chargedUsd } },
});

const apiOf = (over: Partial<Panel> = {}) => fakeApi({ getUsagePanel: vi.fn(() => Promise.resolve({ data: { ...PANEL, ...over }, source: LIVE })) });

async function show(over: Partial<Panel> = {}) {
  const api = apiOf(over);
  render(<UsagePanel api={api} tenant="team-a" />);
  await screen.findByRole("list", { name: "Budget" });
  return (name: string) => within(screen.getByRole("heading", { level: 3, name }).closest("li") as HTMLElement);
}

const fact = (label: string) => screen.getByText(label).parentElement as HTMLElement;

describe("UsagePanel", () => {
  it("asks the console's server for the named tenant", async () => {
    const fetchFn = vi.fn((url: RequestInfo | URL) => Promise.resolve(new Response(JSON.stringify({ ...PANEL, tenant: String(url) }))));
    const { data } = await createComputeApi(fetchFn, (p) => p).getUsagePanel("team a");
    expect(data.tenant).toBe("/api/v1/tenants/team%20a/usage/panel");
  });

  it("shows each limit's use, share and when there is room again", async () => {
    const row = await show();
    expect(row("GPUs").getByText("5 of 8, 62.5%")).toBeInTheDocument();
    expect(row("GPUs").getByRole("meter")).toHaveAttribute("aria-valuetext", "5 of 8, 62.5%. Within the limit");
    expect(row("Requests a minute").getByText("12.5 on average over 2 minutes, refills at 30, 41.6%")).toBeInTheDocument();
    expect(row("Requests a minute").getByText("Refills by one request every 2 seconds, up to 10 at once.")).toBeInTheDocument();
    expect(row("Open requests").getByText("4 at once in the policy")).toBeInTheDocument();
    expect(row("Open requests").getByText(/^The gateway can hold a lower cap of its own, which is not reported here\./)).toBeInTheDocument();
    expect(row("Output tokens").getByText("4,096 for each request")).toBeInTheDocument();
    expect(row("Budget of this month").getByText(/^Starts anew on Jan 1, 00:00 UTC/)).toBeInTheDocument();
  });

  // Mutations that turn it red: draw a bar at 0 without a limit; read a null limit as 0.
  it("says that no limit is set and draws no bar for it", async () => {
    const row = await show({ ...limits({ gpuLimit: null, requestsPerMinute: null, burst: null, maxOutputTokens: null, maxOpenRequests: null }), ...money("401.20", null) });
    for (const name of ["GPUs", "Requests a minute", "Output tokens"]) expect(row(name).getByText("No limit set")).toBeInTheDocument();
    // The gateway's own flag can cap a tenant whose policy names no cap, so this row speaks for the policy alone.
    expect(row("Open requests").getByText("No limit in the policy")).toBeInTheDocument();
    expect(row("Open requests").getByText(/^The gateway can hold a cap of its own, which is not reported here\./)).toBeInTheDocument();
    expect(row("Budget of this month").getByText("$401.20 charged. No limit set")).toBeInTheDocument();
    expect(screen.queryByRole("meter")).toBeNull();
  });

  // Mutation that turns it red: read a limit that the control API does not know of as no limit.
  it("does not say that there is no limit where the control API knows of none", async () => {
    const value = { ...LIMITS, maxOutputTokens: null, maxOpenRequests: null };
    const row = await show({ limits: { source: OK, value: { ...value, notReported: ["maxOutputTokens", "maxOpenRequests"] } } });
    for (const name of ["Open requests", "Output tokens"]) {
      expect(row(name).getByText("Limit not reported")).toBeInTheDocument();
      expect(row(name).getByText(/^The control API is from before this limit/)).toBeInTheDocument();
    }
    cleanup();
    const one = await show({ limits: { source: OK, value: { ...value, notReported: ["maxOutputTokens"] } } });
    expect(one("Open requests").getByText("No limit in the policy")).toBeInTheDocument();
    expect(one("Output tokens").getByText("Limit not reported")).toBeInTheDocument();
  });

  // Mutation that turns it red: show what was not reported as 0.
  it("says not reported for a use that no source gave", async () => {
    const row = await show({ ...limits({ gpusUsed: null }), requestRate: { source: OK, value: { perMinute: null, windowSeconds: 120, countedApart: false } }, ...money(null, "500.50") });
    expect(row("GPUs").getByText("limit 8, use not reported")).toBeInTheDocument();
    expect(row("Requests a minute").getByText("limit 30, use not reported")).toBeInTheDocument();
    expect(row("Budget of this month").getByText("no final amount yet, 1 invoice not counted, budget $500.50")).toBeInTheDocument();
    expect(screen.queryByRole("meter")).toBeNull();
  });

  it("says that nothing is charged only when no invoice was left out", async () => {
    const row = await show({ charged: { source: OK, value: { chargedUsd: null, invoices: 0, notCounted: 0, through: null } } });
    expect(row("Budget of this month").getByText("nothing charged yet, budget $500.50")).toBeInTheDocument();
  });

  // Mutation that turns it red: hold the sum of replicas that count apart to the limit of one.
  it("gives no state to a rate that the gateway replicas did not count together", async () => {
    const apart = { ...limits({ requestsPerMinute: 60 }), requestRate: { source: OK, value: { perMinute: 80, windowSeconds: 120, countedApart: true } } };
    const row = await show(apart);
    expect(row("Requests a minute").getByText("80 on average over 2 minutes by all gateway replicas, limit 60 in each")).toBeInTheDocument();
    expect(row("Requests a minute").getByText(/^Each gateway replica counts for itself now/)).toBeInTheDocument();
    expect(row("Requests a minute").queryByRole("meter")).toBeNull();
    expect(row("Requests a minute").queryByText(/the limit$/)).toBeNull();
  });

  // A full bucket of 60 and two minutes of refill at 60 let 180 requests through, which is 90 a minute with none refused.
  // Mutations that turn it red: give the rate the words or the colour of a limit, in the panel or beside the chat.
  it.each([
    [90, "150%", "Faster than the refill"],
    [60, "100%", "As fast as the refill"],
    [54, "90%", "Slower than the refill"],
  ])("does not warn of %s requests a minute where the bucket refills at 60", async (perMinute, share, words) => {
    const over = { ...limits({ requestsPerMinute: 60, burst: 60 }), requestRate: { source: OK, value: { perMinute, windowSeconds: 120, countedApart: false } } };
    const text = `${perMinute} on average over 2 minutes, refills at 60, ${share}`;
    const check = (row: ReturnType<typeof within>) => {
      expect(row.getByText(words)).toHaveClass("status-neutral");
      expect(row.getByRole("meter")).toHaveClass("meter-calm");
      expect(row.getByRole("meter")).toHaveAttribute("aria-valuetext", `${text}. ${words}`);
    };
    check((await show(over))("Requests a minute"));
    cleanup();
    render(<UsageBrief api={apiOf(over)} tenant="team-a" replies={[]} />);
    check(within((await screen.findByRole("heading", { level: 3, name: "Requests a minute" })).closest("li") as HTMLElement));
  });

  // Mutations that turn it red: move WARN_AT; give the error state only above the limit; round the share.
  it.each([
    ["399.99", "500.00", "$399.99 of $500.00, 79.9%", "Invoices within the budget", "ok"],
    ["400.00", "500.00", "$400.00 of $500.00, 80%", "Invoices near the budget", "warn"],
    ["499.99", "500.00", "$499.99 of $500.00, 99.9%", "Invoices near the budget", "warn"],
    ["500.00", "500.00", "$500.00 of $500.00, 100%", "Invoices at the budget", "bad"],
    ["1234.50", "500.00", "$1,234.50 of $500.00, 246.9%", "Invoices over the budget", "bad"],
    // A double puts the first of these below 80% and rounds the other two to the limit.
    ["80.16", "100.20", "$80.16 of $100.20, 80%", "Invoices near the budget", "warn"],
    ["999999999.99", "1000000000.00", "$999,999,999.99 of $1,000,000,000.00, 99.9%", "Invoices near the budget", "warn"],
    ["1000000000.01", "1000000000.00", "$1,000,000,000.01 of $1,000,000,000.00, 100%", "Invoices over the budget", "bad"],
  ])("with %s charged of %s says so in words beside the colour", async (charged, budget, text, state, tone) => {
    const row = await show(money(charged, budget));
    expect(row("Budget of this month").getByText(text)).toBeInTheDocument();
    expect(row("Budget of this month").getByText(state)).toHaveClass(`status-${tone}`);
    expect(row("Budget of this month").getByRole("meter")).toHaveAttribute("aria-valuetext", `${text}. ${state}`);
  });

  it("names how the amount was made and what is not in it", async () => {
    await show();
    expect(screen.getByText("The amount is the sum of 24 final invoices. Use after Dec 25, 00:00 UTC is not in it. 1 invoice is not in the amount, because it is not final or reaches into another month.")).toBeInTheDocument();
  });

  // Mutations that turn it red: leave the line out beside the chat, or when no invoice was left out; show it without an amount.
  const SUM = "The amount is the sum of 24 final invoices. Use after Dec 25, 00:00 UTC is not in it.";
  it.each([
    [1, "401.20", `${SUM} 1 invoice is not in the amount, because it is not final or reaches into another month.`],
    [2, "401.20", `${SUM} 2 invoices are not in the amount, because they are not final or reach into another month.`],
    [0, "401.20", SUM],
    [2, null, null],
  ])("says beside the chat what the amount is of (%i left out, charged %s)", async (notCounted, chargedUsd, text) => {
    render(<UsageBrief api={apiOf({ charged: { source: OK, value: { ...CHARGED, chargedUsd, notCounted } } })} tenant="team-a" replies={[]} />);
    await screen.findByRole("heading", { level: 3, name: "Budget of this month" });
    expect(screen.queryByText(/The amount is the sum|not in the amount/)?.textContent ?? null).toBe(text);
  });

  // Billing leaves out a final invoice that crosses the month's end, so "none is final" would be false of it.
  it("does not call an invoice that was left out unfinished", async () => {
    await show({ charged: { source: OK, value: { chargedUsd: null, invoices: 0, notCounted: 2, through: null } } });
    expect(screen.getByText("no final amount yet, 2 invoices not counted, budget $500.50")).toBeInTheDocument();
    expect(screen.getByText("No final invoice lies wholly in this month yet. 2 invoices are not in the amount, because they are not final or reach into another month.")).toBeInTheDocument();
  });

  // Mutations that turn it red: divide by all input tokens; leave the silent rows out of the text.
  it("takes the cache hit rate over the rows that carry the count and says how many do not", async () => {
    await show();
    expect(fact("Input tokens")).toHaveTextContent("1,160in 5 usage records");
    expect(fact("Cache hit rate")).toHaveTextContent("40%3 of 5 records do not carry the count and are left out");
  });

  it("gives no hit rate when no row carries the count, and 0% when every one missed", async () => {
    const tokens = (cache: NonNullable<Panel["tokens"]["value"]>["cache"]): Pick<Panel, "tokens"> => ({ tokens: { source: OK, value: { ...TOKENS, cache } } });
    const { unmount } = render(<UsagePanel api={apiOf(tokens({ reportingRows: 0, silentRows: 5, inputTokens: null, cachedTokens: null }))} tenant="team-a" />);
    expect((await screen.findByText("Cache hit rate")).parentElement).toHaveTextContent("not reported5 of 5 records");
    unmount();
    await show(tokens({ reportingRows: 5, silentRows: 0, inputTokens: 1160, cachedTokens: 0 }));
    expect(fact("Cache hit rate")).toHaveTextContent("0%the count is in all 5 records");
  });

  // Mutation that turns it red: hide the whole panel when one part has no value.
  it.each<[string, Partial<Panel>, string, string[]]>([
    ["the quota", { limits: DOWN("quota") }, "The limits are not known", ["$401.20 of $500.50, 80.1%", "40%"]],
    ["Prometheus", { requestRate: DOWN("prometheus") }, "The request rate is not known", ["5 of 8, 62.5%", "limit 30, use not known", "$401.20 of $500.50, 80.1%", "40%"]],
    ["the budget", { budget: DOWN("budget") }, "The budget is not known", ["5 of 8, 62.5%", "$401.20 charged, budget not known", "40%"]],
    ["billing", { charged: DOWN("billing") }, "The amount charged is not known", ["5 of 8, 62.5%", "charge not known, budget $500.50", "40%"]],
    ["the usage records", { tokens: DOWN("usage records") }, "The tokens of this month are not known", ["5 of 8, 62.5%", "$401.20 of $500.50, 80.1%"]],
  ])("keeps the other parts while %s is down", async (_, over, title, kept) => {
    await show(over);
    expect(screen.getByText(title).parentElement).toHaveTextContent("did not answer: it could not be reached");
    expect(screen.getAllByText(/did not answer/)).toHaveLength(1);
    for (const text of kept) expect(screen.getByText(text)).toBeInTheDocument();
  });
});

describe("the share", () => {
  it("is cut and never rounded up to the limit", () => {
    expect([0.9996, 1, 0.57, 0.8, 1.2345, 0].map(fmtShare)).toEqual(["99.9%", "100%", "57%", "80%", "123.4%", "0%"]);
    expect([0.79999, 0.8, 0.99999, 1, 1.00001].map(levelOf)).toEqual(["calm", "near", "near", "at", "over"]);
  });
});

describe("UsageBrief", () => {
  const record = (inputTokens: number | null, cachedInputTokens: number | null): RequestRecord => ({
    id: `${inputTokens}`, model: "m", status: 200, outcome: "completed", inputTokens, outputTokens: 10, cachedInputTokens, costUSD: null,
    startedAt: "2026-12-28T00:00:00Z", endedAt: "2026-12-28T00:00:01Z", traceId: null,
  });

  it("sums the session from the usage records and says what is missing from it", async () => {
    render(<UsageBrief api={apiOf()} tenant="team-a" replies={[[record(100, 64)], [record(900, null)], undefined]} />);
    expect(fact("Tokens in")).toHaveTextContent("1,000");
    expect(fact("Tokens out")).toHaveTextContent("20");
    expect(fact("Cache hit rate")).toHaveTextContent("64%1 of 2 records does not carry the count and is left out");
    expect(screen.getByText("1 reply has no usage record yet and is not in these.")).toBeInTheDocument();
    expect(await screen.findByText("$401.20 of $500.50, 80.1%")).toBeInTheDocument();
    expect(screen.getAllByRole("meter")).toHaveLength(2);
    expect(screen.getByRole("link", { name: /All limits/ })).toHaveAttribute("href", "#/usage");
  });

  it("shows no figure before the first reply, and keeps the session when the panel cannot be read", async () => {
    render(<UsageBrief api={fakeApi({})} tenant="team-a" replies={[]} />);
    expect(fact("Tokens in")).toHaveTextContent("Tokens in—");
    expect(await screen.findByText("The limits and the budget are not known now.")).toBeInTheDocument();
  });

  it("says not reported for a token count one record lacks", () => {
    render(<UsageBrief api={apiOf()} tenant="team-a" replies={[[record(100, 64)], [record(null, null)]]} />);
    expect(fact("Tokens in")).toHaveTextContent("not reported");
  });
});
