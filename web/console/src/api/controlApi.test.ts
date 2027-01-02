import { describe, expect, it, vi } from "vitest";
import { ApiError, type Fetch } from "./client";
import { createControlApi } from "./controlApi";
import { loadSession, sessionFetch, signOut } from "./session";
import { DEFAULT_BASES } from "./sources";

function json(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } });
}

const FROM = new Date("2026-12-25T00:00:00Z");
const TO = new Date("2026-12-26T00:00:00Z");

function usage(tenant: string, requests: number) {
  return { tenant, from: FROM, to: TO, totals: { requests, inputTokens: 10, outputTokens: 5, costUsd: 0.25 } };
}

describe("createControlApi", () => {
  it("reads each tenant the control API lists and leaves unknown what it does not report", async () => {
    const urls: string[] = [];
    const fetchFn = vi.fn(async (url: string) => {
      urls.push(url);
      if (url === "/api/v1/tenants") return json([{ id: "team-a" }, { id: "team-b" }, { id: "team-c" }]);
      return json(usage(url.split("/")[4] ?? "", url.includes("team-c") ? 0 : 2));
    }) as unknown as Fetch;
    const { data, source } = await createControlApi({ ...DEFAULT_BASES, fetch: fetchFn }).getUsage(FROM, TO);
    expect(urls).toContain("/api/v1/tenants/team-b/usage?from=2026-12-25T00%3A00%3A00.000Z&to=2026-12-26T00%3A00%3A00.000Z");
    expect(urls.some((u) => u.startsWith("/gateway"))).toBe(false);
    expect(data.tenants.map((t) => t.tenant)).toEqual(["team-a", "team-b"]);
    expect(data.tenants[0]).toMatchObject({ requests: 2, inputTokens: 10, costUSD: 0.25, engineFinal: null, unpriced: null });
    expect(data.lostRecords).toBeNull();
    expect(source.kind).toBe("live");
  });

  it("fails the whole report when one tenant's usage is missing", async () => {
    const fetchFn = vi.fn(async (url: string) => {
      if (url === "/api/v1/tenants") return json([{ id: "team-a" }, { id: "team-b" }]);
      return url.includes("team-b") ? json({}, 503) : json(usage("team-a", 1));
    }) as unknown as Fetch;
    await expect(createControlApi({ ...DEFAULT_BASES, fetch: fetchFn }).getUsage(FROM, TO)).rejects.toMatchObject({ status: 503 });
  });
});

describe("a tenant's own screens", () => {
  it("asks about its own tenant only, from a page's place", async () => {
    const urls: string[] = [];
    const fetchFn = (async (url: string) => {
      urls.push(url);
      return json({ items: [], entries: [], next: null });
    }) as unknown as Fetch;
    const api = createControlApi({ ...DEFAULT_BASES, fetch: fetchFn }, "team-a");
    const read = [await api.listTenantDeployments(), await api.listTenantAudit(undefined), await api.listTenantAudit(41)];
    expect(urls).toEqual(["/api/v1/tenants/team-a/deployments", "/api/v1/tenants/team-a/audit", "/api/v1/tenants/team-a/audit?before=41"]);
    expect(read.every((r) => r.source.kind === "live")).toBe(true);
  });

  it("keeps the control API's word for an unreachable cluster", async () => {
    const problem = { type: "about:blank", status: 503, detail: "x", code: "cluster_unreachable" };
    const api = createControlApi({ ...DEFAULT_BASES, fetch: (async () => json(problem, 503)) as unknown as Fetch }, "team-a");
    await expect(api.listTenantDeployments()).rejects.toMatchObject({ status: 503, code: "cluster_unreachable" });
  });

  it("gives a signed-in administrator the log itself and never the example rows", async () => {
    const row = { id: 9, at: "2026-12-28T00:00:00Z", actor: "root", actorRole: "ADMIN", action: "key.issue", tenantId: "team-b", targetType: "api_key", targetId: "k", detail: "{}" };
    const urls: string[] = [];
    const fetchFn = (async (url: string) => {
      urls.push(url);
      return json({ entries: [row], next: 9 });
    }) as unknown as Fetch;
    const { data, source } = await createControlApi({ ...DEFAULT_BASES, fetch: fetchFn }).listAuditEvents(12);
    expect(urls).toEqual(["/api/v1/audit/recent?before=12"]);
    expect(source.kind).toBe("live");
    expect(data).toEqual({ entries: [{ id: 9, at: row.at, action: "key.issue", actor: "root", tenant: "team-b", target: "k", detail: "{}" }], next: 9 });
  });
});

describe("the playground's reads", () => {
  const entry = {
    entryId: "e1", model: "small", status: 200, outcome: "cut_short", accuracy: "engine_partial", inputTokens: 5, outputTokens: 9,
    costUsd: 0.001, startedAt: "2026-12-28T00:00:00Z", endedAt: "2026-12-28T00:00:01Z", traceId: "",
  };

  it("asks for a request's record as its own tenant, and takes no count the engine did not give", async () => {
    const urls: string[] = [];
    const fetchFn = (async (url: string) => {
      urls.push(url);
      return json({ requestId: "r/1", truncated: true, entries: [entry, { ...entry, accuracy: "unknown", inputTokens: 0, outputTokens: 0, costUsd: null }, { ...entry, cachedInputTokens: 0 }] });
    }) as unknown as Fetch;
    const { data } = await createControlApi({ ...DEFAULT_BASES, fetch: fetchFn }, "team-a").getRequestUsage("r/1");
    expect(urls).toEqual(["/api/v1/tenants/team-a/usage/requests?requestId=r%2F1"]);
    expect(data.truncated).toBe(true);
    // The first two come without the cached count, which is not the miss that the third one reports.
    expect(data.records.map((r) => [r.outputTokens, r.costUSD, r.traceId, r.cachedInputTokens])).toEqual([
      [9, 0.001, null, null],
      [null, null, null, null],
      [9, 0.001, null, 0],
    ]);
  });

  it("asks nothing for an administrator, who has no tenant", async () => {
    const fetchFn = vi.fn() as unknown as Fetch;
    await expect(createControlApi({ ...DEFAULT_BASES, fetch: fetchFn }).getRequestUsage("r1")).rejects.toMatchObject({ status: 403 });
    expect(fetchFn).not.toHaveBeenCalled();
  });
});

describe("session", () => {
  it("passes on what the server says", async () => {
    const answer = { state: "signedIn", admin: false, tenant: "team-a", csrfToken: "c" };
    expect(await loadSession(async () => json(answer))).toEqual(answer);
  });

  it("refuses a state no server may claim", async () => {
    await expect(loadSession(async () => json({ state: "sample" }))).rejects.toBeInstanceOf(ApiError);
    await expect(loadSession(async () => json({}))).rejects.toBeInstanceOf(ApiError);
  });

  it("sends its session's token with every read and reports a refusal, but no other failure", async () => {
    let status = 200;
    const fetchFn = vi.fn<Fetch>(async () => json([], status));
    const ended = vi.fn();
    const read = sessionFetch(fetchFn, "csrf-1", ended);
    await read("/api/v1/tenants", { headers: { Accept: "application/json" } });
    const sent = new Headers(fetchFn.mock.calls[0]?.[1]?.headers);
    expect([sent.get("X-CSRF-Token"), sent.get("Accept")]).toEqual(["csrf-1", "application/json"]);
    expect(ended).not.toHaveBeenCalled();
    status = 502;
    await read("/api/v1/tenants");
    expect(ended).not.toHaveBeenCalled();
    for (status of [401, 403]) await read("/api/v1/tenants");
    expect(ended).toHaveBeenCalledTimes(2);
  });

  it("signs out by a POST that carries the CSRF token, and says when it was refused", async () => {
    const fetchFn = vi.fn(async () => new Response(null, { status: 204 }));
    await signOut(fetchFn, "csrf-1");
    expect(fetchFn).toHaveBeenCalledWith("/auth/logout", { method: "POST", headers: { "X-CSRF-Token": "csrf-1" } });
    await expect(signOut(async () => new Response("", { status: 403 }), "x")).rejects.toMatchObject({ status: 403 });
  });
});
