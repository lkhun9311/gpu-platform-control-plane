import { useEffect, useRef, useState } from "react";
import type { ConsoleApi } from "./api/client";
import type { RequestUsage } from "./api/types";

// The control API copies the gateway's ledger every few seconds, so a record is late by about that much.
// The waits are settings and not measurements; together they give up after a minute.
export const RECORD_WAITS_MS = [1000, 2000, 4000, 8000, 15000, 30000];

export type RecordState =
  | { kind: "waiting" }
  | { kind: "found"; usage: RequestUsage }
  // Not proof that the request was not counted: the copy may be behind, or its record may be lost.
  | { kind: "missing" }
  | { kind: "error"; error: Error };

// useRequestUsage asks for one request's record until the ledger's copy has it.
export function useRequestUsage(api: ConsoleApi, requestId: string): { state: RecordState; again: () => void } {
  const [state, setState] = useState<RecordState>({ kind: "waiting" });
  const [round, setRound] = useState(0);
  const apiRef = useRef(api);
  useEffect(() => {
    apiRef.current = api;
  });
  useEffect(() => {
    const ctrl = new AbortController();
    let timer: ReturnType<typeof setTimeout> | undefined;
    const ask = async (attempt: number) => {
      try {
        const { data } = await apiRef.current.getRequestUsage(requestId, ctrl.signal);
        if (ctrl.signal.aborted) return;
        if (data.records.length > 0) return setState({ kind: "found", usage: data });
        const wait = RECORD_WAITS_MS[attempt];
        if (wait === undefined) return setState({ kind: "missing" });
        timer = setTimeout(() => void ask(attempt + 1), wait);
      } catch (err) {
        if (!ctrl.signal.aborted) setState({ kind: "error", error: err instanceof Error ? err : new Error(String(err)) });
      }
    };
    void ask(0);
    return () => {
      ctrl.abort();
      if (timer) clearTimeout(timer);
    };
  }, [requestId, round]);
  const again = () => {
    setState({ kind: "waiting" });
    setRound((n) => n + 1);
  };
  return { state, again };
}
