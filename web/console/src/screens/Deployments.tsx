import type { ConsoleApi } from "../api/client";
import type { Deployment } from "../api/types";
import { Empty, ErrorNotice, SourceBadge, Updated } from "../components/common";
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
  if (d.phase === "Progressing") return "rolling-out";
  if (d.desiredReplicas !== null && d.readyReplicas < d.desiredReplicas) return "rolling-out";
  if (d.phase === "Ready") return "ready";
  return "pending";
}

const LABEL: Record<RolloutState, string> = {
  "not-observed": "Spec change not yet observed",
  "rolling-out": "Rolling out",
  degraded: "Degraded",
  ready: "Ready",
  pending: "Pending",
};

function available(d: Deployment) {
  return d.conditions.find((c) => c.type === "Available");
}

function Row({ d }: { d: Deployment }) {
  const state = rolloutState(d);
  const cond = available(d);
  return (
    <tr>
      <th scope="row">
        <span className="ns">{d.namespace}/</span>
        {d.name}
      </th>
      <td>{d.model || "—"}</td>
      <td>
        <span className={`state state-${state}`}>{LABEL[state]}</span>
        {d.phase && <span className="sub"> phase {d.phase}</span>}
      </td>
      <td className="num">
        {d.desiredReplicas === null ? (
          <>
            {d.readyReplicas} ready <div className="sub">target set by external autoscaler</div>
          </>
        ) : (
          <>
            <progress
              max={Math.max(d.desiredReplicas, 1)}
              value={d.readyReplicas}
              aria-label={`${d.name} ready replicas`}
            />{" "}
            {d.readyReplicas}/{d.desiredReplicas}
          </>
        )}
      </td>
      <td className="num">
        {d.observedGeneration}/{d.generation}
      </td>
      <td>
        {cond ? (
          <>
            {cond.status} {cond.reason && <span className="mono">{cond.reason}</span>}
            {cond.message && <div className="sub">{cond.message}</div>}
          </>
        ) : (
          "—"
        )}
      </td>
      <td>{d.lastTransitionTime ? new Date(d.lastTransitionTime).toLocaleString() : "—"}</td>
    </tr>
  );
}

export function Deployments({ api }: { api: ConsoleApi }) {
  const poll = usePoll(
    (signal) => api.listDeployments(signal),
    (last) => (last?.data.some((d) => rolloutState(d) !== "ready") ? ROLLOUT_POLL_MS : SETTLED_POLL_MS),
    "deployments",
  );
  const items = poll.data?.data;
  const active = items?.filter((d) => rolloutState(d) !== "ready").length ?? 0;
  return (
    <section aria-labelledby="deployments-h">
      <h2 id="deployments-h">Deployments</h2>
      <SourceBadge source={poll.data?.source} />
      <Updated at={poll.updatedAt} loading={poll.loading} onRefresh={poll.refresh} />
      {poll.error && <ErrorNotice error={poll.error} stale={items !== undefined} />}
      {items === undefined && poll.loading && <p role="status">Loading InferenceDeployments…</p>}
      {items !== undefined && items.length === 0 && <Empty>No InferenceDeployment exists in any namespace you can read.</Empty>}
      {items !== undefined && items.length > 0 && (
        <>
          <p className="summary">
            {items.length} InferenceDeployment{items.length === 1 ? "" : "s"}, {active} not Ready
            {active > 0 && ` (polling every ${ROLLOUT_POLL_MS / 1000}s)`}
          </p>
          <div className="table-wrap">
            <table>
              <thead>
                <tr>
                  <th scope="col">Name</th>
                  <th scope="col">Model</th>
                  <th scope="col">Rollout</th>
                  <th scope="col">Ready / desired</th>
                  <th scope="col">Observed / generation</th>
                  <th scope="col">Available</th>
                  <th scope="col">Available changed</th>
                </tr>
              </thead>
              <tbody>
                {items.map((d) => (
                  <Row key={`${d.namespace}/${d.name}`} d={d} />
                ))}
              </tbody>
            </table>
          </div>
        </>
      )}
    </section>
  );
}
