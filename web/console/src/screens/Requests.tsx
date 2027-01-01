import type { ConsoleApi } from "../api/client";
import { Choice, EmptyState, ErrorState, Limit, LoadingState, NotKnown, PageHeader, SourceBadge, SourceLine, Updated, answered } from "../components/common";
import { RequestBars } from "../components/RequestBars";
import { RequestTable } from "../components/RequestTable";
import type { Route } from "../route";
import { fmtRange } from "../time";
import { usePoll } from "../usePoll";
import { WINDOWS, chooseWindow, windowOf } from "../window";

export const REQUESTS_POLL_MS = 60000;
export const REQUESTS_SHOWN = 100;

const OUTCOMES = [
  { id: "cut", text: "Cut short" },
  { id: "failed", text: "Failed" },
  { id: "refused", text: "Refused" },
  { id: "all", text: "All" },
] as const;

const HEADLINE = {
  cut: "Requests cut short after their answer had started",
  failed: "Requests that ended with an error",
  refused: "Requests the gateway sent to no model server",
  all: "Every request with a stored end",
};

// Requests lists what the gateway handled, and opens on the ones that ended badly.
export function Requests({ api, route }: { api: ConsoleApi; route: Route }) {
  const window = windowOf(route.query);
  const { id: outcome } = OUTCOMES.find((o) => o.id === route.query.get("outcome")) ?? OUTCOMES[0];
  const poll = usePoll(
    async (signal) => {
      const range = window.read();
      return { range, ...(await api.listRequests({ ...range, outcome: outcome === "all" ? undefined : outcome, limit: REQUESTS_SHOWN }, signal)) };
    },
    REQUESTS_POLL_MS,
    `requests:${outcome}:${window.key}`,
  );
  const list = poll.data?.data;
  const range = poll.data?.range ?? window.read();
  const choose = (id: (typeof OUTCOMES)[number]["id"]) => {
    const query = new URLSearchParams(route.query);
    query.set("outcome", id);
    location.hash = `#/requests?${query.toString()}`;
  };
  return (
    <section aria-labelledby="requests-h" data-state={list ? "ready" : "loading"}>
      <PageHeader id="requests-h" title="Requests" headline={`${HEADLINE[outcome]}, ${fmtRange(range)}.`}>
        <Choice legend="Outcome" options={OUTCOMES} value={outcome} onChange={choose} />
        <Choice legend="Time range" options={WINDOWS} value={window.id} onChange={(id) => chooseWindow(route, id)} />
        <Updated at={poll.updatedAt} loading={poll.loading} onRefresh={poll.refresh} />
      </PageHeader>
      <SourceBadge source={poll.data?.source} />
      {poll.error && <ErrorState error={poll.error} staleSince={poll.updatedAt} onRetry={poll.refresh} />}
      {!list && poll.loading && <LoadingState label="Loading the requests" tiles={0} />}
      {list && !answered(list.source) && <NotKnown what="Requests are" source={list.source} />}
      {list && answered(list.source) && list.buckets.length > 0 && (
        <div className="panel">
          <div className="panel-head">
            <h2>How requests ended</h2>
          </div>
          <RequestBars buckets={list.buckets} bucketSeconds={list.bucketSeconds} range={range} />
        </div>
      )}
      {list && answered(list.source) && list.requests.length === 0 && (
        <EmptyState title="None in this window">The gateway&apos;s log answered and holds none for {fmtRange(range)}.</EmptyState>
      )}
      {list && list.requests.length > 0 && (
        <div className="panel">
          <RequestTable requests={list.requests} label="Requests, newest first" />
          {list.truncated && <p className="footnote">There are more. Only the newest {list.requests.length} are shown, so choose a shorter time range to see the rest.</p>}
        </div>
      )}
      <Limit source={list?.source} />
      <SourceLine source={poll.data?.source} state={list?.source} />
    </section>
  );
}
