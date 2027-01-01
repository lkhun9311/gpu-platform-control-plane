import { deedOf } from "../audit-words";
import { fmtClock, fmtShortWhen, fmtSpan } from "../time";

export interface Change {
  id: number | string;
  at: string;
  action: string;
  target: string | null;
  who?: string;
}

// ChangeList shows changes newest first.
// With until it says how long before that moment each one was, and it never says that one caused it.
export function ChangeList({ changes, until, label, withDay }: { changes: Change[]; until?: string; label: string; withDay?: boolean }) {
  return (
    <ol className="change-list" aria-label={label}>
      {changes.map((c) => (
        <li key={c.id}>
          <time dateTime={c.at}>{withDay ? fmtShortWhen(c.at) : fmtClock(c.at)}</time>
          <span className="wrap">
            <b>{deedOf(c.action)}</b> {c.target ?? ""}
          </span>
          <span className="sub">{until === undefined ? c.who : Date.parse(c.at) > Date.parse(until) ? "while it ran" : `${fmtSpan(Date.parse(until) - Date.parse(c.at))} before`}</span>
        </li>
      ))}
    </ol>
  );
}

export const LOOK_FIRST = "A change close to it is a place to look first. It is not proof of the cause.";
