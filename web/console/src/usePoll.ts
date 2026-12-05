import { useEffect, useRef, useState } from "react";

export interface PollState<T> {
  // The last successful result, kept through later failures so an operator still sees what was last measured.
  data: T | undefined;
  error: Error | undefined;
  loading: boolean;
  updatedAt: Date | undefined;
}

// Interval is a fixed delay, or a function of the last successful result.
// The function form lets a screen poll faster while a rollout is in flight, decided from the very result that showed the rollout.
export type Interval<T> = number | ((last: T | undefined) => number);

// usePoll calls load now and then again after each call settles.
// Scheduling after settlement, rather than on a fixed interval, keeps a slow source from piling up requests.
// key restarts the poll and clears the old result, because data for another window or token must not be shown as current.
export function usePoll<T>(
  load: (signal: AbortSignal) => Promise<T>,
  interval: Interval<T>,
  key: string,
): PollState<T> & { refresh: () => void } {
  const empty: PollState<T> = { data: undefined, error: undefined, loading: true, updatedAt: undefined };
  const [state, setState] = useState<PollState<T>>(empty);
  const [stateKey, setStateKey] = useState(key);
  const [tick, setTick] = useState(0);
  const loadRef = useRef(load);
  const intervalRef = useRef(interval);
  useEffect(() => {
    loadRef.current = load;
    intervalRef.current = interval;
  });

  // Reset during render rather than in an effect, so not one frame shows the previous key's data.
  if (stateKey !== key) {
    setStateKey(key);
    setState(empty);
  }

  useEffect(() => {
    const ctrl = new AbortController();
    let timer: ReturnType<typeof setTimeout> | undefined;
    let last: T | undefined;
    const run = async () => {
      setState((s) => ({ ...s, loading: true }));
      try {
        const data = await loadRef.current(ctrl.signal);
        if (ctrl.signal.aborted) return;
        last = data;
        setState({ data, error: undefined, loading: false, updatedAt: new Date() });
      } catch (err) {
        if (ctrl.signal.aborted) return;
        setState((s) => ({ ...s, error: err instanceof Error ? err : new Error(String(err)), loading: false }));
      }
      const next = intervalRef.current;
      timer = setTimeout(run, typeof next === "function" ? next(last) : next);
    };
    void run();
    return () => {
      ctrl.abort();
      if (timer) clearTimeout(timer);
    };
  }, [key, tick]);

  return { ...state, refresh: () => setTick((t) => t + 1) };
}
