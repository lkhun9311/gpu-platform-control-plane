import type { ConsoleApi } from "./api/client";
import type { AuditEvent } from "./api/types";
import type { Range } from "./time";

const MOST_PAGES = 5;

export interface Changes {
  entries: AuditEvent[];
  // False when the log was not read back to the start of the range, so there can be more changes than these.
  whole: boolean;
}

// changesIn reads the audit log backwards from its newest entry, because the log has no way to ask for a time.
export async function changesIn(api: ConsoleApi, range: Range, signal?: AbortSignal): Promise<Changes> {
  const from = range.from.getTime();
  const to = range.to.getTime();
  const entries: AuditEvent[] = [];
  let before: number | undefined;
  for (let page = 0; page < MOST_PAGES; page++) {
    const { data } = await api.listAuditEvents(before, signal);
    entries.push(...data.entries.filter((e) => Date.parse(e.at) >= from && Date.parse(e.at) <= to));
    const oldest = data.entries.at(-1);
    if (data.next === null || (oldest && Date.parse(oldest.at) < from)) return { entries, whole: true };
    before = data.next;
  }
  return { entries, whole: false };
}
