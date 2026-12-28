import type { Tone } from "./components/common";

const OUTCOME: Record<string, { label: string; tone: Tone }> = {
  // Not "complete", because an engine's error can follow a 200 and only the ledger knows it.
  ended: { label: "Ended", tone: "neutral" },
  cut: { label: "Cut short", tone: "bad" },
  failed: { label: "Failed", tone: "bad" },
  refused: { label: "Refused", tone: "neutral" },
};

const CAUSE: Record<string, string> = {
  upstream_aborted: "model server stopped",
  idle_timeout: "model server went silent",
  inflight_lease_lost: "limit no longer held",
  client_gone: "client left",
};

// outcomeOf says how a request ended.
// A client that left ended its own request, so that is no fault and is not red.
export function outcomeOf(outcome: string, cause?: string): { label: string; tone: Tone; cause: string | undefined } {
  const known = OUTCOME[outcome] ?? { label: outcome.replaceAll("_", " ") || "Not known", tone: "neutral" as Tone };
  return { ...known, tone: cause === "client_gone" ? "neutral" : known.tone, cause: cause ? (CAUSE[cause] ?? cause) : undefined };
}

export const fmtMs = (ms: number | null | undefined): string => (ms === null || ms === undefined ? "—" : `${ms.toLocaleString("en-US")}ms`);

// isHashed says that the gateway kept only the hash of an ID, and the server refuses a report for that.
export const isHashed = (id: string): boolean => /^sha256:[0-9a-f]{64}$/.test(id);

// ID_SHOWN is enough of an ID to tell rows apart; the link and its title carry the whole of it.
const ID_SHOWN = 16;
export const shortId = (id: string): string => (id.length > ID_SHOWN + 1 ? `${id.slice(0, ID_SHOWN)}…` : id);
