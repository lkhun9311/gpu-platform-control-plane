import { describe, expect, it } from "vitest";
import { link, parseRoute, rangeOf } from "./route";
import { windowOf } from "./window";

describe("route", () => {
  it("reads back what link wrote, for an ID with every awkward character", () => {
    const id = "a/b?c=d#e %2F";
    const r = parseRoute(link("requests", id, { tenant: "team a&b", entryId: undefined }));
    expect(r).toMatchObject({ page: "requests", item: id });
    expect(Object.fromEntries(r.query)).toEqual({ tenant: "team a&b" });
  });

  it("opens the new page for an old address, and survives a broken one", () => {
    expect(parseRoute("#/playground").page).toBe("chat");
    expect(parseRoute("#/latency").page).toBe("metrics");
    expect(parseRoute("#/alarms/%E0%A4%A").item).toBe("%E0%A4%A");
  });

  it("carries a time range, and ignores one that ends before it starts", () => {
    const from = new Date("2026-12-28T06:00:00Z");
    const to = new Date("2026-12-28T08:00:00Z");
    expect(rangeOf(parseRoute(link("logs", null, { from, to })).query)).toEqual({ from, to });
    expect(rangeOf(parseRoute(link("logs", null, { from: to, to: from })).query)).toBeUndefined();
    expect(rangeOf(new URLSearchParams("from=yesterday&to=now"))).toBeUndefined();
  });

  it("chooses no preset while a link's own range is shown", () => {
    const query = parseRoute(link("logs", null, { from: "2026-12-28T06:00:00Z", to: "2026-12-28T07:00:00Z" })).query;
    expect(windowOf(query).id).toBeUndefined();
    expect(windowOf(new URLSearchParams("range=6h")).id).toBe("6h");
    expect(windowOf(new URLSearchParams("range=900y")).id).toBe("2h");
  });
});
