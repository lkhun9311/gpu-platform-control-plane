import type { ReactNode } from "react";
import type { ConsoleApi } from "../api/client";
import type { CacheUse, UsagePanel as Panel } from "../api/compute-types";
import type { RequestRecord } from "../api/types";
import { fmtUsdText } from "../money";
import { fmtDay, fmtShortWhen } from "../time";
import { LEVEL_TONE, cacheOf, fmtShare, hitRate, levelOf, shareOf, shareOfText, type Level } from "../usage-panel";
import { usePoll } from "../usePoll";
import { ErrorState, Facts, LoadingState, NotKnown, SourceLine, StatusPill, Term, Updated, answered, fmtInt } from "./common";

export const PANEL_POLL_MS = 30000;

const LIMIT_WORDS: Record<Level, string> = { calm: "Within the limit", near: "Near the limit", at: "At the limit", over: "Over the limit" };
const RATE_WORDS: Record<Level, string> = { calm: "Slower than the refill", near: "Slower than the refill", at: "As fast as the refill", over: "Faster than the refill" };
// The amount is of final invoices alone, so it says nothing of use that is not invoiced yet.
const BUDGET_WORDS: Record<Level, string> = { calm: "Invoices within the budget", near: "Invoices near the budget", at: "Invoices at the budget", over: "Invoices over the budget" };

const NO_LIMIT = "No limit set";
const perMinute = new Intl.NumberFormat("en-US", { maximumFractionDigits: 1 });

interface Row {
  name: string;
  // What is used of what, in words, so that the bar adds nothing that only an eye can read.
  value: string;
  // Null where there is no limit or the use is not known, and then there is no bar.
  share: number | null;
  words: Record<Level, string>;
  // A share that may pass 100% with nothing refused, so its words come without a warning colour.
  mayExceed?: boolean;
  hint?: string;
  // Why a figure is missing, when its source did not answer.
  missing?: ReactNode;
}

// Bar is drawn only from a known share; a bar at 0 for an unknown one would say that nothing is used.
function Bar({ name, share, level, text }: { name: string; share: number; level: Level; text: string }) {
  const filled = Math.min(Math.max(share, 0), 1) * 100;
  return (
    <div className={`meter meter-${level}`} role="meter" aria-label={name} aria-valuemin={0} aria-valuemax={100} aria-valuenow={Math.floor(filled)} aria-valuetext={text}>
      <b style={{ width: `${filled}%` }} />
    </div>
  );
}

function Rows({ rows, label }: { rows: Row[]; label: string }) {
  return (
    <ul className="meters" aria-label={label}>
      {rows.map((r) => {
        const level = r.share === null ? undefined : levelOf(r.share);
        const text = r.share === null ? r.value : `${r.value}, ${fmtShare(r.share)}`;
        return (
          <li key={r.name}>
            <div className="meter-head">
              <h3>{r.name}</h3>
              <span>{text}</span>
              {level && <StatusPill tone={r.mayExceed ? "neutral" : LEVEL_TONE[level]}>{r.words[level]}</StatusPill>}
            </div>
            {r.share !== null && level && <Bar name={r.name} share={r.share} level={r.mayExceed ? "calm" : level} text={`${text}. ${r.words[level]}`} />}
            {r.hint && <p className="sub">{r.hint}</p>}
            {r.missing}
          </li>
        );
      })}
    </ul>
  );
}

// reason is the server's words for a part that did not answer, without the source's key, which the title says already.
const reason = <T,>({ source }: { source: { state: string; detail?: string }; value: T | null }) => ({ ...source, detail: source.detail?.replace(/^[a-z ]+: /, "") });

// refill says when a rate limit has room again: it is a bucket that fills all the time, so it has no hour at which it starts anew.
function refill(rpm: number, burst: number | null): string {
  const every = rpm >= 60 ? `${perMinute.format(rpm / 60)} requests a second` : `one request every ${perMinute.format(60 / rpm)} seconds`;
  return `Refills by ${every}${burst === null ? "" : `, up to ${fmtInt(burst)} at once`}.`;
}

function rateRow(p: Panel): Row {
  const name = "Requests a minute";
  const limit = p.limits.value?.requestsPerMinute ?? null;
  const rate = p.requestRate.value;
  if (limit === null) return { name, value: NO_LIMIT, share: null, words: LIMIT_WORDS };
  const used = rate?.perMinute ?? null;
  // The sum over replicas that each allow the whole limit says nothing of how near one of them is to it, so it gets no bar and no state.
  const apart = used !== null && rate?.countedApart === true;
  const average = rate && used !== null ? `${perMinute.format(used)} on average over ${rate.windowSeconds / 60} minutes` : "";
  const missing = answered(p.requestRate.source) ? undefined : <NotKnown what="The request rate is" source={reason(p.requestRate)} />;
  return {
    name,
    value: used === null ? `limit ${fmtInt(limit)}, use ${missing ? "not known" : "not reported"}` : apart ? `${average} by all gateway replicas, limit ${fmtInt(limit)} in each` : `${average}, refills at ${fmtInt(limit)}`,
    // The limiter lets a full bucket go at once on top of the refill, so an average above the limit can be one that refused nothing.
    share: apart ? null : shareOf(used, limit),
    words: RATE_WORDS,
    mayExceed: true,
    hint: `${apart ? "Each gateway replica counts for itself now, or did a moment ago, and one that restarts counts anew. " : ""}${refill(limit, p.limits.value?.burst ?? null)}`,
    missing,
  };
}

function gpuRow({ gpuLimit, gpusUsed }: { gpuLimit: number | null; gpusUsed: number | null }): Row {
  const name = "GPUs";
  if (gpuLimit === null) return { name, value: NO_LIMIT, share: null, words: LIMIT_WORDS };
  return {
    name,
    value: gpusUsed === null ? `limit ${fmtInt(gpuLimit)}, use not reported` : `${fmtInt(gpusUsed)} of ${fmtInt(gpuLimit)}`,
    share: shareOf(gpusUsed, gpuLimit),
    words: LIMIT_WORDS,
    hint: "A GPU is free again when the work on it ends.",
  };
}

// openRow speaks for the tenant's policy alone: the gateway's --tenant-max-inflight can hold a smaller cap, and no source reports that flag.
function openRow(cap: number | null): Row {
  return {
    name: "Open requests",
    value: cap === null ? "No limit in the policy" : `${fmtInt(cap)} at once in the policy`,
    share: null,
    words: LIMIT_WORDS,
    hint: `The gateway can hold a ${cap === null ? "cap" : "lower cap"} of its own, which is not reported here. How many are open now is not reported either.`,
  };
}

function limitRows(p: Panel): Row[] {
  const limits = p.limits.value;
  if (limits === null) return [];
  const cap = (name: string, value: number | null, unit: string, hint: string): Row => ({
    name,
    value: value === null ? NO_LIMIT : `${fmtInt(value)} ${unit}`,
    share: null,
    words: LIMIT_WORDS,
    hint: value === null ? undefined : hint,
  });
  // A control API from before these limits leaves them out, and calling that no limit would be wrong where the policy has one.
  const known = (limit: (typeof limits.notReported)[number], row: Row): Row =>
    limits.notReported.includes(limit) ? { ...row, value: "Limit not reported", hint: "The control API is from before this limit, so a policy can have one that is not shown here." } : row;
  return [
    gpuRow(limits),
    rateRow(p),
    // A limit on tokens a minute gets its row here, once the quota has one.
    known("maxOpenRequests", openRow(limits.maxOpenRequests)),
    known("maxOutputTokens", cap("Output tokens", limits.maxOutputTokens, "for each request", "It holds for each request alone, so nothing of it is used up.")),
  ];
}

function budgetRow(p: Panel): Row {
  const budget = p.budget.value;
  const charged = p.charged.value;
  const amount = charged?.chargedUsd ?? null;
  const limit = budget?.monthlyUsd ?? null;
  // An invoice that is not final, or that reaches into another month, may hold a charge of this one.
  const none = charged === null ? "charge not known" : charged.notCounted > 0 ? `no final amount yet, ${invoices(charged.notCounted)} not counted` : "nothing charged yet";
  const spent = amount === null ? none : `${fmtUsdText(amount)}${limit === null ? " charged" : ""}`;
  const of = limit === null ? (budget === null ? ", budget not known" : `. ${NO_LIMIT}`) : amount === null ? `, budget ${fmtUsdText(limit)}` : ` of ${fmtUsdText(limit)}`;
  return {
    name: "Budget of this month",
    value: `${spent}${of}`,
    share: shareOfText(amount, limit),
    words: BUDGET_WORDS,
    hint: `Starts anew on ${fmtShortWhen(p.to)} UTC. No request is refused or slowed by it.`,
    missing: (
      <>
        {!answered(p.budget.source) && <NotKnown what="The budget is" source={reason(p.budget)} />}
        {!answered(p.charged.source) && <NotKnown what="The amount charged is" source={reason(p.charged)} />}
      </>
    ),
  };
}

const invoices = (n: number) => `${fmtInt(n)} invoice${n === 1 ? "" : "s"}`;
const leftOut = (n: number) => `${invoices(n)} ${n === 1 ? "is" : "are"} not in the amount, because ${n === 1 ? "it is" : "they are"} not final or ${n === 1 ? "reaches" : "reach"} into another month.`;

function ChargedFrom({ charged, className = "footnote" }: { charged: NonNullable<Panel["charged"]["value"]>; className?: string }) {
  const { invoices: final, notCounted, through } = charged;
  return (
    <p className={className}>
      {/* A day without an invoice is not among those left out, so the end of the last one is all that is known of the time it covers. */}
      {final > 0 && through
        ? `The amount is the sum of ${fmtInt(final)} final invoice${final === 1 ? "" : "s"}. Use after ${fmtShortWhen(through)} UTC is not in it.`
        : "No final invoice lies wholly in this month yet."}
      {notCounted > 0 && ` ${leftOut(notCounted)}`}
    </p>
  );
}

const rateText = (c: CacheUse): string => {
  const rate = hitRate(c);
  return rate === null ? "not reported" : fmtShare(rate);
};

function silence(c: CacheUse): string {
  const all = c.reportingRows + c.silentRows;
  const records = `${fmtInt(all)} record${all === 1 ? "" : "s"}`;
  if (all === 0) return "no records yet";
  if (c.silentRows === 0) return `the count is in ${all === 1 ? "the one record" : `all ${records}`}`;
  return `${fmtInt(c.silentRows)} of ${records} ${c.silentRows === 1 ? "does not carry the count and is" : "do not carry the count and are"} left out`;
}

// UsagePanel is a tenant's limits, its budget and its tokens of this month.
// Each part says for itself when its source did not answer, and the others stay.
export function UsagePanel({ api, tenant }: { api: ConsoleApi; tenant: string }) {
  const poll = usePoll((signal) => api.getUsagePanel(tenant, signal), PANEL_POLL_MS, `usage-panel:${tenant}`);
  const p = poll.data?.data;
  const tokens = p?.tokens.value;
  return (
    <section className="panel usage-panel" aria-labelledby="usage-panel-h">
      <div className="panel-head">
        <h2 id="usage-panel-h">Limits and budget of {tenant}</h2>
        <Updated at={poll.updatedAt} loading={poll.loading} onRefresh={poll.refresh} />
      </div>
      {poll.error && <ErrorState error={poll.error} staleSince={poll.updatedAt} onRetry={poll.refresh} />}
      {p === undefined && poll.loading && <LoadingState label="Loading the limits and the budget" tiles={0} />}
      {p && (
        <>
          {answered(p.limits.source) ? <Rows label="Limits" rows={limitRows(p)} /> : <NotKnown what="The limits are" source={reason(p.limits)} />}
          {p.limits.value?.message && <p className="footnote">{p.limits.value.message}</p>}
          <Rows label="Budget" rows={[budgetRow(p)]} />
          {p.charged.value && <ChargedFrom charged={p.charged.value} />}
          {tokens ? (
            <>
              <h3 className="meters-title">Tokens since {fmtDay(p.from)}</h3>
              <Facts
                items={[
                  { label: "Input tokens", value: fmtInt(tokens.inputTokens), hint: `in ${fmtInt(tokens.requests)} usage record${tokens.requests === 1 ? "" : "s"}` },
                  { label: "Output tokens", value: fmtInt(tokens.outputTokens) },
                  { label: "Cache hit rate", value: rateText(tokens.cache), hint: silence(tokens.cache) },
                ]}
              />
              <p className="footnote">
                The cache hit rate is the share of input tokens the model server read from its <Term k="prefixCache" />. A refused request has a record and no count.
              </p>
            </>
          ) : (
            <NotKnown what="The tokens of this month are" source={reason(p.tokens)} />
          )}
          <SourceLine source={poll.data?.source} />
        </>
      )}
    </section>
  );
}

// UsageBrief is the same in one line for each figure, for beside a chat.
// replies holds the usage records of each ended reply, and undefined for a reply whose record has not come.
// lost counts the replies that ended before their id came, so a record of them can exist and cannot be asked for.
export function UsageBrief({ api, tenant, replies, lost = 0 }: { api: ConsoleApi; tenant: string; replies: (RequestRecord[] | undefined)[]; lost?: number }) {
  const poll = usePoll((signal) => api.getUsagePanel(tenant, signal), PANEL_POLL_MS, `usage-panel:${tenant}`);
  const p = poll.data?.data;
  return (
    <aside className="usage-brief" aria-label="Usage">
      <Session replies={replies} lost={lost} />
      {/* The chat works without these, so a failure is one line here and never stands in its way. */}
      {poll.error && <p className="sub">The limits and the budget are not known now.</p>}
      {p && (
        <>
          <h2>{tenant}</h2>
          <Rows
            label="Limits and budget"
            rows={[...(p.limits.value === null ? [] : [rateRow(p)]), budgetRow(p)].map(({ name, value, share, words, mayExceed }) => ({ name, value, share, words, mayExceed }))}
          />
          {/* Without this the share beside a budget would pass for the whole month's. */}
          {p.charged.value !== null && p.charged.value.chargedUsd !== null && <ChargedFrom charged={p.charged.value} className="sub" />}
          {p.limits.value === null && <p className="sub">The limits are not known now.</p>}
          {/* A new tab, because leaving the chat ends the conversation. */}
          <a href="#/usage" target="_blank" rel="noreferrer">
            All limits<span className="visually-hidden"> (opens a new tab)</span>
          </a>
        </>
      )}
    </aside>
  );
}

// sumTold is null when one record does not carry the figure, because the rest would pass for the whole.
const sumTold = (records: RequestRecord[], f: (r: RequestRecord) => number | null) =>
  records.reduce<number | null>((a, r) => {
    const v = f(r);
    return a === null || v === null ? null : a + v;
  }, 0);

function Session({ replies, lost }: { replies: (RequestRecord[] | undefined)[]; lost: number }) {
  const records = replies.flatMap((r) => r ?? []);
  const waiting = replies.filter((r) => r === undefined).length;
  const cache = cacheOf(records);
  const tokens = (f: (r: RequestRecord) => number | null) => {
    const sum = sumTold(records, f);
    return records.length === 0 ? "—" : sum === null ? "not reported" : fmtInt(sum);
  };
  return (
    <>
      <h2>This session</h2>
      <Facts
        small
        items={[
          { label: "Tokens in", value: tokens((r) => r.inputTokens) },
          { label: "Tokens out", value: tokens((r) => r.outputTokens) },
          { label: "Cache hit rate", value: records.length === 0 ? "—" : rateText(cache), hint: records.length === 0 ? undefined : silence(cache) },
        ]}
      />
      {waiting > 0 && (
        <p className="sub">
          {fmtInt(waiting)} {waiting === 1 ? "reply has" : "replies have"} no usage record yet and {waiting === 1 ? "is" : "are"} not in these.
        </p>
      )}
      {lost > 0 && (
        <p className="sub">
          {fmtInt(lost)} {lost === 1 ? "message" : "messages"} ended before the gateway answered. {lost === 1 ? "It" : "They"} may have used tokens that are not in these.
        </p>
      )}
    </>
  );
}
