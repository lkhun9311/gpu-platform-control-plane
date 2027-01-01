import Button from "@cloudscape-design/components/button";
import { useRef, type ReactNode } from "react";
import type { Pages } from "../usePages";

// PagedLog puts the way to newer and older entries under one page of a log.
// describe names what a loaded page holds, such as "Entries 41 to 90".
export function PagedLog<T>({
  log,
  label,
  describe,
  children,
}: {
  log: Pages<T>;
  label: string;
  describe: (entries: T[]) => string;
  children: ReactNode;
}) {
  const region = useRef<HTMLDivElement>(null);
  const entries = log.data?.data.entries;
  const go = (turn: (() => void) | undefined) => () => {
    turn?.();
    // The button pressed may be disabled on the page it leads to, and a disabled button drops the focus.
    region.current?.focus();
  };
  return (
    <>
      <div ref={region} tabIndex={-1} role="region" aria-label={label} className="stack">
        {children}
      </div>
      {/* An older page keeps its buttons while it loads or fails, or there would be no way back from it. */}
      {(log.newer || (entries?.length ?? 0) > 0) && (
        <div className="pager" role="group" aria-label="Pages">
          <Button iconName="angle-left" disabled={!log.newer} onClick={go(log.newer)}>
            Newer
          </Button>
          <span role="status">{entries ? describe(entries) : log.error ? "This page did not load" : "Loading"}</span>
          <Button iconName="angle-right" iconAlign="right" disabled={!log.older} onClick={go(log.older)}>
            Older
          </Button>
        </div>
      )}
    </>
  );
}
