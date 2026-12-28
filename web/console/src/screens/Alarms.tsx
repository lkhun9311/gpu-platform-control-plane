import { useState } from "react";
import type { Alarm } from "../api/types";
import { alarmState, byUrgency, words } from "../alarm-words";
import { Choice, EmptyState, ErrorState, Limit, LoadingState, NotKnown, PageHeader, SourceBadge, SourceLine, StatusPill, Updated, answered } from "../components/common";
import { link } from "../route";
import { fmtShortWhen } from "../time";
import type { Alarms as AlarmsState } from "../useAlarms";

const SHOW = [
  { id: "active", text: "Needs attention" },
  { id: "all", text: "All rules" },
] as const;

function Labels({ a }: { a: Alarm }) {
  const labels = Object.entries(a.labels).filter(([k]) => !["alertname", "severity"].includes(k));
  if (labels.length === 0) return <>—</>;
  return (
    <ul className="labels">
      {labels.map(([k, v]) => (
        <li key={k}>
          <span className="sub">{k}</span> {words(v)}
        </li>
      ))}
    </ul>
  );
}

function Table({ alarms }: { alarms: Alarm[] }) {
  return (
    <div className="panel table-wrap">
      <table>
        <caption className="visually-hidden">Alarms, the most urgent first</caption>
        <thead>
          <tr>
            <th scope="col">State</th>
            <th scope="col">Alarm</th>
            <th scope="col">Severity</th>
            <th scope="col">Since, UTC</th>
            <th scope="col">About</th>
          </tr>
        </thead>
        <tbody>
          {alarms.map((a) => {
            const { label, tone } = alarmState(a);
            return (
              <tr key={`${a.name}${JSON.stringify(a.labels)}`}>
                <td className="nowrap">
                  <StatusPill tone={tone}>{label}</StatusPill>
                </td>
                <th scope="row">
                  <a href={link("alarms", a.name)}>{a.name}</a>
                  <div className="sub">{words(a.summary)}</div>
                </th>
                <td>{a.severity || "—"}</td>
                <td className="nowrap">{a.since ? fmtShortWhen(a.since) : "—"}</td>
                <td>
                  <Labels a={a} />
                </td>
              </tr>
            );
          })}
        </tbody>
      </table>
    </div>
  );
}

// Alarms lists every alerting rule Prometheus watches, with the ones that need somebody first.
export function Alarms({ alarms: state }: { alarms: AlarmsState }) {
  const [show, setShow] = useState<(typeof SHOW)[number]["id"]>("active");
  const all = state.list && answered(state.list.source) ? byUrgency(state.list.alarms) : undefined;
  const shown = all?.filter((a) => show === "all" || a.state !== "inactive");
  const firing = all?.filter((a) => a.state === "firing").length ?? 0;
  const pending = all?.filter((a) => a.state === "pending").length ?? 0;
  return (
    <section aria-labelledby="alarms-h" data-state={state.list ? "ready" : "loading"}>
      <PageHeader
        id="alarms-h"
        title="Alarms"
        headline={all && !state.error ? `${firing} firing and ${pending} pending, of ${all.length} listed.` : "What Prometheus watches and what needs somebody now."}
      >
        <Choice legend="Show" options={SHOW} value={show} onChange={setShow} />
        <Updated at={state.updatedAt} loading={state.loading} onRefresh={state.refresh} />
      </PageHeader>
      <SourceBadge source={state.data?.source} />
      {state.error && <ErrorState error={state.error} staleSince={state.updatedAt} onRetry={state.refresh} />}
      {!state.list && state.loading && <LoadingState label="Loading the alarms" tiles={0} />}
      {state.list && !answered(state.list.source) && <NotKnown what="Alarms are" source={state.list.source} />}
      {all?.length === 0 && <EmptyState title="No alarm is set up">Prometheus answered and has no alerting rule, so nothing here can warn anybody.</EmptyState>}
      {all !== undefined && all.length > 0 && shown?.length === 0 && (
        <EmptyState title="Nothing needs attention">No alarm is firing or pending, and every rule could be evaluated.</EmptyState>
      )}
      {shown !== undefined && shown.length > 0 && <Table alarms={shown} />}
      {state.list?.truncated && <p className="footnote">There are more alarms than the {all?.length} listed here.</p>}
      <Limit source={state.list?.source} />
      <SourceLine source={state.data?.source} state={state.data?.data.source} />
    </section>
  );
}
