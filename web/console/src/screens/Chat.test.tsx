import { act, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";
import { ApiError, type ConsoleApi } from "../api/client";
import type { ChatRequest, ReplyEnd, RequestRecord } from "../api/types";
import { LIVE, fakeApi, never } from "../test-helpers";
import { Chat, greeting } from "./Chat";

const RECORD: RequestRecord = {
  id: "e1", model: "small", status: 200, outcome: "completed", inputTokens: 5, outputTokens: 1234, cachedInputTokens: 4, costUSD: 0.0000123,
  startedAt: "2026-12-28T00:00:00Z", endedAt: "2026-12-28T00:00:01Z", traceId: null,
};

// driver is a chat whose reply the test writes.
function driver(over: Partial<ConsoleApi> = {}) {
  const requests: ChatRequest[] = [];
  let on: Parameters<ConsoleApi["chat"]>[1] | undefined;
  let finish: (end: ReplyEnd) => void = () => undefined;
  const signals: AbortSignal[] = [];
  const api = fakeApi({
    listModels: () => Promise.resolve({ data: { tenant: "team-a", models: ["small", "large"] }, source: LIVE }),
    chat: vi.fn((request, handlers, signal) => {
      requests.push(request);
      on = handlers;
      signals.push(signal);
      return new Promise<ReplyEnd>((resolve) => {
        finish = resolve;
        signal.addEventListener("abort", () => resolve({ kind: "stopped" }));
      });
    }),
    getRequestUsage: vi.fn((requestId: string) => Promise.resolve({ data: { requestId, records: [RECORD], truncated: false }, source: LIVE })),
    ...over,
  });
  return {
    api,
    requests,
    signals,
    start: (id: string | null = "console-1") => act(() => on?.start(id)),
    text: (t: string, seconds = 0.412) => act(() => on?.text(t, seconds)),
    end: (end: ReplyEnd) => act(async () => finish(end)),
  };
}

const COMPLETE: ReplyEnd = { kind: "complete", finish: "stop" };
const failed = (status: number, code: string, retryAfter?: number): ReplyEnd => ({
  kind: "failed",
  error: new ApiError(status, `details of ${code}`, { code, retryAfter }),
});

async function say(text: string) {
  await userEvent.type(await screen.findByLabelText("Message"), `${text}{Enter}`);
}

afterEach(() => vi.useRealTimers());

describe("Chat", () => {
  it("streams an answer from the picked model and takes the counted figures from the usage record", async () => {
    const d = driver();
    render(<Chat api={d.api} />);
    await userEvent.selectOptions(await screen.findByLabelText("Model"), "large");
    await say("hello");
    expect(d.requests).toEqual([{ tenant: "team-a", model: "large", messages: [{ role: "user", content: "hello" }] }]);
    d.start();
    d.text("Hel");
    d.text("lo", 0.9);
    expect(screen.getByText("Hello")).toBeInTheDocument();
    expect(screen.getByText("Answering")).toBeInTheDocument();
    expect(d.api.getRequestUsage).not.toHaveBeenCalled();
    await d.end(COMPLETE);
    expect(screen.getByText("Complete")).toBeInTheDocument();
    const fact = (label: string) => within(screen.getByText(label).parentElement as HTMLElement);
    expect(fact("First text").getByText("412ms")).toBeInTheDocument();
    expect(fact("First text").getByText("measured in this browser")).toBeInTheDocument();
    expect(await fact("Output tokens").findByText("1,234")).toBeInTheDocument();
    expect(fact("Cost").getByText("$0.0000123")).toBeInTheDocument();
    expect(fact("Request").getByRole("link")).toHaveAttribute("href", "#/usage?request=console-1");
  });

  it("shows no figure of its own while the ledger has no record, and stops asking after a while", async () => {
    vi.useFakeTimers();
    const getRequestUsage = vi.fn((requestId: string) => Promise.resolve({ data: { requestId, records: [], truncated: false }, source: LIVE }));
    const d = driver({ getRequestUsage });
    render(<Chat api={d.api} />);
    await act(() => vi.advanceTimersByTimeAsync(0));
    fireEvent.change(screen.getByLabelText("Message"), { target: { value: "hello" } });
    fireEvent.click(screen.getByRole("button", { name: "Send" }));
    d.start();
    d.text("four words of text");
    await d.end(COMPLETE);
    expect(screen.getAllByText("waiting")).toHaveLength(2);
    await act(() => vi.advanceTimersByTimeAsync(3 * 60000));
    expect(screen.getAllByText("no record")).toHaveLength(2);
    const asked = getRequestUsage.mock.calls.length;
    await act(() => vi.advanceTimersByTimeAsync(3 * 60000));
    expect(getRequestUsage).toHaveBeenCalledTimes(asked);
    fireEvent.click(screen.getByRole("button", { name: "Check again" }));
    expect(getRequestUsage).toHaveBeenCalledTimes(asked + 1);
  });

  // Mutations that turn it red: keep a reply's records to the reply; leave the session as it was after New chat.
  it("adds up the session from the replies' usage records and starts anew with a new chat", async () => {
    const d = driver();
    render(<Chat api={d.api} />);
    const session = async (label: string) => within(await screen.findByRole("complementary", { name: "Usage" })).getByText(label).parentElement as HTMLElement;
    for (const [text, id] of [["first", "console-1"], ["second", "console-2"]] as const) {
      await say(text);
      d.start(id);
      await d.end(COMPLETE);
    }
    await waitFor(async () => expect(await session("Tokens out")).toHaveTextContent("2,468"));
    expect(await session("Tokens in")).toHaveTextContent("10");
    expect(await session("Cache hit rate")).toHaveTextContent("80%the count is in all 2 records");
    await userEvent.click(screen.getByRole("button", { name: "New chat" }));
    expect(await session("Tokens out")).toHaveTextContent("Tokens out—");
  });

  it("says that tokens were not counted and that a model has no price, and shows no zero", async () => {
    const uncounted = { ...RECORD, inputTokens: null, outputTokens: null, costUSD: null };
    const d = driver({ getRequestUsage: (requestId) => Promise.resolve({ data: { requestId, records: [uncounted], truncated: false }, source: LIVE }) });
    render(<Chat api={d.api} />);
    await say("hello");
    d.start();
    await d.end(COMPLETE);
    expect(await screen.findByText("not counted")).toBeInTheDocument();
    expect(screen.getByText("no price")).toBeInTheDocument();
  });

  it("stops an answer at the server, keeps it marked as incomplete and leaves it out of the next message", async () => {
    const d = driver();
    render(<Chat api={d.api} />);
    await say("first");
    d.start();
    d.text("half an ans");
    await userEvent.click(screen.getByRole("button", { name: "Stop" }));
    expect(d.signals[0]?.aborted).toBe(true);
    expect(await screen.findByText("Stopped by you, incomplete")).toBeInTheDocument();
    expect(screen.getByText("half an ans")).toHaveClass("turn-incomplete");
    expect(screen.getByLabelText("Message")).toHaveFocus();
    await say("second");
    d.start();
    d.text("whole");
    await d.end(COMPLETE);
    await say("third");
    expect(d.requests[2]?.messages).toEqual([
      { role: "user", content: "second" },
      { role: "assistant", content: "whole" },
      { role: "user", content: "third" },
    ]);
  });

  // The console's server sends the request on before this browser learns its id, so the gateway may have counted it.
  // Mutations that turn it red: pass over a reply without an id; count one that was answered without an id.
  it("says that a message which ended before its answer began may have used tokens", async () => {
    const d = driver();
    render(<Chat api={d.api} />);
    const note = /before the gateway answered/;
    await say("refused");
    d.start(null);
    await d.end(failed(403, "chat_not_permitted"));
    expect(screen.queryByText(note)).toBeNull();
    await say("stopped");
    await userEvent.click(screen.getByRole("button", { name: "Stop" }));
    expect(await screen.findByText("1 message ended before the gateway answered. It may have used tokens that are not in these.")).toBeInTheDocument();
    await say("cut off");
    await d.end(failed(0, "connection_lost"));
    expect(screen.getByText(/^2 messages ended before the gateway answered\. They/)).toBeInTheDocument();
  });

  it("stops the answer when the screen is left", async () => {
    const d = driver();
    const { unmount } = render(<Chat api={d.api} />);
    await say("hello");
    unmount();
    expect(d.signals[0]?.aborted).toBe(true);
  });

  it.each([
    ["an engine that dies", failed(200, "upstream_aborted"), "The model server stopped", "Retry"],
    ["a lost network", failed(0, "connection_lost"), "The connection was lost", "Retry"],
    ["a broken stream", failed(200, "stream_broken"), "The answer broke off", "Retry"],
    ["a refusal of the account", failed(403, "chat_not_permitted"), "This account may not chat", null],
    ["a removed model", failed(404, "model_not_found"), "This tenant has no such model", null],
    ["a revoked key", failed(502, "tenant_key_refused"), "The gateway refused the console's key", null],
    ["a server fault", failed(503, "gateway_unavailable"), "The source failed with 503", "Retry"],
  ])("shows %s as its own state, with the partial answer marked", async (_, end, title, button) => {
    const d = driver();
    render(<Chat api={d.api} />);
    await say("hello");
    d.start();
    d.text("half");
    await d.end(end);
    expect(screen.getByRole("alert")).toHaveTextContent(title);
    expect(screen.getByText("Failed, incomplete")).toBeInTheDocument();
    expect(screen.getByText("half")).toHaveClass("turn-incomplete");
    expect(screen.queryByText("Complete")).toBeNull();
    if (button) {
      await userEvent.click(screen.getByRole("button", { name: button }));
      expect(d.requests[1]?.messages).toEqual([{ role: "user", content: "hello" }]);
    } else expect(screen.queryByRole("button", { name: /Retry/ })).toBeNull();
  });

  it("offers a sign-in when the session ends in the middle of an answer, and asks for no record", async () => {
    const d = driver();
    render(<Chat api={d.api} />);
    await say("hello");
    d.start();
    d.text("half");
    await d.end(failed(200, "session_ended"));
    expect(screen.getByRole("alert")).toHaveTextContent("Your session has ended");
    expect(screen.getByRole("link", { name: "Sign in again" })).toHaveAttribute("href", "/auth/login");
    expect(d.api.getRequestUsage).not.toHaveBeenCalled();
  });

  it("holds the retry back for as long as a 429 asks", async () => {
    vi.useFakeTimers();
    const d = driver();
    render(<Chat api={d.api} />);
    await act(() => vi.advanceTimersByTimeAsync(0));
    fireEvent.change(screen.getByLabelText("Message"), { target: { value: "hello" } });
    fireEvent.click(screen.getByRole("button", { name: "Send" }));
    d.start();
    await d.end(failed(429, "rate_limited", 7));
    expect(screen.getByRole("alert")).toHaveTextContent("Too many requests");
    expect(screen.getByRole("button", { name: "Retry in 7s" })).toBeDisabled();
    await act(() => vi.advanceTimersByTimeAsync(3000));
    expect(screen.getByRole("button", { name: "Retry in 4s" })).toBeDisabled();
    await act(() => vi.advanceTimersByTimeAsync(4000));
    expect(screen.getByRole("button", { name: "Retry" })).toBeEnabled();
  });

  it("renders markup in an answer as text", async () => {
    const d = driver();
    render(<Chat api={d.api} />);
    await say("hello");
    d.start();
    const markup = '<img src="x" onerror="alert(1)"><a href="javascript:alert(1)">link</a>';
    d.text(markup);
    await d.end(COMPLETE);
    expect(screen.getByText(markup)).toBeInTheDocument();
    expect(document.querySelector("ol img, ol a[href^=javascript]")).toBeNull();
  });

  it("says when an answer was cut at the length limit", async () => {
    const d = driver();
    render(<Chat api={d.api} />);
    await say("hello");
    d.start();
    d.text("long");
    await d.end({ kind: "complete", finish: "length" });
    expect(screen.getByText("Cut at the length limit")).toBeInTheDocument();
  });

  it("does not send on the Enter that confirms a word in an input method", async () => {
    const d = driver();
    render(<Chat api={d.api} />);
    const box = await screen.findByLabelText("Message");
    fireEvent.change(box, { target: { value: "안녕" } });
    fireEvent.keyDown(box, { key: "Enter", isComposing: true });
    expect(d.requests).toHaveLength(0);
    fireEvent.keyDown(box, { key: "Enter" });
    expect(d.requests).toHaveLength(1);
  });

  it("shows loading, no model, and a failure to list them", async () => {
    const { unmount } = render(<Chat api={fakeApi({ listModels: () => never() })} />);
    expect(screen.getByRole("status", { name: "Loading the models" })).toBeInTheDocument();
    unmount();
    const none = render(<Chat api={fakeApi({ listModels: () => Promise.resolve({ data: { tenant: "team-a", models: [] }, source: LIVE }) })} />);
    expect(await screen.findByText("No model to chat with")).toBeInTheDocument();
    none.unmount();
    const error = new ApiError(503, "no key", { code: "no_tenant_key" });
    render(<Chat api={fakeApi({ listModels: () => Promise.reject(error) })} />);
    await waitFor(() => expect(screen.getByRole("alert")).toHaveTextContent("The console cannot call the gateway for this tenant"));
  });

  it.each([
    ["keeps the conversation when the gateway refuses the tenant for having no quota policy", "no_policy", true],
    ["drops the conversation when the account lost its right to chat", "chat_not_permitted", false],
  ])("%s", async (_, code, kept) => {
    let answer: ConsoleApi["listModels"] = () => Promise.resolve({ data: { tenant: "team-a", models: ["small"] }, source: LIVE });
    const d = driver({ listModels: () => answer() });
    render(<Chat api={d.api} />);
    await userEvent.type(await screen.findByLabelText("Message"), "hello{Enter}");
    d.start();
    d.text("half an answer");
    answer = () => Promise.reject(new ApiError(403, "refused", { code }));
    await userEvent.click(screen.getByRole("button", { name: /Refresh/ }));
    await screen.findByRole("alert");
    expect(screen.queryByText("half an answer") !== null).toBe(kept);
    expect(d.signals[0]?.aborted).toBe(!kept);
  });

  it("starts over when the account moves to another tenant, and sends nothing of the first one's conversation", async () => {
    let tenant = "team-a";
    const d = driver({ listModels: () => Promise.resolve({ data: { tenant, models: ["small"] }, source: LIVE }) });
    render(<Chat api={d.api} />);
    await userEvent.type(await screen.findByLabelText("Message"), "hello{Enter}");
    d.start();
    d.text("half an answer");
    tenant = "team-b";
    await userEvent.click(screen.getByRole("button", { name: /Refresh/ }));
    expect(await screen.findByText(/Tenant team-b pays/)).toBeInTheDocument();
    expect(screen.queryByText("half an answer")).toBeNull();
    expect(d.signals[0]?.aborted).toBe(true);
    await userEvent.type(screen.getByLabelText("Message"), "next{Enter}");
    expect(d.requests[1]).toEqual({ tenant: "team-b", model: "small", messages: [{ role: "user", content: "next" }] });
  });

  it("keeps a running reply, its Stop button and the draft when the last model goes away", async () => {
    let models = ["small"];
    const d = driver({ listModels: () => Promise.resolve({ data: { tenant: "team-a", models }, source: LIVE }) });
    render(<Chat api={d.api} />);
    const message = await screen.findByLabelText("Message");
    await userEvent.type(message, "hello{Enter}");
    d.start();
    d.text("half an answer");
    models = [];
    await userEvent.click(screen.getByRole("button", { name: /Refresh/ }));
    expect(await screen.findByText("No model to chat with")).toBeInTheDocument();
    expect(screen.getByText("half an answer")).toBeInTheDocument();
    expect(d.signals[0]?.aborted).toBe(false);
    await userEvent.click(screen.getByRole("button", { name: "Stop" }));
    expect(d.signals[0]?.aborted).toBe(true);
    await userEvent.type(screen.getByLabelText("Message"), "next{Enter}");
    expect(d.requests).toHaveLength(1);
    expect(screen.getByLabelText("Message")).toHaveValue("next");
    expect(screen.getByRole("button", { name: "Send" })).toBeDisabled();
  });

  it("greets the tenant, fills the box from an example without sending, and has no button that does nothing", async () => {
    const d = driver();
    render(<Chat api={d.api} />);
    expect(await screen.findByRole("heading", { level: 1, name: /^Good \w+, team-a$/ })).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Send" })).toBeDisabled();
    await userEvent.click(screen.getByRole("button", { name: "What does a prefix cache do?" }));
    expect(screen.getByLabelText("Message")).toHaveValue("What does a prefix cache do?");
    expect(screen.getByLabelText("Message")).toHaveFocus();
    expect(d.requests).toHaveLength(0);
    // Refresh, Send and the three examples: a button more would be one nobody has explained.
    expect(screen.getAllByRole("button")).toHaveLength(5);
    await userEvent.click(screen.getByRole("button", { name: "Send" }));
    expect(d.requests).toHaveLength(1);
  });

  it("greets by the hour", () => {
    expect([2, 9, 14, 21].map(greeting)).toEqual(["Good night", "Good morning", "Good afternoon", "Good evening"]);
  });
});
