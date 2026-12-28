import { describe, expect, it, vi } from "vitest";
import { streamChat } from "./chat";
import type { Fetch } from "./client";

const REQUEST = { tenant: "team-a", model: "small", messages: [{ role: "user" as const, content: "hello" }] };
const piece = (text: string, finish: string | null = null) =>
  `data: ${JSON.stringify({ choices: [{ delta: { content: text }, finish_reason: finish }] })}\n\n`;
const DONE = "data: [DONE]\n\n";

// reply answers with the given network reads, then a clean end, a broken connection or silence.
function reply(reads: (string | Uint8Array)[], then: "end" | "break" | "wait" = "end"): Fetch {
  return vi.fn(async (_url: unknown, init?: RequestInit) => {
    let i = 0;
    const body = new ReadableStream<Uint8Array>({
      start(c) {
        init?.signal?.addEventListener("abort", () => c.error(new DOMException("aborted", "AbortError")));
      },
      pull(c) {
        const read = reads[i++];
        if (read !== undefined) c.enqueue(typeof read === "string" ? new TextEncoder().encode(read) : read);
        else if (then === "end") c.close();
        else if (then === "break") c.error(new TypeError("network error"));
        else return new Promise<void>(() => undefined);
      },
    });
    return new Response(body, { headers: { "Content-Type": "text/event-stream", "X-Request-Id": "console-1" } });
  }) as unknown as Fetch;
}

async function run(fetchFn: Fetch, signal = new AbortController().signal) {
  let text = "";
  const ids: (string | null)[] = [];
  const end = await streamChat(fetchFn, "/chat", REQUEST, { start: (id) => ids.push(id), text: (t) => (text += t) }, signal);
  return { text, ids, end };
}

describe("streamChat", () => {
  it("joins the pieces and is complete at the end mark", async () => {
    const { text, ids, end } = await run(reply([": hi\n\n", piece("Hel"), piece("lo", "stop"), DONE]));
    expect(text).toBe("Hello");
    expect(ids).toEqual(["console-1"]);
    expect(end).toEqual({ kind: "complete", finish: "stop" });
  });

  it("reads the same reply wherever the network cuts it, line endings and characters included", async () => {
    // One event of several data lines too, which a line ending cut in two must not end early.
    const split = 'data: {"choices":\ndata: [{"delta":{"content":"ok"}}]}\n\n';
    const bytes = new TextEncoder().encode((piece("한글 ") + split + DONE).replaceAll("\n", "\r\n"));
    for (let at = 1; at < bytes.length; at++) {
      const { text, end } = await run(reply([bytes.slice(0, at), bytes.slice(at)]));
      expect([at, text, end.kind]).toEqual([at, "한글 ok", "complete"]);
    }
  });

  it("does not take a clean end without the end mark for a whole answer", async () => {
    const { text, end } = await run(reply([piece("half")]));
    expect(text).toBe("half");
    expect(end).toMatchObject({ kind: "failed", error: { code: "stream_broken" } });
  });

  it("does not take an end mark the stream broke off in for one", async () => {
    expect((await run(reply([piece("half"), "data: [DONE]"]))).end.kind).toBe("failed");
  });

  it("does not take a reply the model server aborted for a whole one, though its end mark came", async () => {
    const { text, end } = await run(reply([piece("half"), piece("", "abort"), DONE]));
    expect(text).toBe("half");
    expect(end).toMatchObject({ kind: "failed", error: { code: "engine_error" } });
  });

  it("names the cause the gateway gives when the model server dies", async () => {
    const event = `data: ${JSON.stringify({ error: { code: "upstream_aborted", message: "it stopped" } })}\n\n`;
    const { text, end } = await run(reply([piece("half"), event], "break"));
    expect(text).toBe("half");
    expect(end).toMatchObject({ kind: "failed", error: { code: "upstream_aborted" } });
  });

  it("does not let a model server's own error code pass for one of the console's", async () => {
    const event = `data: ${JSON.stringify({ error: { code: "no_tenant_key", message: "x" } })}\n\n`;
    expect((await run(reply([event]))).end).toMatchObject({ error: { code: "engine_error" } });
  });

  it("tells a lost connection from a stop", async () => {
    expect((await run(reply([piece("half")], "break"))).end).toMatchObject({ kind: "failed", error: { status: 0, code: "connection_lost" } });
    const ctrl = new AbortController();
    const stopped = run(reply([piece("half")], "wait"), ctrl.signal);
    setTimeout(() => ctrl.abort(), 5);
    expect(await stopped).toMatchObject({ text: "half", end: { kind: "stopped" } });
  });

  it("keeps a refusal's code, its waiting time and the id to ask about", async () => {
    const refused = (async () =>
      new Response(JSON.stringify({ error: { code: "rate_limited", message: "slow down" } }), {
        status: 429,
        headers: { "Retry-After": "7", "X-Request-Id": "console-2" },
      })) as unknown as Fetch;
    const { ids, end } = await run(refused);
    expect(ids).toEqual(["console-2"]);
    expect(end).toMatchObject({ kind: "failed", error: { status: 429, code: "rate_limited", retryAfter: 7 } });
  });
});
