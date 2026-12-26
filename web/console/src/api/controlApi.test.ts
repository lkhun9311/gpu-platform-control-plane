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
