import Button from "@cloudscape-design/components/button";
import type { ConsoleApi } from "../api/client";
import type { Alarm } from "../api/types";
import { alarmState, byUrgency, sinceWords, webAddress, words } from "../alarm-words";
import { deedOf, isRelease } from "../audit-words";
import { changesIn } from "../changes";
import { AlarmFigure, startMarks, useAlarmGraph } from "../components/AlarmFigure";
import { ChangeList, LOOK_FIRST } from "../components/ChangeList";
import { Choice, EmptyState, ErrorState, LoadingState, NotKnown, PageHeader, SourceBadge, SourceLine, StatusPill, Updated, answered, useViewToggle } from "../components/common";
import type { Mark } from "../components/LineGraph";
import { RequestTable } from "../components/RequestTable";
import { link, type Route } from "../route";
import { HOUR, fmtClock, fmtRange, fmtSpan } from "../time";
import type { Alarms as AlarmsState } from "../useAlarms";
import { usePoll } from "../usePoll";
import { WINDOWS, chooseWindow, windowOf, type Window } from "../window";

const POLL_MS = 60000;
const CUT_SHOWN = 8;

function CutRequests({ api, window }: { api: ConsoleApi; window: Window }) {
  const poll = usePoll(
    async (signal) => {
      const range = window.read();
      return { range, ...(await api.listRequests({ ...range, outcome: "cut", limit: CUT_SHOWN }, signal)) };
    },
    POLL_MS,
    `cut:${window.key}`,
  );
  const list = poll.data?.data;
  const range = poll.data?.range ?? window.read();
  return (
    <section className="panel" aria-labelledby="cut-h">
      <div className="panel-head">
        <h2 id="cut-h">Requests cut short</h2>
        <a href={link("requests", null, { ...range })}>All in this window</a>
      </div>
      {poll.error && <ErrorState error={poll.error} staleSince={poll.updatedAt} onRetry={poll.refresh} />}
      {!list && poll.loading && <LoadingState label="Loading the requests that were cut short" tiles={0} />}
      {list && !answered(list.source) && <NotKnown what="Requests are" source={list.source} />}
      {list && answered(list.source) && list.requests.length === 0 && <EmptyState title="None in this window">The gateway logged no request that was cut short.</EmptyState>}
      {list && list.requests.length > 0 && <RequestTable brief requests={list.requests} label="Requests cut short in this window" />}
      {list?.truncated && <p className="footnote">Only the newest {list.requests.length} are shown.</p>}
    </section>
  );
}

function useChangesBefore(api: ConsoleApi, since: string | undefined) {
  return usePoll(
    (signal) => (since ? changesIn(api, { from: new Date(Date.parse(since) - HOUR), to: new Date(since) }, signal) : Promise.resolve(undefined)),
    POLL_MS,
    `before:${since ?? "none"}`,
  );
}

function ChangesBefore({ poll, since }: { poll: ReturnType<typeof useChangesBefore>; since: string | undefined }) {
  const changes = poll.data;
  return (
    <section className="panel" aria-labelledby="before-h">
      <div className="panel-head">
        <h2 id="before-h">Changes in the hour before</h2>
        <a href={link("audit")}>Audit log</a>
      </div>
      {!since && <EmptyState title="Not in alarm now">There is no start of an alarm to look before.</EmptyState>}
      {since && poll.error && <ErrorState error={poll.error} staleSince={poll.updatedAt} onRetry={poll.refresh} />}
      {since && !changes && poll.loading && <LoadingState label="Loading the changes before the alarm" tiles={0} />}
      {since && changes && (
        <>
          {changes.entries.length === 0 && changes.whole && <EmptyState title="No recorded change">The audit log holds none between {fmtClock(Date.parse(since) - HOUR)} and {fmtClock(since)} UTC.</EmptyState>}
          {changes.entries.length > 0 && <ChangeList label="Changes before the alarm, newest first" until={since} changes={changes.entries} />}
          {!changes.whole && <p className="footnote">The audit log was not read back that far, so there can be more changes than these.</p>}
          {changes.entries.length > 0 && <p className="footnote note">{LOOK_FIRST}</p>}
        </>
      )}
    </section>
  );
}

function Rule({ alarms }: { alarms: Alarm[] }) {
  const a = alarms[0];
  if (!a) return null;
  return (
    <section className="panel" aria-labelledby="rule-h">
      <div className="panel-head">
        <h2 id="rule-h">The rule</h2>
      </div>
      <p>
        {a.forSeconds > 0 ? `It fires after its condition has held for ${fmtSpan(a.forSeconds * 1000)}.` : "It fires as soon as its condition holds."} Severity: {a.severity || "not set"}.
      </p>
      <pre className="mono" tabIndex={0} aria-label="Condition">
        {a.expr || "The rule's condition was not given."}
      </pre>
      <h3>What it is about</h3>
      <ul className="instances">
        {alarms.map((x) => (
          <li key={JSON.stringify(x.labels)}>
            <StatusPill tone={alarmState(x).tone}>{sinceWords(x)}</StatusPill>
            <span className="sub wrap">
              {Object.entries(x.labels)
                .map(([k, v]) => `${k} ${words(v)}`)
                .join(", ") || "no labels"}
            </span>
          </li>
        ))}
      </ul>
    </section>
  );
}

// AlarmDetail puts one alarm's graph beside what was cut short and what changed before it.
export function AlarmDetail({ api, alarms: state, route }: { api: ConsoleApi; alarms: AlarmsState; route: Route }) {
  const name = route.item ?? "";
  const window = windowOf(route.query);
  const known = state.list && answered(state.list.source);
  const mine = known ? byUrgency(state.list?.alarms.filter((a) => a.name === name) ?? []) : [];
  const alarm = mine[0];
  const [asTable, toggle] = useViewToggle();
  const graph = useAlarmGraph(api, name, window);
  const start = startMarks(mine);
  const since = start[0]?.at;
  const changes = useChangesBefore(api, since);
  const release = changes.data?.entries.find((c) => isRelease(c.action));
  const marks: Mark[] = [...(release ? [{ at: release.at, label: `${deedOf(release.action)}, ${fmtClock(release.at)}` }] : []), ...start];
  const range = graph.data?.range ?? window.read();
  const runbook = webAddress(alarm?.runbook);
  return (
    <section aria-labelledby="alarm-h" data-state={graph.data || graph.error ? "ready" : "loading"}>
      <PageHeader
        id="alarm-h"
        crumbs={[{ text: "Alarms", href: link("alarms") }, { text: name }]}
        title={name}
        headline={alarm && words(alarm.summary)}
        status={alarm && <StatusPill tone={alarmState(alarm).tone}>{sinceWords(alarm)}</StatusPill>}
      >
        {runbook && (
          <Button href={runbook} target="_blank" iconName="external" iconAlign="right" ariaLabel="Runbook (opens a new tab)">
            Runbook
          </Button>
        )}
        <Button variant="primary" href={link("logs", null, { ...range })}>
          View logs
        </Button>
      </PageHeader>
      <SourceBadge source={graph.data?.source ?? state.data?.source} />
      {state.error && <ErrorState error={state.error} staleSince={state.updatedAt} onRetry={state.refresh} />}
      {state.list && !known && <NotKnown what="The alarm's state is" source={state.list.source} />}
      {known && !alarm && !state.error && (state.list?.truncated ? (
        <EmptyState title="This alarm is not among those listed">There are more alarms than the list holds, so its state is not known.</EmptyState>
      ) : (
        <EmptyState title="Prometheus has no alarm of this name">It may have been renamed or removed. What was measured can still be there below.</EmptyState>
      ))}
      {alarm?.description && <p>{words(alarm.description)}</p>}
      <section className="panel" aria-labelledby="graph-h">
        <div className="panel-head">
          <div>
            <h2 id="graph-h">What it measures</h2>
            <p className="sub">{fmtRange(range)}</p>
          </div>
          <div className="page-header-side">
            <Updated at={graph.updatedAt} loading={graph.loading} onRefresh={graph.refresh} />
            {toggle}
            <Choice legend="Time range" options={WINDOWS} value={window.id} onChange={(id) => chooseWindow(route, id)} />
          </div>
        </div>
        <AlarmFigure poll={graph} title={name} alarm={alarm} marks={marks} asTable={asTable} />
      </section>
      <div className="two">
        <CutRequests api={api} window={window} />
        <ChangesBefore poll={changes} since={since} />
      </div>
      <Rule alarms={mine} />
      {alarm?.runbook && !runbook && <p className="footnote">Runbook: {alarm.runbook}</p>}
      <SourceLine source={graph.data?.source ?? state.data?.source} state={(graph.data ?? state.data)?.data.source} />
    </section>
  );
}
