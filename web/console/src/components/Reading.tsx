import type { ReactNode } from "react";
import type { Sources } from "../api/compute-types";
import type { Sourced } from "../api/types";
import { fmtShortWhen } from "../time";
import type { PollState } from "../usePoll";
import { ErrorState, LoadingState, NotKnown, PageHeader, SourceBadge, SourceLine, Updated, answered, fmtInt, type Crumb } from "./common";

const SOURCE_NAMES: Record<string, string> = {
  nodes: "The nodes are",
  nodeHealth: "The health of the nodes is",
  pods: "Which GPUs are held is",
  quotaPolicies: "Whose namespace is whose is",
  clusterQueues: "The shared queues are",
  localQueues: "The queues of the namespaces are",
  workloads: "What waits is",
  trainingJobs: "The training jobs are",
  resourceQuotas: "What the namespaces use is",
  recoveryTests: "The recovery tests are",
  deployment: "This deployment is",
};

// Missing names each source that did not answer, so that a dash on the page has its reason beside it.
export function Missing({ sources }: { sources: Sources | undefined }) {
  return (
    <>
      {Object.entries(sources ?? {})
        .filter(([, s]) => !answered(s))
        .map(([name, s]) => (
          // The server puts the source's key before its reason, and the title has said it in words already.
          <NotKnown key={name} what={SOURCE_NAMES[name] ?? `${name} is`} source={{ ...s, detail: s.detail?.replace(`${name}: `, "") }} />
        ))}
    </>
  );
}

type Poll<T> = PollState<Sourced<T>> & { refresh: () => void };

// Reading is the frame of a page that shows one answer: its title, how fresh it is, and what stands there while there is no answer.
export function Reading<T>({
  id,
  title,
  headline,
  crumbs,
  status,
  side,
  poll,
  tiles,
  children,
}: {
  id: string;
  title: string;
  headline?: ReactNode;
  crumbs?: Crumb[];
  status?: ReactNode;
  side?: ReactNode;
  poll: Poll<T>;
  tiles?: number;
  // at is when the answer came, which is what "for 12 minutes" on the page is counted to.
  children: (data: T, at: Date) => ReactNode;
}) {
  const data = poll.data?.data;
  return (
    <section aria-labelledby={id} data-state={data === undefined ? "loading" : "ready"}>
      <PageHeader id={id} title={title} headline={headline} crumbs={crumbs} status={status}>
        {side}
        <Updated at={poll.updatedAt} loading={poll.loading} onRefresh={poll.refresh} />
      </PageHeader>
      <SourceBadge source={poll.data?.source} />
      {poll.error && <ErrorState error={poll.error} staleSince={poll.updatedAt} onRetry={poll.refresh} />}
      {data === undefined && poll.loading && <LoadingState label={`Loading ${title.toLowerCase()}`} tiles={tiles} />}
      {data !== undefined && poll.updatedAt && children(data, poll.updatedAt)}
      <SourceLine source={poll.data?.source} />
    </section>
  );
}

export function Cut({ when, what }: { when: boolean; what: string }) {
  return when ? <p className="footnote">There are more {what} than one answer holds, so this is not all of them and no total is given.</p> : null;
}

// restOf is what a tile says when it has nothing to warn of; a list that was cut has not shown that there is nothing.
export const restOf = (cut: boolean, calm: string): string => (cut ? "the rest is not in this answer" : calm);

// sumAll is null when one part is not known or the list was cut, because the rest would pass for the whole.
export function sumAll<T>(rows: T[], f: (row: T) => number | null, cut = false): number | null {
  return cut ? null : rows.reduce<number | null>((a, r) => {
    const v = f(r);
    return a === null || v === null ? null : a + v;
  }, 0);
}

export const orDash = (n: number | null | undefined): string => (n === null || n === undefined ? "—" : fmtInt(n));

export const whenOr = (at: string | null | undefined, none = "—"): string => (at ? `${fmtShortWhen(at)} UTC` : none);
