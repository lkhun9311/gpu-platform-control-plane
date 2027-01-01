import { describe, expect, it } from "vitest";
import { ApiError } from "./api/client";
import { problemOf } from "./problem";

describe("problemOf", () => {
  it("tells each class of failure apart", () => {
    const titles = [0, 401, 404, 409, 429, 500, 503].map((s) => problemOf(new ApiError(s, "x")).title);
    expect(new Set(titles).size).toBe(titles.length);
    // A page cannot tell them apart in a way its reader can act on.
    expect(problemOf(new ApiError(403, "x")).title).toBe(problemOf(new ApiError(401, "x")).title);
  });

  it("offers no retry for what a retry cannot change", () => {
    expect(problemOf(new ApiError(404, "x")).retry).toBe(false);
    for (const s of [0, 409, 429, 500]) expect(problemOf(new ApiError(s, "x")).retry).toBe(true);
  });

  it("goes by the server's own code before the status, and by the status for a code it does not know", () => {
    expect(problemOf(new ApiError(503, "x", { code: "no_tenant_key" })).retry).toBe(false);
    expect(problemOf(new ApiError(503, "x", { code: "something_new" })).title).toBe("The source failed with 503");
  });
});
