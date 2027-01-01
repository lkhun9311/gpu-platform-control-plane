import Button from "@cloudscape-design/components/button";
import { useEffect, useId, useRef, useState, type KeyboardEvent } from "react";
import { ApiError, type ConsoleApi } from "../api/client";
import { LOGIN_PATH } from "../api/session";
import type { ChatRequest, ReplyEnd, RequestRecord } from "../api/types";
import { UsageBrief } from "../components/UsagePanel";
import {
  CopyButton,
  EmptyState,
  ErrorState,
  Facts,
  LoadingState,
  RetryButton,
  SourceBadge,
  StatusPill,
  Updated,
  fmtInt,
  fmtSeconds,
  fmtSmallUsd,
  type Tone,
} from "../components/common";
import { problemOf } from "../problem";
import { usePoll } from "../usePoll";
import { useRequestUsage } from "../useRequestUsage";

export const MODELS_POLL_MS = 60000;

interface Turn {
  id: number;
  model: string;
  prompt: string;
  text: string;
  // Null when the answer named none, and absent while there is no answer.
  requestId?: string | null;
  // Seconds from sending to the first piece of text, by this browser's clock; null until there is one.
  firstText: number | null;
  end: ReplyEnd | null;
  // What the usage ledger holds of it; undefined until it holds something.
  records?: RequestRecord[];
}

function endLabel(end: ReplyEnd | null): { tone: Tone; label: string } {
  if (end === null) return { tone: "progress", label: "Answering" };
  switch (end.kind) {
    case "stopped":
      return { tone: "neutral", label: "Stopped by you, incomplete" };
    case "failed":
      return { tone: "bad", label: "Failed, incomplete" };
    case "complete":
      // The answer is all the model sent, and still not all it had to say.
      return end.finish === "length" ? { tone: "warn", label: "Cut at the length limit" } : { tone: "ok", label: "Complete" };
  }
}

export const usageLink = (requestId: string) => `#/usage?request=${encodeURIComponent(requestId)}`;

// Counted shows what the usage ledger says about a reply, and until it says something, that it has not.
// A number from the stream or a guess from the text would be taken for the billed one.
function Counted({ api, requestId, firstText, onRecords }: { api: ConsoleApi; requestId: string; firstText: number | null; onRecords: (records: RequestRecord[]) => void }) {
  const { state, again } = useRequestUsage(api, requestId);
  const tell = useRef(onRecords);
  useEffect(() => {
    tell.current = onRecords;
  });
  const found = state.kind === "found" ? state.usage.records : undefined;
  // The session's figures are of the same records as the ones shown here, so the two can never disagree.
  useEffect(() => {
    if (found) tell.current(found);
  }, [found]);
  const record = state.kind === "found" ? state.usage.records[0] : undefined;
  const pending = state.kind === "waiting" ? "waiting" : "no record";
  return (
    <>
      <Facts
        small
        items={[
          { label: "First text", value: fmtSeconds(firstText), hint: "measured in this browser" },
          {
            label: "Output tokens",
            value: record ? (record.outputTokens === null ? "not counted" : fmtInt(record.outputTokens)) : pending,
            hint: "from the usage record",
          },
          {
            label: "Cost",
            value: record ? (record.costUSD === null ? "no price" : fmtSmallUsd(record.costUSD)) : pending,
            hint: "from the usage record, not an invoice",
          },
          {
            label: "Request",
            value: <span className="mono">{requestId}</span>,
            hint: (
              // A new tab, because leaving this screen ends the conversation.
              <a href={usageLink(requestId)} target="_blank" rel="noreferrer">
                Usage record<span className="visually-hidden"> of this request (opens a new tab)</span>
              </a>
            ),
          },
        ]}
      />
      {(state.kind === "missing" || state.kind === "error") && (
        <p className="sub">
          {state.kind === "missing" ? "The usage ledger has no record of this request yet." : problemOf(state.error).title + ", so its record is not shown."}{" "}
          <button type="button" className="link" onClick={again}>
            Check again
          </button>
        </p>
      )}
    </>
  );
}

function Reply({ api, turn, onRetry, onRecords }: { api: ConsoleApi; turn: Turn; onRetry: (() => void) | undefined; onRecords: (records: RequestRecord[]) => void }) {
  const { tone, label } = endLabel(turn.end);
  const error = turn.end?.kind === "failed" ? turn.end.error : undefined;
  const problem = error && problemOf(error);
  const ended = error?.code === "session_ended" || error?.status === 401;
  return (
    <li className="turn">
      <div className="you">
        <span className="visually-hidden">You: </span>
        <p>{turn.prompt}</p>
      </div>
      <div className="turn-who">
        {turn.model}{" "}
        <span role="status">
          <StatusPill tone={tone}>{label}</StatusPill>
        </span>
        {turn.text !== "" && turn.end && (
          <CopyButton small text={() => turn.text}>
            Copy answer
          </CopyButton>
        )}
      </div>
      {/* Text and never HTML: a model repeats what others wrote, and markup in it must not run here. */}
      {turn.text !== "" && <p className={`turn-text${turn.end && turn.end.kind !== "complete" ? " turn-incomplete" : ""}`}>{turn.text}</p>}
      {turn.end?.kind === "complete" && turn.text === "" && <p className="sub">The model ended its answer without any text.</p>}
      {error && problem && (
        <div className="state state-error" role="alert">
          <div>
            <p className="state-title">{problem.title}</p>
            <p>{problem.advice}</p>
            {turn.text !== "" && <p>What arrived before is kept above and is not sent with your next message.</p>}
            <details>
              <summary>Details</summary>
              <p className="mono">{error.message}</p>
            </details>
          </div>
          {ended && <Button href={LOGIN_PATH}>Sign in again</Button>}
          {!ended && problem.retry && onRetry && <RetryButton error={error} onRetry={onRetry} />}
        </div>
      )}
      {/* An ended session may read no record, and asking would only be refused. */}
      {turn.end && turn.requestId && !ended && <Counted api={api} requestId={turn.requestId} firstText={turn.firstText} onRecords={onRecords} />}
    </li>
  );
}

// history is what the model is told of the conversation: whole answers only, because half of one would mislead it.
function history(turns: Turn[]): ChatRequest["messages"] {
  return turns
    .filter((t) => t.end?.kind === "complete" && t.text.trim() !== "")
    .flatMap((t) => [
      { role: "user" as const, content: t.prompt },
      { role: "assistant" as const, content: t.text },
    ]);
}

// Whole questions, so that one press and Enter gives an answer.
const EXAMPLES = ["What does a prefix cache do?", "Write a SQL query that counts orders per day", "Explain what a p99 latency is"];

// greeting goes by the clock of whoever is reading, because it is only a greeting.
export function greeting(hour: number): string {
  if (hour < 5) return "Good night";
  if (hour < 12) return "Good morning";
  return hour < 18 ? "Good afternoon" : "Good evening";
}

function Conversation({ api, tenant, models, headingId }: { api: ConsoleApi; tenant: string; models: string[]; headingId: string }) {
  const [picked, setPicked] = useState<string>();
  const [draft, setDraft] = useState("");
  const [turns, setTurns] = useState<Turn[]>([]);
  const running = useRef<AbortController | null>(null);
  const nextId = useRef(1);
  const input = useRef<HTMLTextAreaElement>(null);
  const ids = useId();
  // A model that was removed while the page was open is not kept as the choice.
  const model = picked !== undefined && models.includes(picked) ? picked : models[0];
  const last = turns.at(-1);
  const busy = last !== undefined && last.end === null;

  // Leaving the screen stops the answer, because nobody would see what it goes on to cost.
  useEffect(() => () => running.current?.abort(), []);

  const send = (prompt: string) => {
    if (busy || model === undefined || prompt.trim() === "") return;
    const id = nextId.current++;
    const ctrl = new AbortController();
    running.current = ctrl;
    const change = (f: (t: Turn) => Turn) => setTurns((all) => all.map((t) => (t.id === id ? f(t) : t)));
    const messages = [...history(turns), { role: "user" as const, content: prompt }];
    setTurns((all) => [...all, { id, model, prompt, text: "", firstText: null, end: null }]);
    void api
      .chat(
        { tenant, model, messages },
        {
          start: (requestId) => change((t) => ({ ...t, requestId })),
          text: (piece, seconds) => change((t) => ({ ...t, text: t.text + piece, firstText: t.firstText ?? seconds })),
        },
        ctrl.signal,
      )
      .then((end) => change((t) => ({ ...t, end })));
  };
  const submit = () => {
    // Without a model nothing is sent, so the message has to stay where it was typed.
    if (busy || model === undefined || draft.trim() === "") return;
    send(draft);
    setDraft("");
    input.current?.focus();
  };
  const stop = () => {
    running.current?.abort();
    // The button goes away from here on, and focus left on it would be lost.
    input.current?.focus();
  };
  const onKeyDown = (e: KeyboardEvent) => {
    // Enter also confirms a word in an input method, which is not sending.
    if (e.key !== "Enter" || e.shiftKey || e.nativeEvent.isComposing) return;
    e.preventDefault();
    submit();
  };
  const noModel = model === undefined && (
    <EmptyState title="No model to chat with">Your tenant has no model deployment the gateway can send a chat to.</EmptyState>
  );
  // A list that empties later leaves the rest in place: a reply may still be running, and only Stop ends what it costs.
  if (noModel && turns.length === 0 && draft === "") return <div className="chat-col">{noModel}</div>;
  const fresh = turns.length === 0;
  return (
    <div className={`chat-col${fresh ? " chat-fresh" : ""}`}>
      {fresh ? (
        <h1 className="greeting" id={headingId}>
          {greeting(new Date().getHours())}, {tenant}
        </h1>
      ) : (
        <>
          <h1 className="visually-hidden" id={headingId}>
            Chat
          </h1>
          <ol className="turns" aria-label="Conversation">
            {turns.map((t) => (
              <Reply
                key={t.id}
                api={api}
                turn={t}
                onRetry={t === last && !noModel ? () => send(t.prompt) : undefined}
                onRecords={(records) => setTurns((all) => all.map((one) => (one.id === t.id ? { ...one, records } : one)))}
              />
            ))}
          </ol>
        </>
      )}
      {noModel}
      <form
        className="composer"
        onSubmit={(e) => {
          e.preventDefault();
          submit();
        }}
      >
        <div className="composer-box">
          <label className="visually-hidden" htmlFor={`${ids}-draft`}>
            Message
          </label>
          <textarea
            id={`${ids}-draft`}
            ref={input}
            rows={fresh ? 2 : 1}
            placeholder={fresh ? "How can I help you today?" : "Reply"}
            value={draft}
            onChange={(e) => setDraft(e.target.value)}
            onKeyDown={onKeyDown}
            aria-describedby={`${ids}-hint`}
          />
          <div className="composer-row">
            {!fresh && (
              <button type="button" className="link" onClick={() => setTurns([])} disabled={busy}>
                New chat
              </button>
            )}
            {busy ? (
              <button type="button" className="send" onClick={stop} aria-label="Stop">
                <i aria-hidden="true" />
              </button>
            ) : (
              <button type="submit" className="send" aria-label="Send" disabled={model === undefined || draft.trim() === ""}>
                <svg viewBox="0 0 16 16" width="18" height="18" aria-hidden="true">
                  <path d="M8 14V2M3 7l5-5 5 5" />
                </svg>
              </button>
            )}
          </div>
        </div>
        <div className="composer-under">
          <span>
            Tenant: <b>{tenant}</b>
          </span>
          <span className="pick">
            <label className="visually-hidden" htmlFor={`${ids}-model`}>
              Model
            </label>
            <select id={`${ids}-model`} value={model ?? ""} disabled={model === undefined} onChange={(e) => setPicked(e.target.value)}>
              {models.map((m) => (
                <option key={m}>{m}</option>
              ))}
            </select>
          </span>
        </div>
      </form>
      {fresh && (
        <ul className="examples" aria-label="Examples">
          {EXAMPLES.map((text) => (
            <li key={text}>
              {/* It fills the box and does not send, because sending costs the tenant money. */}
              <button
                type="button"
                onClick={() => {
                  setDraft(text);
                  input.current?.focus();
                }}
              >
                {text}
              </button>
            </li>
          ))}
        </ul>
      )}
      <p className="sub chat-hint" id={`${ids}-hint`}>
        Tenant {tenant} pays for each answer. This conversation is not saved. Enter sends, Shift+Enter starts a line.
      </p>
      {/* A reply the gateway gave no id has no record to wait for. */}
      <UsageBrief
        api={api}
        tenant={tenant}
        replies={turns.filter((t) => t.end && t.requestId).map((t) => t.records)}
        lost={turns.filter((t) => t.end && t.requestId === undefined).length}
      />
    </div>
  );
}

export function Chat({ api }: { api: ConsoleApi }) {
  const poll = usePoll((signal) => api.listModels(signal), MODELS_POLL_MS, "models");
  const offer = poll.data?.data;
  // A removed right to chat ends the page; any other failure leaves the conversation where it is.
  // The status alone does not say so, because the gateway also answers 403 to a tenant that has no quota policy.
  const refused = poll.error instanceof ApiError && poll.error.code === "chat_not_permitted";
  const talking = offer !== undefined && !refused;
  return (
    <section className="chat" aria-labelledby="chat-h" data-state={offer ? "ready" : "loading"}>
      <div className="chat-top">
        <Updated at={poll.updatedAt} loading={poll.loading} onRefresh={poll.refresh} />
      </div>
      <SourceBadge source={poll.data?.source} />
      {!talking && <h1 id="chat-h">Chat</h1>}
      {poll.error && <ErrorState error={poll.error} staleSince={refused ? undefined : poll.updatedAt} onRetry={poll.refresh} />}
      {offer === undefined && poll.loading && <LoadingState label="Loading the models" tiles={0} />}
      {/* The key ends a conversation when the account moves to another tenant, so no tenant reads or pays for another's. */}
      {talking && <Conversation key={offer.tenant} api={api} tenant={offer.tenant} models={offer.models} headingId="chat-h" />}
    </section>
  );
}
