import type { Tone } from "./components/common";
import type { Alarm } from "./api/types";
import { fmtShortWhen } from "./time";

const STATE: Record<string, { label: string; tone: Tone; rank: number }> = {
  firing: { label: "In alarm", tone: "bad", rank: 0 },
  pending: { label: "Pending", tone: "warn", rank: 1 },
  unknown: { label: "Not known", tone: "warn", rank: 2 },
  inactive: { label: "Not in alarm", tone: "ok", rank: 3 },
};

export const alarmState = (a: Alarm) => STATE[a.state] ?? { label: a.state, tone: "neutral" as Tone, rank: 2 };

const SEVERITY = ["critical", "warning"];
const severityRank = (a: Alarm) => (SEVERITY.includes(a.severity) ? SEVERITY.indexOf(a.severity) : SEVERITY.length);

// byUrgency puts first what needs somebody now: firing before pending, critical before the rest, then the longest standing.
export function byUrgency(alarms: Alarm[]): Alarm[] {
  return [...alarms].sort(
    (a, b) =>
      alarmState(a).rank - alarmState(b).rank ||
      severityRank(a) - severityRank(b) ||
      (a.since ?? "9").localeCompare(b.since ?? "9") ||
      a.name.localeCompare(b.name),
  );
}

// words fills in what only an active alarm has: a rule that is not active keeps its text as it was written.
export const words = (text: string): string => text.replace(/\{\{\s*\$labels\.(\w+)\s*\}\}/g, "($1)");

export function sinceWords(a: Alarm): string {
  const { label } = alarmState(a);
  return a.since ? `${label} since ${fmtShortWhen(a.since)} UTC` : label;
}

// webAddress lets only a web page be opened, because the address comes from an alerting rule and not from the console.
export function webAddress(url: string | undefined): string | undefined {
  return url && /^https?:\/\//i.test(url) ? url : undefined;
}
