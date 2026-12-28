import Button from "@cloudscape-design/components/button";
import type { ReactNode } from "react";
import type { ConsoleApi } from "../api/client";
import type { Incident } from "../api/types";
import { deedOf } from "../audit-words";
import { ChangeList, LOOK_FIRST } from "../components/ChangeList";
import { CopyButton, EmptyState, ErrorState, LoadingState, PageHeader, SourceBadge, SourceLine, StatusPill, Updated, answered, useViewToggle } from "../components/common";
import { Waterfall } from "../components/Waterfall";
import { asSentence, chargeOf, endOf, scaleOf, stepOf, type Step } from "../incident";
import { fmtMs } from "../request-words";
import { link, type Route } from "../route";
import { fmtClock, fmtMillis, fmtSpan, fmtWhen } from "../time";
import { usePoll } from "../usePoll";

// A report is read once and again on asking, because each one makes the server ask five sources.
const ON_ASKING_MS = 24 * 3600e3;
const AROUND_MS = 5 * 60e3;

const SOURCES = [
  ["logs", "Logs"],
  ["trace", "Trace"],
  ["usage", "Usage"],
  ["invoice", "Invoice"],
  ["logs around it", "Lines near it"],
] as const;

function SourceStates({ report }: { report: Incident }) {
  const known = SOURCES.flatMap(([key, label]) => {
    const s = report.sources[key];
    return s ? [{ label, ...s }] : [];
  });
  const silent = known.filter((s) => s.reason);
  return (
    <>
      <ul className="sources" aria-label="Sources">
        {known.map((s) => (
          <li key={s.label}>
            <StatusPill tone={s.state === "answered" ? "ok" : s.state === "missing" ? "warn" : "neutral"}>
              {s.label}
              {s.state === "missing" ? ": did not answer" : s.state === "empty" ? ": holds nothing" : ""}
            </StatusPill>
          </li>
        ))}
      </ul>
      {silent.length > 0 && (
        <ul className="sub reasons">
          {silent.map((s) => (
            <li key={s.label} className="wrap">
              {s.label}: {s.reason}
            </li>
          ))}
        </ul>
      )}
    </>
  );
}

function Answer({ question, big, children }: { question: string; big: string; children?: ReactNode }) {
  return (
    <section className="panel answer">
      <h2>{question}</h2>
      <p className="big">{big}</p>
      {children}
    </section>
  );
}

// beside says where a change lies, because one made while the request ran matters most.
const beside = (start: number, at: string) => (Date.parse(at) >= start ? "while it ran" : `${fmtSpan(start - Date.parse(at))} earlier`);

function Before({ report, start }: { report: Incident; start: number }) {
  const changes = report.changes;
  const entries = [...(changes?.entries ?? [])].sort((a, b) => Date.parse(b.at) - Date.parse(a.at));
  const last = entries[0];
  if (!changes || !answered(changes.source))
    return (
      <Answer question="What changed before it?" big="Not known">
        <p>The audit log did not answer{changes?.source.detail ? `: ${changes.source.detail}` : "."}</p>
      </Answer>
    );
  if (!last)
    return (
      <Answer question="What changed before it?" big="No recorded change">
        <p>The audit log holds none from an hour before it to its end.</p>
      </Answer>
    );
  return (
    <Answer question="What changed before it?" big={`${deedOf(last.action)}: ${last.targetId}`}>
      <p>
        At {fmtClock(last.at)} UTC{Number.isFinite(start) ? `, ${beside(start, last.at)}` : ""}. {LOOK_FIRST}
      </p>
    </Answer>
  );
}

function Report({ report }: { report: Incident }) {
  const [asTable, toggle] = useViewToggle();
  const steps = (report.timeline ?? []).map(stepOf);
  const scale = scaleOf(steps);
  const handlings = report.handlings ?? [];
  const only = handlings.length === 1 ? handlings[0] : undefined;
  const end = only && endOf(only.cause);
  const limits = [...(report.ledgerGaps ?? []).map((g) => `The usage ledger has a gap: ${g}`), ...(report.leftOut ?? []), ...(report.truncated ? ["the timeline is longer than what is shown here"] : []), ...(report.changes?.truncated ? ["older changes of that hour were not read"] : [])].map(asSentence);
  const changes = report.changes?.entries ?? [];
  const start = scale?.from ?? NaN;
  return (
    <>
      <div className="answers">
        <Answer question="Why did it end?" big={end ? end.words : handlings.length > 1 ? `${handlings.length} requests carry this ID` : "Not known"}>
          {end?.detail && <p>{end.detail}</p>}
          {handlings.length > 1 && <p>Each ended in its own way. They are listed below.</p>}
          {handlings.length === 0 && <p>No source that answered holds a request with this ID. That does not show that there was none.</p>}
        </Answer>
        <Answer question="Was it charged?" big={chargeOf(report.verdict)}>
          <p>{asSentence(only ? only.why : report.why)}</p>
        </Answer>
        <Before report={report} start={start} />
      </div>
      {handlings.length > 1 && (
        <section className="panel" aria-labelledby="handlings-h">
          <div className="panel-head">
            <h2 id="handlings-h">Requests with this ID</h2>
          </div>
          <div className="table-wrap">
            <table>
              <caption className="visually-hidden">Every handling of this request ID</caption>
              <thead>
                <tr>
                  <th scope="col">Entry</th>
                  <th scope="col">Tenant</th>
                  <th scope="col">Why it ended</th>
                  <th scope="col">Charged</th>
                </tr>
              </thead>
              <tbody>
                {handlings.map((h) => (
                  <tr key={h.entryId}>
                    <th scope="row">
                      <a className="mono" href={link("requests", report.requestId, { tenant: h.tenant, entryId: h.entryId })}>
                        {h.entryId}
                      </a>
                    </th>
                    <td>{h.tenant || "—"}</td>
                    <td>{endOf(h.cause).words}</td>
                    <td>
                      {chargeOf(h.verdict)}
                      <div className="sub">{asSentence(h.why)}</div>
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        </section>
      )}
      <section className="panel" aria-labelledby="happened-h">
        <div className="panel-head">
          <h2 id="happened-h">What happened</h2>
          <SourceStates report={report} />
          {steps.length > 0 && toggle}
        </div>
        {steps.length === 0 && <EmptyState title="Nothing to show">No source that answered holds a line, a span or a row of this request.</EmptyState>}
        {steps.length > 0 &&
          (asTable || !scale ? (
            <div className="table-wrap">
              <table>
                <caption className="visually-hidden">What happened, in order</caption>
                <thead>
                  <tr>
                    <th scope="col">Time, UTC</th>
                    <th scope="col">Source</th>
                    <th scope="col">What was written</th>
                  </tr>
                </thead>
                <tbody>
                  {steps.map((s, i) => (
                    <tr key={i}>
                      <td className="nowrap">{s.at > 0 ? fmtMillis(s.at) : "—"}</td>
                      <td className="nowrap">{s.kind}</td>
                      <td className="mono">{s.text}</td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          ) : (
            <Waterfall steps={steps} scale={scale} />
          ))}
      </section>
      {(changes.length > 1 || limits.length > 0) && (
        <div className="two">
          {changes.length > 1 && (
            <section className="panel" aria-labelledby="changes-h">
              <div className="panel-head">
                <h2 id="changes-h">Changes from an hour before it to its end</h2>
                <a href={link("audit")}>Audit log</a>
              </div>
              <ChangeList
                label="Changes around the request, newest first"
                until={Number.isFinite(start) ? new Date(start).toISOString() : undefined}
                changes={[...changes].sort((a, b) => Date.parse(b.at) - Date.parse(a.at)).map((c) => ({ id: c.id, at: c.at, action: c.action, target: c.targetId, who: c.actor }))}
              />
            </section>
          )}
          {limits.length > 0 && (
            <section className="panel" aria-labelledby="limits-h">
              <div className="panel-head">
                <h2 id="limits-h">What this does not rest on</h2>
              </div>
              <ul className="reasons">
                {limits.map((l) => (
                  <li key={l} className="wrap">
                    {l}
                  </li>
                ))}
              </ul>
            </section>
          )}
        </div>
      )}
    </>
  );
}

// RequestDetail explains one request from what every source still holds of it.
export function RequestDetail({ api, route }: { api: ConsoleApi; route: Route }) {
  const requestId = route.item ?? "";
  const tenant = route.query.get("tenant") ?? undefined;
  const entryId = route.query.get("entryId") ?? undefined;
  const poll = usePoll((signal) => api.explainRequest({ requestId, tenant, entryId }, signal), ON_ASKING_MS, `request:${requestId}:${tenant}:${entryId}`);
  const report = poll.data?.data;
  const steps = (report?.timeline ?? []).map(stepOf);
  const scale = scaleOf(steps);
  const only = report?.handlings?.length === 1 ? report.handlings[0] : undefined;
  const end = only && endOf(only.cause);
  // The longest span is the whole request; two can begin in the same instant, so the first need not be it.
  const whole = steps.reduce<Step | undefined>((a, s) => (s.ms !== null && s.ms > (a?.ms ?? -1) ? s : a), undefined);
  const of = only?.tenant || report?.tenant;
  return (
    <section aria-labelledby="request-h" data-state={report ? "ready" : "loading"}>
      <PageHeader
        id="request-h"
        crumbs={[{ text: "Requests", href: link("requests") }, { text: "Request" }]}
        title={requestId}
        headline={scale ? `${of ? `Sent by tenant ${of}, first` : "First"} seen at ${fmtWhen(scale.from)}.` : "What the platform still knows of this request."}
        status={end?.cut && <StatusPill tone={end.fault ? "bad" : "neutral"}>Cut short{whole ? ` after ${fmtMs(whole.ms)}` : ""}</StatusPill>}
      >
        <Updated at={poll.updatedAt} loading={poll.loading} onRefresh={poll.refresh} />
        {report && <CopyButton text={() => JSON.stringify(report, null, 2)}>Copy report</CopyButton>}
        <Button
          variant="primary"
          href={link("logs", null, {
            requestId,
            tenant: of,
            ...(scale ? { from: new Date(scale.from - AROUND_MS), to: new Date(scale.from + scale.ms + AROUND_MS) } : {}),
          })}
        >
          View logs
        </Button>
      </PageHeader>
      <SourceBadge source={poll.data?.source} />
      {poll.error && <ErrorState error={poll.error} staleSince={poll.updatedAt} onRetry={poll.refresh} />}
      {!report && poll.loading && <LoadingState label="Asking every source about this request" tiles={3} />}
      {report && <Report report={report} />}
      <SourceLine source={poll.data?.source} />
    </section>
  );
}
