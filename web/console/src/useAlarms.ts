import type { ConsoleApi } from "./api/client";
import { usePoll } from "./usePoll";

export const ALARMS_POLL_MS = 30000;
// Somebody who may not read alarms never asks for them.
const NEVER_MS = 24 * 3600e3;

// useAlarms is asked once for the whole console, so the menu, the bar and the page can never show different counts.
export function useAlarms(api: ConsoleApi, may: boolean) {
  const poll = usePoll((signal) => (may ? api.listAlarms(signal) : Promise.resolve(undefined)), may ? ALARMS_POLL_MS : NEVER_MS, `alarms:${may}`);
  const list = poll.data?.data;
  // A count from an answer that could not be renewed, or from a source that did not speak, would be read as the count now.
  const known = list?.source.state === "answered" && !poll.error;
  const firing = known ? list.alarms.filter((a) => a.state === "firing").length : undefined;
  // The firing ones come first, so a list that was cut within them holds only some of them.
  const more = known && list.truncated && firing === list.alarms.length;
  return { ...poll, list, firing, firingText: firing === undefined ? undefined : `${firing}${more ? "+" : ""}` };
}

export type Alarms = ReturnType<typeof useAlarms>;
