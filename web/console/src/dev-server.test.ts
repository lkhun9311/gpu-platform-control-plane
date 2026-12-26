// @vitest-environment node
import { afterEach, describe, expect, it, vi } from "vitest";
import type { ProxyOptions, UserConfig } from "vite";
import config from "../vite.config";

async function resolved(): Promise<UserConfig> {
  if (typeof config !== "function") throw new Error("vite.config.ts exports no function");
  return config({ mode: "development", command: "serve" });
}

describe("the dev server's proxy", () => {
  afterEach(() => vi.unstubAllEnvs());

  // Mutation that turns this red: name the variable VITE_CONSOLE_USAGE_TOKEN, which Vite would write into the page.
  it("adds the shared token to gateway reads itself, and to nothing else", async () => {
    vi.stubEnv("CONSOLE_USAGE_TOKEN", "made-for-this-test");
    const { server, define } = await resolved();
    const proxy = server?.proxy as Record<string, ProxyOptions>;
    expect(proxy["/gateway"]?.headers).toEqual({ Authorization: "Bearer made-for-this-test" });
    expect(JSON.stringify([proxy["/k8s"], proxy["/prom"], define])).not.toContain("made-for-this-test");
  });

  it("is not inherited by vite preview, which runs without the read-only guard", async () => {
    expect((await resolved()).preview?.proxy).toEqual({});
  });
});
