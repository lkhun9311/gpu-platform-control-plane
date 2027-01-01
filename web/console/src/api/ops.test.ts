import { describe, expect, it, vi } from "vitest";
import { createOpsApi } from "./ops";

const asked = () => {
  const fetchFn = vi.fn<(url: string, init?: RequestInit) => Promise<Response>>(() => Promise.resolve(new Response('{"why":""}', { headers: { "content-type": "application/json" } })));
  return { ops: createOpsApi(fetchFn as unknown as Parameters<typeof createOpsApi>[0]), url: () => String(fetchFn.mock.calls.at(-1)?.[0]) };
};
const range = { from: new Date("2026-12-28T06:00:00Z"), to: new Date("2026-12-28T08:00:00Z") };
const window = "from=2026-12-28T06%3A00%3A00.000Z&to=2026-12-28T08%3A00%3A00.000Z";

describe("the operations client", () => {
  it("asks each route of the contract and leaves out an empty filter", async () => {
    const { ops, url } = asked();
    await ops.listAlarms();
    expect(url()).toBe("/api/v1/ops/alarms");
    await ops.getAlarmGraph("A/B", range);
    expect(url()).toBe(`/api/v1/ops/alarms/A%2FB/graph?${window}`);
    await ops.searchLogs({ ...range, component: "", tenant: "load", q: "a&b", limit: 200 });
    expect(url()).toBe(`/api/v1/ops/logs?${window}&tenant=load&q=a%26b&limit=200`);
    await ops.listRequests({ ...range, outcome: "cut", limit: 100 });
    expect(url()).toBe(`/api/v1/ops/requests?${window}&outcome=cut&limit=100`);
    await ops.explainRequest({ requestId: "../x?y", tenant: "load" });
    expect(url()).toBe("/api/v1/ops/requests/..%2Fx%3Fy?tenant=load");
    // A browser would ask for another address than this one.
    await expect(ops.explainRequest({ requestId: ".." })).rejects.toMatchObject({ code: "request_id_not_kept" });
  });
});
