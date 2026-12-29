import { ApiError, apiErrorOf, type Fetch } from "./client";
import type { ChatRequest, ReplyEnd } from "./types";

// eventData yields the data of each complete server-sent event.
// An event the stream breaks off in is dropped, as the event-stream format says, so half a piece of JSON is never read.
export async function* eventData(body: ReadableStream<Uint8Array>): AsyncGenerator<string> {
  const reader = body.getReader();
  const decoder = new TextDecoder();
  let rest = "";
  let data: string[] = [];
  try {
    for (;;) {
      const { done, value } = await reader.read();
      if (done) return;
      rest += decoder.decode(value, { stream: true });
      for (;;) {
        // A carriage return at the very end may be half of a CRLF, so it waits for what follows.
        const end = /\r\n|\n|\r(?!$)/.exec(rest);
        if (!end) break;
        const line = rest.slice(0, end.index);
        rest = rest.slice(end.index + end[0].length);
        if (line === "") {
          if (data.length > 0) yield data.join("\n");
          data = [];
        } else if (line.startsWith("data:")) {
          data.push(line.slice(line.startsWith("data: ") ? 6 : 5));
        }
      }
    }
  } finally {
    // Whoever stops reading early also ends the request.
    void reader.cancel().catch(() => undefined);
  }
}

interface Chunk {
  choices?: { delta?: { content?: string | null }; finish_reason?: string | null }[];
  error?: { code?: string | number; message?: string };
}

const failed = (error: ApiError): ReplyEnd => ({ kind: "failed", error });

// readReply reports how a streamed reply ended, and calls a reply complete only when its [DONE] arrived.
// vLLM also sends [DONE] after a request it aborted, which the usage ledger records as incomplete, so this does too.
async function readReply(body: ReadableStream<Uint8Array>, onText: (text: string) => void): Promise<ReplyEnd> {
  let finish: string | null = null;
  for await (const data of eventData(body)) {
    if (data === "[DONE]") {
      if (finish !== "abort") return { kind: "complete", finish };
      return failed(new ApiError(200, "the model server ended the reply before it was whole", { code: "engine_error" }));
    }
    let chunk: Chunk | null;
    try {
      chunk = JSON.parse(data) as Chunk | null;
    } catch {
      return failed(new ApiError(200, "the reply holds something that is not a piece of an answer", { code: "stream_broken" }));
    }
    if (chunk?.error) {
      const code = chunk.error.code === undefined ? "engine_error" : String(chunk.error.code);
      return failed(new ApiError(200, chunk.error.message ?? "the model server reported an error", { code: IN_STREAM.has(code) ? code : "engine_error" }));
    }
    const choice = chunk?.choices?.[0];
    if (choice?.delta?.content) onText(choice.delta.content);
    finish = choice?.finish_reason ?? finish;
  }
  return failed(new ApiError(200, "the reply stopped without its end mark", { code: "stream_broken" }));
}

// The causes this console explains one by one; any other code in a stream is the model server's own.
const IN_STREAM = new Set(["upstream_aborted", "idle_timeout", "inflight_lease_lost", "session_ended", "reply_too_long", "gateway_lost"]);

// streamChat sends one conversation and never throws: every way a reply can end is an answer the screen shows.
export async function streamChat(
  fetchFn: Fetch,
  url: string,
  request: ChatRequest,
  on: { start: (requestId: string | null) => void; text: (text: string, seconds: number) => void },
  signal: AbortSignal,
): Promise<ReplyEnd> {
  const sentAt = performance.now();
  try {
    const res = await fetchFn(url, {
      method: "POST",
      headers: { "Content-Type": "application/json", Accept: "text/event-stream" },
      body: JSON.stringify(request),
      signal,
    });
    on.start(res.headers.get("X-Request-Id"));
    if (!res.ok) return failed(await apiErrorOf(res, url));
    if (!res.body) return failed(new ApiError(200, "the reply has no body", { code: "stream_broken" }));
    return await readReply(res.body, (text) => on.text(text, (performance.now() - sentAt) / 1000));
  } catch (err) {
    if (signal.aborted) return { kind: "stopped" };
    return failed(new ApiError(0, `the connection to the console broke: ${String(err)}`, { code: "connection_lost" }));
  }
}
