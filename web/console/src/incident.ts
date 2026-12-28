import type { Incident } from "./api/types";

// The report's timeline is text, in which every value is quoted by Go's strconv.Quote.
// Only what is needed to draw it is read here, and a line of another shape is shown whole.

export interface Step {
  at: number;
  kind: string;
  name: string;
  // How long it took, for a span of the trace.
  ms: number | null;
  bad: boolean;
  text: string;
}

const QUOTED = /^"((?:[^"\\]|\\.)*)"/;

const KIND: Record<string, string> = { log: "Log", around: "Near it", trace: "Trace", usage: "Usage", invoice: "Invoice" };

export function stepOf(e: NonNullable<Incident["timeline"]>[number]): Step {
  const source = e.source.split(" ")[0] ?? e.source;
  const took = /^"(?:[^"\\]|\\.)*" took (\d+)ms/.exec(e.text);
  const quoted = QUOTED.exec(e.text)?.[1];
  const name = source === "usage" ? "Usage row written" : source === "invoice" ? "Invoice line" : (quoted ?? e.text);
  return {
    at: Date.parse(e.at),
    kind: KIND[source] ?? e.source,
    name,
    ms: source === "trace" && took ? Number(took[1]) : null,
    bad: source === "invoice" || source === "around" ? false : / error="true"|cut_short="[^"]|cut short by "[^"]/.test(e.text),
    text: e.text,
  };
}

export interface Scale {
  from: number;
  ms: number;
}

// scaleOf spans the request itself.
// Lines written near it and the invoice's window can lie minutes away, and on one scale with them the request would be a single dot.
export function scaleOf(steps: Step[]): Scale | undefined {
  const own = steps.filter((s) => s.kind !== "Near it" && s.kind !== "Invoice" && Number.isFinite(s.at));
  if (own.length === 0) return undefined;
  const from = Math.min(...own.map((s) => s.at));
  const to = Math.max(...own.map((s) => s.at + (s.ms ?? 0)));
  return { from, ms: Math.max(to - from, 1) };
}

const CUT: Record<string, string> = {
  upstream_aborted: "The model server stopped after the answer had started.",
  idle_timeout: "The model server went silent in the middle of the answer.",
  client_gone: "The client went away before the answer was whole.",
  inflight_lease_lost: "The gateway ended the answer, because it could no longer count it within the tenant's limit.",
};

const sentence = (s: string) => {
  const t = s.charAt(0).toUpperCase() + s.slice(1);
  return /[.!?]$/.test(t) ? t : `${t}.`;
};

// endOf puts why a handling ended in words, with the report's own words beside it.
export function endOf(cause: string): { words: string; detail: string | null; cut: boolean; fault: boolean } {
  const code = /cut short by: "([^"]*)"/.exec(cause)?.[1];
  if (code === undefined) return { words: sentence(cause || "not known"), detail: null, cut: false, fault: false };
  return { words: CUT[code] ?? "It was cut short after the answer had started.", detail: sentence(cause), cut: true, fault: code !== "client_gone" };
}

const VERDICT: Record<string, string> = { charged: "Charged", "not charged": "Not charged", unknown: "Not known", "no verdict": "No single answer" };

export const chargeOf = (verdict: string): string => VERDICT[verdict] ?? sentence(verdict);
export const asSentence = sentence;
