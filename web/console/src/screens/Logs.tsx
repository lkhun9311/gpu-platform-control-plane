import Button from "@cloudscape-design/components/button";
import { useId, useState, type FormEvent } from "react";
import type { ConsoleApi } from "../api/client";
import type { LogLine } from "../api/types";
import { Choice, EmptyState, ErrorState, LoadingState, NotKnown, PageHeader, SourceBadge, SourceLine, StatusPill, Updated, answered, type Tone } from "../components/common";
import { LogBars } from "../components/LogBars";
import { isHashed } from "../request-words";
import { link, type Route } from "../route";
import { fmtMillis, fmtRange, fmtWhen } from "../time";
import { usePoll } from "../usePoll";
import { WINDOWS, chooseWindow, windowOf } from "../window";

export const LOG_LINES = 200;
// Lines somebody is reading must not move under them, so a new search is only ever asked for.
const ON_ASKING_MS = 24 * 3600e3;

const FILTERS = ["q", "component", "tenant", "requestId"] as const;
type Filters = Record<(typeof FILTERS)[number], string>;

// These are the names the collector stores, which are those of the containers; the operator's is manager.
const COMPONENTS = ["gateway", "manager", "control-api", "billing", "engine"];

function filtersOf(query: URLSearchParams): Filters {
  return { q: query.get("q") ?? "", component: query.get("component") ?? "", tenant: query.get("tenant") ?? "", requestId: query.get("requestId") ?? "" };
}

const text = (v: unknown): string => (typeof v === "string" ? v : (JSON.stringify(v) ?? ""));

// Red needs a reason in the line itself: its own level, an engine that died, or a response that was cut short.
function toneOf(l: LogLine): Tone {
  const level = text(l.fields.level ?? "").toLowerCase();
  if (["error", "fatal", "panic"].includes(level) || ["exit", "out of memory"].includes(text(l.fields.fact ?? "")) || (l.fields.cut_short !== undefined && l.fields.cut_short !== "")) return "bad";
  return level.startsWith("warn") ? "warn" : "neutral";
}

// The names the log store uses, in words.
const FIELD: Record<string, string> = {
  status: "Status",
  cut_short: "Cut short by",
  model: "Model",
  duration_ms: "Ran for, ms",
  level: "Level",
  reason: "Reason",
  backend: "Backend",
  pod: "Pod",
  trace_id: "Trace",
  error: "Error",
  namespace: "Namespace",
  forwarded: "Sent to a model server",
  code: "Code",
  fact: "Engine event",
  window: "Counted over",
  log_count: "Lines it stands for",
  lines_left_out: "Lines left out",
};

function Line({ l }: { l: LogLine }) {
  const rows: [string, string][] = [
    ["Time", `${fmtWhen(l.at).replace(/, \d\d:\d\d UTC$/, "")}, ${fmtMillis(l.at)} UTC`],
    ["Component", l.component],
    ...(l.requestId ? [["Request", l.requestId] as [string, string]] : []),
    ...(l.tenant ? [["Tenant", l.tenant] as [string, string]] : []),
    ...(l.entryId ? [["Entry", l.entryId] as [string, string]] : []),
    ...Object.entries(l.fields)
      .filter(([, v]) => v !== "" && v !== null && v !== undefined)
      .map(([k, v]): [string, string] => [FIELD[k] ?? k, text(v)]),
  ];
  return (
    <aside aria-label="The chosen line">
      <h2 className="wrap">{l.message || "A line without a message"}</h2>
      <dl>
        {rows.map(([k, v]) => (
          <div key={k}>
            <dt>{k}</dt>
            <dd>{v}</dd>
          </div>
        ))}
      </dl>
      {l.requestId && isHashed(l.requestId) && <p className="sub">Only a hash of this request ID was kept, so its report cannot be opened.</p>}
      {l.requestId && !isHashed(l.requestId) && (
        <Button variant="primary" href={link("requests", l.requestId, { tenant: l.tenant, entryId: l.entryId })}>
          Open request
        </Button>
      )}
    </aside>
  );
}

function Lines({ lines }: { lines: LogLine[] }) {
  const [at, setAt] = useState(0);
  const chosen = lines[at];
  return (
    <div className="panel log-lines">
      <ul aria-label="Log lines, newest first">
        {lines.map((l, i) => (
          // Two lines can be the same in every field, so only the place in this answer names one.
          <li key={i}>
            <button type="button" aria-pressed={i === at} onClick={() => setAt(i)}>
              <time dateTime={l.at} title={fmtWhen(l.at)}>
                {fmtMillis(l.at)}
              </time>
              <span className="log-from">{l.component}</span>
              <StatusPill tone={toneOf(l)}>
                <span className="wrap">{l.message}</span>
              </StatusPill>
            </button>
          </li>
        ))}
      </ul>
      {chosen && <Line l={chosen} />}
    </div>
  );
}

function Search({ route, onSame }: { route: Route; onSame: () => void }) {
  const [draft, setDraft] = useState(() => filtersOf(route.query));
  const id = useId();
  const field = (name: keyof Filters, label: string, more?: { placeholder?: string; list?: string }) => (
    <label className={`field field-${name}`}>
      {label}
      <input type="text" autoComplete="off" spellCheck={false} value={draft[name]} onChange={(e) => setDraft({ ...draft, [name]: e.target.value })} {...more} />
    </label>
  );
  const run = (e: FormEvent) => {
    e.preventDefault();
    const query = new URLSearchParams(route.query);
    for (const f of FILTERS) {
      if (draft[f].trim() === "") query.delete(f);
      else query.set(f, draft[f].trim());
    }
    const next = link("logs", null, Object.fromEntries(query));
    // The same search again is a wish for newer lines, and the address alone would not change.
    if (next === link("logs", null, Object.fromEntries(route.query))) onSame();
    else window.location.hash = next;
  };
  return (
    <form className="log-search" onSubmit={run} role="search" aria-label="Logs">
      {field("q", "Text in the message or error", { placeholder: "request finished" })}
      {field("component", "Component", { list: `${id}-components`, placeholder: "Any" })}
      <datalist id={`${id}-components`}>
        {COMPONENTS.map((c) => (
          <option key={c} value={c} />
        ))}
      </datalist>
      {field("tenant", "Tenant", { placeholder: "Any" })}
      {field("requestId", "Request ID", { placeholder: "Any" })}
      <Button variant="primary" formAction="submit">
        Search
      </Button>
    </form>
  );
}

// Logs searches what the platform's components wrote, for an administrator.
export function Logs({ api, route }: { api: ConsoleApi; route: Route }) {
  const window = windowOf(route.query);
  const filters = filtersOf(route.query);
  const asked = JSON.stringify(filters);
  const poll = usePoll(
    async (signal) => {
      const range = window.read();
      return { range, ...(await api.searchLogs({ ...range, ...filters, limit: LOG_LINES }, signal)) };
    },
    ON_ASKING_MS,
    `logs:${window.key}:${asked}`,
  );
  const found = poll.data?.data;
  const range = poll.data?.range ?? window.read();
  return (
    <section aria-labelledby="logs-h" data-state={found ? "ready" : "loading"}>
      <PageHeader id="logs-h" title="Logs" headline={`What the platform's components wrote, ${fmtRange(range)}.`}>
        <Choice legend="Time range" options={WINDOWS} value={window.id} onChange={(id) => chooseWindow(route, id)} />
        <Updated at={poll.updatedAt} loading={poll.loading} onRefresh={poll.refresh} />
      </PageHeader>
      <SourceBadge source={poll.data?.source} />
      <div className="panel">
        {/* A link or the back button brings other filters, and the fields have to show them. */}
        <Search key={asked} route={route} onSame={poll.refresh} />
        {found && answered(found.source) && found.buckets.length > 0 && <LogBars buckets={found.buckets} bucketSeconds={found.bucketSeconds} range={range} />}
      </div>
      {poll.error && <ErrorState error={poll.error} staleSince={poll.updatedAt} onRetry={poll.refresh} />}
      {!found && poll.loading && <LoadingState label="Searching the logs" tiles={0} />}
      {found && !answered(found.source) && <NotKnown what="Log lines are" source={found.source} />}
      {found && answered(found.source) && found.lines.length === 0 && (
        <EmptyState title="No line matches">The log store answered and holds none for {fmtRange(range)}. It keeps lines for a few days only, so an older one can be gone.</EmptyState>
      )}
      {found && found.lines.length > 0 && <Lines key={poll.updatedAt?.getTime()} lines={found.lines} />}
      {found?.truncated && <p className="footnote">There are more lines than the {found.lines.length} shown. Add a filter or choose a shorter time range to see the rest.</p>}
      <SourceLine source={poll.data?.source} state={found?.source} />
    </section>
  );
}
