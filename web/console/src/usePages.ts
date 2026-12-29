import { useState } from "react";
import type { Page, Sourced } from "./api/types";
import { usePoll, type PollState } from "./usePoll";

export interface Pages<T> extends PollState<Sourced<Page<T>>> {
  refresh: () => void;
  // Undefined when there is no page that way.
  newer: (() => void) | undefined;
  older: (() => void) | undefined;
}

// usePages reads a log that grows at its top, one page at a time.
// The newest page follows the log; an older one starts at a fixed place, so new entries never move its rows.
export function usePages<T>(
  load: (before: number | undefined, signal: AbortSignal) => Promise<Sourced<Page<T>>>,
  interval: number,
  key: string,
): Pages<T> {
  // Where each page after the newest starts, so that Newer goes back the way Older came.
  const [starts, setStarts] = useState<number[]>([]);
  const before = starts[starts.length - 1];
  const poll = usePoll((signal) => load(before, signal), interval, `${key}-${before ?? "newest"}`);
  const next = poll.data?.data.next ?? null;
  return {
    ...poll,
    newer: starts.length > 0 ? () => setStarts(starts.slice(0, -1)) : undefined,
    older: next !== null ? () => setStarts([...starts, next]) : undefined,
  };
}
