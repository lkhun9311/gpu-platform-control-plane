import type { ConsoleApi } from "../api/client";
import type { Deployment } from "../api/types";
import {
  EmptyState,
  ErrorState,
  KpiRow,
  LoadingState,
  PageHeader,
  SourceBadge,
  SourceLine,
  StatusPill,
  Term,
  Updated,
  type Tone,
} from "../components/common";
import { link } from "../route";
import { fmtShortWhen } from "../time";
import { usePoll } from "../usePoll";

// A rollout is watched closely and a settled fleet loosely, so an operator sees a replica come Ready within seconds without the console hammering the apiserver the rest of the time.
export const ROLLOUT_POLL_MS = 3000;
export const SETTLED_POLL_MS = 15000;

export type RolloutState = "not-observed" | "rolling-out" | "degraded" | "ready" | "pending";

// rolloutState reads the controller's own verdict and only adds what the phase cannot say.
// A generation the controller has not observed yet means the phase on screen describes the previous spec.
export function rolloutState(d: Deployment): RolloutState {
  if (d.observedGeneration < d.generation) return "not-observed";
  if (d.phase === "Degraded") return "degraded";
  // Pending is the controller's word for no replica ready yet, which the replica deficit below would otherwise relabel as a rollout.
  if (d.phase === "Pending") return "pending";
  if (d.phase === "Progressing") return "rolling-out";
  if (d.desiredReplicas !== null && d.readyReplicas < d.desiredReplicas) return "rolling-out";
  if (d.phase === "Ready") return "ready";
  return "pending";
}

const STATE: Record<RolloutState, { label: string; tone: Tone }> = {
  "not-observed": { label: "Change not yet picked up", tone: "progress" },
  "rolling-out": { label: "Rolling out", tone: "progress" },
  degraded: { label: "Degraded", tone: "bad" },
  ready: { label: "Ready", tone: "ok" },
  pending: { label: "Pending", tone: "neutral" },
};

function available(d: Deployment) {
  return d.conditions.find((c) => c.type === "Available");
}

function Replicas({ d }: { d: Deployment }) {
  if (d.desiredReplicas === null) {
    return (
      <>
        <span className="num-strong">{d.readyReplicas}</span> ready
        <div className="sub">target set by an autoscaler</div>
      </>
    );
  }
  return (
    <>
      <span className="num-strong">
        {d.readyReplicas} / {d.desiredReplicas}
      </span>
      <progress max={Math.max(d.desiredReplicas, 1)} value={d.readyReplicas} aria-label={`${d.name} ready replicas`} />
    </>
  );
}

function Engine({ d }: { d: Deployment }) {
  if (!d.engineProfile && !d.routingPolicy) return <>—</>;
  return (
    <>
      {d.engineProfile && <div className="mono">{d.engineProfile}</div>}
      <div className="sub">
        {d.engineProfile?.includes("prefix-cache") && (
          <>
            <Term k="prefixCache" /> on{d.routingPolicy ? ", " : ""}
          </>
        )}
        {d.routingPolicy === "PrefixAffinity" ? (
          <>
            routed by <Term k="prefixAffinity" />
          </>
        ) : (
          d.routingPolicy && `routed by ${d.routingPolicy}`
        )}
      </div>
    </>
  );
}

function Row({ d, detail }: { d: Deployment; detail: boolean }) {
  const state = STATE[rolloutState(d)];
  const cond = available(d);
  return (
    <tr role="row">
      <th scope="row" role="rowheader">
        <span className="ns">{d.namespace} /</span> {detail ? <a href={link("deployments", `${d.namespace}/${d.name}`)}>{d.name}</a> : d.name}
        {d.model !== d.name && <div className="sub">{d.model || "—"}</div>}
      </th>
      <td role="cell" data-name="Status"><div>
        <StatusPill tone={state.tone}>{state.label}</StatusPill>
        {cond?.status === "False" && cond.message && <div className="sub">{cond.message}</div>}
      </div></td>
      <td role="cell" className="num" data-name="Ready / wanted"><div>
        <Replicas d={d} />
      </div></td>
      <td role="cell" data-name="Engine"><div>
        <Engine d={d} />
      </div></td>
      <td role="cell" className="num" data-name="Seen / spec"><div>
        {d.observedGeneration} / {d.generation}
      </div></td>
      <td role="cell" className="nowrap" data-name="Available changed"><div>{d.lastTransitionTime ? `${fmtShortWhen(d.lastTransitionTime)} UTC` : "—"}</div></td>
    </tr>
  );
}

// find is a name a link or the search asked for.
// detail is false on an operator's own machine, where no server answers the page of one deployment.
export function Deployments({ api, find = "", detail = false }: { api: ConsoleApi; find?: string; detail?: boolean }) {
  const poll = usePoll(
    (signal) => api.listDeployments(signal),
    (last) => (last?.data.some((d) => rolloutState(d) !== "ready") ? ROLLOUT_POLL_MS : SETTLED_POLL_MS),
    "deployments",
  );
  const items = poll.data?.data;
  const wanted = find.trim().toLowerCase();
  const shown = items?.filter((d) => `${d.namespace}/${d.name} ${d.model}`.toLowerCase().includes(wanted));
  const counts = { ready: 0, moving: 0, bad: 0 };
  let ready = 0;
  let desired = 0;
  for (const d of items ?? []) {
    const s = rolloutState(d);
    if (s === "ready") counts.ready++;
    else if (s === "degraded") counts.bad++;
    else counts.moving++;
    ready += d.readyReplicas;
    // An autoscaled deployment's target is not on the InferenceDeployment, so its ready count stands in rather than a guess.
    desired += d.desiredReplicas ?? d.readyReplicas;
  }
  return (
    <section aria-labelledby="deployments-h" data-state={items ? "ready" : "loading"}>
      <PageHeader id="deployments-h" title="Deployments" headline="Every model deployment, and whether its rollout has finished.">
        <Updated at={poll.updatedAt} loading={poll.loading} onRefresh={poll.refresh} />
      </PageHeader>
      <SourceBadge source={poll.data?.source} />
      {poll.error && <ErrorState error={poll.error} staleSince={poll.updatedAt} onRetry={poll.refresh} />}
      {items === undefined && poll.loading && <LoadingState label="Loading deployments" />}
      {items !== undefined && (
        <KpiRow
          items={[
            { label: "Model deployments", value: String(items.length), hint: "across all namespaces you can read" },
            { label: "Ready", value: `${counts.ready}`, unit: `of ${items.length}`, tone: "ok" },
            {
              label: <Term k="rollout">Rolling out</Term>,
              value: String(counts.moving),
              tone: counts.moving > 0 ? "progress" : undefined,
              hint: counts.moving > 0 ? `refreshing every ${ROLLOUT_POLL_MS / 1000}s` : "nothing in flight",
            },
            {
              label: "Ready replicas",
              value: `${ready}`,
              unit: `of ${desired}`,
              tone: counts.bad > 0 ? "bad" : undefined,
              hint: counts.bad > 0 ? `${counts.bad} degraded` : "model server copies serving traffic",
            },
          ]}
        />
      )}
      {items !== undefined && items.length === 0 && (
        <EmptyState title="No model deployments yet">
          No InferenceDeployment exists in any namespace you can read. Once one is applied it appears here with its rollout.
        </EmptyState>
      )}
      {items !== undefined && items.length > 0 && wanted !== "" && (
        <p role="status">
          Showing {shown?.length ?? 0} of {items.length}, those with <b>{find}</b> in the name or model. <a href={link("deployments")}>Show all</a>
        </p>
      )}
      {items !== undefined && items.length > 0 && (
        <div className="panel table-wrap">
          <table className="cards" role="table">
            <caption className="visually-hidden">Model deployments and their rollout state</caption>
            <thead role="rowgroup">
              <tr role="row">
                <th scope="col" role="columnheader">Deployment</th>
                <th scope="col" role="columnheader">Status</th>
                <th scope="col" role="columnheader">Ready / wanted</th>
                <th scope="col" role="columnheader">Engine</th>
                <th scope="col" role="columnheader">
                  <Term k="generation">Seen / spec</Term>
                </th>
                <th scope="col" role="columnheader">Available changed</th>
              </tr>
            </thead>
            <tbody role="rowgroup">
              {(shown ?? []).map((d) => (
                <Row key={`${d.namespace}/${d.name}`} d={d} detail={detail} />
              ))}
            </tbody>
          </table>
        </div>
      )}
      <SourceLine source={poll.data?.source} />
    </section>
  );
}
