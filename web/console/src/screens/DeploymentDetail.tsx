import type { ReactNode } from "react";
import type { ConsoleApi } from "../api/client";
import type { DeploymentDetail as Detail } from "../api/compute-types";
import { DataTable } from "../components/DataTable";
import { Missing, Reading, orDash, whenOr } from "../components/Reading";
import { Facts, KpiRow, StatusPill, type Tone } from "../components/common";
import { link } from "../route";
import { fmtSpan } from "../time";
import { usePoll } from "../usePoll";
import { ROLLOUT_POLL_MS, SETTLED_POLL_MS } from "./Deployments";

type Fact = { label: string; value: ReactNode; hint?: ReactNode };
// fact leaves out what the server did not send, because an empty value would read as switched off.
const fact = (label: string, value: ReactNode, hint?: ReactNode): Fact[] => (value === undefined || value === null || value === "" ? [] : [{ label, value, hint }]);

function Card({ id, title, side, children }: { id: string; title: string; side?: ReactNode; children: ReactNode }) {
  return (
    <section className="panel" aria-labelledby={id}>
      <div className="panel-head">
        <h2 id={id}>{title}</h2>
        {side}
      </div>
      {children}
    </section>
  );
}

function stateOf(d: Detail): { label: string; tone: Tone } {
  if (d.deleting) return { label: "Being removed", tone: "neutral" };
  if (d.observedGeneration < d.generation) return { label: "Change not yet picked up", tone: "progress" };
  if (d.phase === "Ready") return { label: "Ready", tone: "ok" };
  if (d.phase === "Degraded") return { label: "Degraded", tone: "bad" };
  return { label: d.phase || "Pending", tone: "progress" };
}

// Split is a setting the running copies do not have yet, which a restart or the end of a rollout brings.
const split = (wanted: string | undefined, live: string | undefined) => (live && wanted && live !== wanted ? `running copies still use ${live}` : undefined);

function Page({ d, at }: { d: Detail; at: Date }) {
  const { engine: e, release: r, autoscaling: a, routing, admission } = d;
  const copies = d.desiredReplicas ?? d.readyReplicas;
  return (
    <>
      <KpiRow
        items={[
          { label: "Copies ready", value: String(d.readyReplicas), unit: d.desiredReplicas === null ? undefined : `of ${d.desiredReplicas}`, tone: d.desiredReplicas !== null && d.readyReplicas < d.desiredReplicas ? "warn" : undefined, hint: d.desiredReplicas === null ? "an autoscaler sets how many are wanted" : "copies of the model server" },
          { label: "GPUs", value: String(copies * e.gpusPerReplica), hint: `${e.gpusPerReplica} for each of ${copies} copies` },
          { label: "GPU class", value: e.gpuClass ?? "—", hint: e.gpuClass ? undefined : "none is asked for" },
          { label: "In this state for", value: d.phaseSince ? fmtSpan(at.getTime() - Date.parse(d.phaseSince)) : "—", hint: d.phaseSince ? `since ${whenOr(d.phaseSince)}` : `created ${whenOr(d.createdAt)}` },
        ]}
      />
      <div className="two">
        <Card id="engine-h" title="Engine">
          <Facts
            items={[
              { label: "Model", value: <span className="mono">{d.model || "—"}</span> },
              { label: "Engine", value: e.kind },
              ...fact("Profile", e.profile && <span className="mono">{e.profile}</span>),
              ...fact("Model revision", e.modelRevision && <span className="mono">{e.modelRevision}</span>),
              ...fact("Replaces copies by", e.rollout),
              ...fact("When GPUs are short", e.capacityPolicy),
              ...fact("Gives up on a silent node after", e.silentNodeSeconds !== undefined ? `${e.silentNodeSeconds} seconds` : undefined),
              ...fact("Transport", e.transport ?? e.liveTransport, split(e.transport, e.liveTransport)),
            ]}
          />
        </Card>
        <Card id="release-h" title="Release" side={r.id && <StatusPill tone={r.current ? "ok" : "progress"}>{r.current ? "In place" : "Not in place yet"}</StatusPill>}>
          {r.id ? (
            <Facts items={[...fact("Released by", r.owner), { label: "Release", value: <span className="mono">{r.id}</span> }, ...fact("Went before it", r.previousId && <span className="mono">{r.previousId}</span>), { label: "Change seen", value: `${d.observedGeneration} of ${d.generation}` }]} />
          ) : (
            <>
              <p>It was not released through the control API, so no release is recorded.</p>
              <Facts items={[{ label: "Change seen", value: `${d.observedGeneration} of ${d.generation}` }]} />
            </>
          )}
        </Card>
        <Card id="scale-h" title="Autoscaling">
          {a ? (
            <>
              <Facts items={[{ label: "Copies", value: `${a.minReplicas} to ${a.maxReplicas}` }, ...fact("Aims at waiting requests", a.targetWaitingPerReplica !== undefined ? `${a.targetWaitingPerReplica} for a copy` : undefined), ...fact("Aims at cache in use", a.targetKVCacheUsagePercent !== undefined ? `${a.targetKVCacheUsagePercent}%` : undefined)]} />
              {a.lastReading ? (
                <Facts
                  items={[
                    { label: "Copies wanted at the last reading", value: a.lastReading.desiredReplicas, hint: `${a.lastReading.enginesRead} copies were read` },
                    { label: "Requests waiting", value: orDash(a.lastReading.waitingRequests) },
                    { label: "Cache in use", value: `${a.lastReading.kvCacheUsagePercent}%` },
                    { label: "Last scaled", value: whenOr(a.lastReading.lastScaleTime, "Never") },
                  ]}
                />
              ) : (
                <p className="footnote">It has not read its copies yet.</p>
              )}
            </>
          ) : (
            <p>The number of copies is fixed. Nothing changes it with the load.</p>
          )}
        </Card>
        <Card id="route-h" title="Routing and admission">
          <Facts
            items={[
              { label: "Picks a copy by", value: routing.policy ?? "The gateway's default" },
              ...fact("Finds the copies by", routing.endpointSelection ?? routing.liveEndpointSelection, split(routing.endpointSelection, routing.liveEndpointSelection)),
              { label: "Admission", value: admission ? admission.mode : "No limit of its own", hint: admission ? split(admission.mode, admission.liveMode) : undefined },
              ...fact("Holds a request for at most", admission?.maxHold),
            ]}
          />
        </Card>
      </div>
      <Card id="conditions-h" title="Conditions">
        {d.conditions.length === 0 ? (
          <p>The controller has reported none yet.</p>
        ) : (
          <DataTable
            label="Conditions"
            rows={d.conditions}
            keyOf={(c) => c.type}
            columns={[
              { name: "Condition", cell: (c) => c.type },
              { name: "Holds", cell: (c) => (c.status === "True" ? "Yes" : c.status === "False" ? "No" : "Not known") },
              { name: "Reason", cell: (c) => <span className="wrap">{c.reason}<div className="sub">{c.message}</div></span> },
              { name: "Since", nowrap: true, cell: (c) => whenOr(c.lastTransitionTime) },
            ]}
          />
        )}
      </Card>
    </>
  );
}

// DeploymentDetail shows one deployment for an administrator; item is its namespace and name, as the list links to it.
export function DeploymentDetail({ api, item }: { api: ConsoleApi; item: string }) {
  const [namespace = "", ...rest] = item.split("/");
  const name = rest.join("/");
  const poll = usePoll(
    (signal) => api.getDeployment(namespace, name, signal),
    (last) => (last?.data.deployment && stateOf(last.data.deployment).tone !== "ok" ? ROLLOUT_POLL_MS : SETTLED_POLL_MS),
    `deployment:${item}`,
  );
  const d = poll.data?.data.deployment;
  return (
    <Reading
      id="deployment-h"
      title={name || item}
      headline={`Namespace ${namespace}`}
      crumbs={[{ text: "Deployments", href: link("deployments") }, { text: name || item }]}
      status={d && <StatusPill tone={stateOf(d).tone}>{stateOf(d).label}</StatusPill>}
      poll={poll}
    >
      {({ sources, deployment }, at) => (
        <>
          <Missing sources={sources} />
          {deployment && <Page d={deployment} at={at} />}
        </>
      )}
    </Reading>
  );
}
