import { useId, useState } from "react";
import { ApiError, type ConsoleApi } from "../api/client";
import type { Alarm, AlarmGraph, GraphPart, GraphSeries } from "../api/types";
import { fmtClock, fmtRange, fmtSpan } from "../time";
import { usePoll } from "../usePoll";
import type { Window } from "../window";
import { EmptyState, ErrorState, Limit, LoadingState, NotKnown, answered } from "./common";
import { LineGraph, SeriesTable, type Mark } from "./LineGraph";

export const GRAPH_POLL_MS = 60000;

// useAlarmGraph loads the graph the server drew for an alarm, with the range it was asked for.
export function useAlarmGraph(api: ConsoleApi, name: string, window: Window) {
  return usePoll(
    async (signal) => {
      const range = window.read();
      return { range, ...(await api.getAlarmGraph(name, range, signal)) };
    },
    GRAPH_POLL_MS,
    `graph:${name}:${window.key}`,
  );
}

export type AlarmGraphPoll = ReturnType<typeof useAlarmGraph>;

export function startMarks(alarms: Alarm[]): Mark[] {
  // Several series of one alarm can fire at different times, and the first of them is when it began.
  const since = alarms.filter((a) => a.state === "firing" && a.since).map((a) => a.since as string).sort()[0];
  return since ? [{ at: since, label: `Alarm, ${fmtClock(since)}` }] : [];
}

const labelled = (labels: Record<string, string>) => Object.entries(labels).sort(([a], [b]) => a.localeCompare(b));

export interface Subject {
  // The labels in words, such as "model a, namespace b".
  name: string;
  labels: Record<string, string>;
  series: GraphSeries[];
}

// subjectsOf puts the windows of one model together, because the lines of every model at once could not be told apart.
export function subjectsOf(series: GraphSeries[]): Subject[] {
  const out = new Map<string, Subject>();
  for (const s of series) {
    const name = labelled(s.labels)
      .map(([k, v]) => `${k} ${v}`)
      .join(", ");
    const subject = out.get(name) ?? { name, labels: s.labels, series: [] };
    // The server puts the labels into the name when it has several, and here the choice says them.
    const said = `, ${name}`;
    subject.series.push(name && s.name.endsWith(said) ? { ...s, name: s.name.slice(0, -said.length) } : s);
    out.set(name, subject);
  }
  return [...out.values()];
}

// partsOf is the causes of one subject's first line, and undefined when that line has none.
export function partsOf(graph: AlarmGraph, subject: Subject): GraphPart[] | undefined {
  if (!graph.parts || subject.series[0]?.name !== graph.parts.of) return undefined;
  const same = (p: GraphPart) => JSON.stringify(labelled(p.labels)) === JSON.stringify(labelled(subject.labels));
  return graph.parts.series.filter((p) => same(p) && p.points.some(([, v]) => v !== null));
}

// about is the subject an alarm is about: the one with the most of its labels.
function about(subjects: Subject[], alarm: Alarm | undefined): Subject | undefined {
  const same = (s: Subject) => Object.entries(s.labels).filter(([k, v]) => alarm?.labels[k] === v).length;
  return subjects.reduce<Subject | undefined>((best, s) => (!best || same(s) > same(best) ? s : best), undefined);
}

export function AlarmFigure({ poll, title, alarm, marks, asTable, height }: { poll: AlarmGraphPoll; title: string; alarm: Alarm | undefined; marks: Mark[]; asTable?: boolean; height?: number }) {
  const [picked, setPicked] = useState<string>();
  const id = useId();
  if (poll.error instanceof ApiError && poll.error.status === 404 && !poll.data)
    return <EmptyState title="This alarm has no graph">The console has no measure to draw for it. Its state and its rule are still shown.</EmptyState>;
  const data = poll.data;
  if (!data)
    return (
      <>
        {poll.error && <ErrorState error={poll.error} onRetry={poll.refresh} />}
        {poll.loading && <LoadingState label="Loading the graph" tiles={0} />}
      </>
    );
  const { data: graph, range } = data;
  const subjects = subjectsOf(graph.series.filter((s) => s.points.some(([, v]) => v !== null)));
  const subject = subjects.find((s) => s.name === picked) ?? about(subjects, alarm);
  const inside = (m: Mark) => Date.parse(m.at) >= range.from.getTime() && Date.parse(m.at) <= range.to.getTime();
  return (
    <>
      {poll.error && <ErrorState error={poll.error} staleSince={poll.updatedAt} onRetry={poll.refresh} />}
      {!answered(graph.source) && <NotKnown what="The graph is" source={graph.source} />}
      {answered(graph.source) && !subject && (
        <EmptyState title="No value in this window">Prometheus answered and holds no value for {fmtRange(range)}. That is not the same as zero.</EmptyState>
      )}
      {answered(graph.source) && subject && (
        <>
          {subjects.length > 1 && (
            <p className="subject">
              <label htmlFor={id}>Shown for</label>
              <select id={id} value={subject.name} onChange={(e) => setPicked(e.target.value)}>
                {subjects.map((s) => (
                  <option key={s.name}>{s.name}</option>
                ))}
              </select>
            </p>
          )}
          {asTable ? (
            <SeriesTable title={title} series={subject.series} parts={partsOf(graph, subject)} unit={graph.unit} limit={graph.limit} />
          ) : (
            <LineGraph title={title} series={subject.series} parts={partsOf(graph, subject)} partsMissing={graph.parts?.source.detail} unit={graph.unit} limit={graph.limit} range={range} marks={marks.filter(inside)} height={height} />
          )}
          {/* On Home the graph is only a glance, and its rule is one press away. */}
          {height === undefined && (
            <p className="footnote">
              {graph.condition} Each point is the highest value of the {fmtSpan(graph.stepSeconds * 1000)} before it.
            </p>
          )}
          {graph.truncated && <p className="footnote">There are more lines than the console shows. Those with the lowest peaks are left out.</p>}
          <Limit source={graph.source} />
        </>
      )}
    </>
  );
}
