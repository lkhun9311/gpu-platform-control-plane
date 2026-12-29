import Button from "@cloudscape-design/components/button";
import type { ReactNode } from "react";
import type { ConsoleApi } from "../api/client";
import { LATENCY_METRICS } from "../api/prometheus";
import { byUrgency, sinceWords, alarmState } from "../alarm-words";
import { AlarmFigure, startMarks, useAlarmGraph } from "../components/AlarmFigure";
import { ChangeList } from "../components/ChangeList";
import {
  EmptyState,
  ErrorState,
  KpiRow,
  LoadingState,
  NotKnown,
  PageHeader,
  SourceBadge,
  StatusPill,
  Updated,
  answered,
  fmtCompact,
  splitSeconds,
  type Kpi,
} from "../components/common";
import { RequestTable } from "../components/RequestTable";
import { orDash, sumAll } from "../components/Reading";
import { HOME_POLL_MS, tile, usageTiles, useUsageOfDay } from "../components/tiles";
import { link } from "../route";
import { HOUR, lastOf } from "../time";
import type { Alarms } from "../useAlarms";
import { usePoll } from "../usePoll";
import { windowOf } from "../window";
import { rolloutState } from "./Deployments";
import { isFaulty } from "./GpuNodes";
import { waitsForGpus } from "./Queues";
import { isAnswering } from "./TenantDeployments";

const FEW = 5;

function Card({ id, title, more, children }: { id: string; title: string; more?: { href: string; text: string }; children: ReactNode }) {
  return (
    <section className="panel" aria-labelledby={id}>
      <div className="panel-head">
        <h2 id={id}>{title}</h2>
        {more && <a href={more.href}>{more.text}</a>}
      </div>
      {children}
    </section>
  );
}

function TopAlarm({ api, alarms }: { api: ConsoleApi; alarms: Alarms }) {
  const list = alarms.list;
  if (!list) return alarms.error ? <ErrorState error={alarms.error} onRetry={alarms.refresh} /> : <LoadingState label="Loading the alarms" tiles={0} />;
  if (!answered(list.source)) return <NotKnown what="Alarms are" source={list.source} />;
  const urgent = byUrgency(list.alarms).filter((a) => a.state === "firing");
  const top = urgent[0];
  const unknown = list.alarms.filter((a) => a.state === "unknown").length;
  const pending = list.alarms.filter((a) => a.state === "pending").length;
  return (
    <>
      {alarms.error && <ErrorState error={alarms.error} staleSince={alarms.updatedAt} onRetry={alarms.refresh} />}
      {top ? (
        <AlarmCard key={top.name} api={api} name={top.name} summary={top.summary || top.name} description={top.description} more={urgent.length - 1} cut={list.truncated && urgent.length === list.alarms.length} alarms={urgent.filter((a) => a.name === top.name)} />
      ) : (
        <section className="panel calm" aria-label="Alarms">
          <StatusPill tone={pending + unknown > 0 ? "warn" : list.alarms.length > 0 ? "ok" : "neutral"}>{list.alarms.length === 0 ? "No alarm is set up" : "No alarm is firing"}</StatusPill>
          <a href={link("alarms")}>{[pending > 0 && `${pending} pending`, unknown > 0 && `${unknown} could not be evaluated`].filter(Boolean).join(", ") || `${list.alarms.length} rules watched`}</a>
        </section>
      )}
    </>
  );
}

function AlarmCard({ api, name, summary, description, more, cut, alarms }: { api: ConsoleApi; name: string; summary: string; description: string; more: number; cut: boolean; alarms: Parameters<typeof startMarks>[0] }) {
  const top = alarms[0];
  return (
    // An alarm the server has no graph for is not asked for one, and its text has the whole width.
    <section className={`panel ${top?.graph ? "incident" : "incident incident-plain"}`} aria-labelledby="incident-h">
      <div>
        {top && <StatusPill tone={alarmState(top).tone}>{sinceWords(top)}</StatusPill>}
        <h2 id="incident-h">{summary}</h2>
        <p className="sub">{description}</p>
        <div className="actions">
          <Button variant="primary" href={link("alarms", name)}>
            Investigate
          </Button>
          {/* The firing ones come first, so a list cut within them has only some of them and the count is a lower bound. */}
          {(more > 0 || cut) && <Button href={link("alarms")}>{cut ? (more > 0 ? `at least ${more} more in alarm` : "more may be in alarm") : `${more} more in alarm`}</Button>}
        </div>
      </div>
      {top?.graph && <AlarmCardFigure api={api} name={name} alarms={alarms} />}
    </section>
  );
}

function AlarmCardFigure({ api, name, alarms }: { api: ConsoleApi; name: string; alarms: Parameters<typeof startMarks>[0] }) {
  const graph = useAlarmGraph(api, name, windowOf(new URLSearchParams()));
  return (
    <div className="incident-figure">
      <AlarmFigure poll={graph} title={name} alarm={alarms[0]} marks={startMarks(alarms)} height={290} />
    </div>
  );
}

// useGpuTiles is the platform's hardware at a glance; a source that did not answer leaves its own tile without a number.
function useGpuTiles(api: ConsoleApi) {
  const nodes = usePoll((signal) => api.listNodes(signal), HOME_POLL_MS, "home-nodes");
  const waiting = usePoll((signal) => api.listWaiting(signal), HOME_POLL_MS, "home-waiting");
  const training = usePoll((signal) => api.listTrainingJobs(signal), HOME_POLL_MS, "home-training");
  const n = nodes.data?.data;
  const w = waiting.data?.data;
  const t = training.data?.data;
  const missing = { value: "—", tone: "warn" as const, hint: "the cluster did not answer" };
  const more = { value: "—", hint: "more than one answer holds" };
  const items: Kpi[] = [
    tile(nodes, "GPUs in use", link("nodes"), () => {
      if (!n || !answered(n.sources.nodes)) return missing;
      const all = sumAll(n.nodes, (x) => x.gpus, n.truncated);
      const held = sumAll(n.nodes, (x) => x.gpusHeld, n.truncated);
      return { value: orDash(held), unit: all === null ? undefined : `of ${all}`, hint: held === null ? "not known for every node" : "held by a workload, busy or not" };
    }),
    tile(waiting, "Waiting for GPUs", link("queues"), () => {
      if (!w || !answered(w.sources.workloads)) return missing;
      if (w.truncated) return more;
      const work = w.workloads.filter(waitsForGpus);
      return { value: String(work.length), unit: work.length === 1 ? "workload" : "workloads", tone: work.length > 0 ? "warn" : undefined, hint: work.length > 0 ? `they ask for ${work.reduce((a, x) => a + x.gpus, 0)} GPUs` : "nothing waits" };
    }),
    tile(nodes, "Nodes with a fault", link("nodes"), () => {
      if (!n || !answered(n.sources.nodes)) return missing;
      if (!answered(n.sources.nodeHealth)) return { value: "—", tone: "warn", hint: "GPU faults are not known now" };
      if (n.truncated) return more;
      const bad = n.nodes.filter(isFaulty).length;
      return { value: String(bad), unit: `of ${n.nodes.length}`, tone: bad > 0 ? "bad" : undefined, hint: bad > 0 ? "out of use" : "none is out of use" };
    }),
    tile(training, "Training jobs running", link("training"), () => {
      if (!t || !answered(t.sources.trainingJobs)) return missing;
      if (t.truncated) return more;
      const failed = t.jobs.filter((j) => j.phase === "Failed").length;
      return { value: String(t.jobs.filter((j) => j.phase === "Running").length), unit: `of ${t.jobs.length}`, tone: failed > 0 ? "bad" : undefined, hint: failed > 0 ? `${failed} failed` : "none failed" };
    }),
  ];
  return { items, polls: [nodes, waiting, training] };
}

function PlatformHome({ api, alarms }: { api: ConsoleApi; alarms: Alarms }) {
  const latency = usePoll((signal) => api.getLatency("1h", signal), HOME_POLL_MS, "home-latency");
  const deployments = usePoll((signal) => api.listDeployments(signal), HOME_POLL_MS, "home-deployments");
  const usage = useUsageOfDay(api);
  const cut = usePoll((signal) => api.listRequests({ ...lastOf(2 * HOUR), outcome: "cut", limit: FEW }, signal), HOME_POLL_MS, "home-cut");
  const audit = usePoll((signal) => api.listAuditEvents(undefined, signal), HOME_POLL_MS, "home-audit");
  const gpu = useGpuTiles(api);
  const all = [latency, deployments, usage, cut, audit, ...gpu.polls];
  const requests = cut.data?.data;
  const changes = audit.data?.data.entries.slice(0, FEW);
  return (
    <section aria-labelledby="home-h" data-state={all.every((p) => p.data || p.error) ? "ready" : "loading"}>
      <PageHeader id="home-h" title="Platform overview" headline="Every tenant.">
        <Updated
          at={oldest(all)}
          loading={all.some((p) => p.loading)}
          onRefresh={() => {
            alarms.refresh();
            for (const p of all) p.refresh();
          }}
        />
      </PageHeader>
      <SourceBadge source={deployments.data?.source} />
      <TopAlarm api={api} alarms={alarms} />
      <KpiRow
        items={[
          tile(latency, "First text, p99", link("metrics"), () => {
            const h = latency.data?.data.histograms.find((x) => x.metric === LATENCY_METRICS[0]);
            const { value, unit } = splitSeconds(h && h.count > 0 ? (h.quantiles.find((q) => q.q === 0.99)?.seconds ?? null) : null);
            return { value, unit, hint: h && h.count > 0 ? "over the last hour, at the gateway" : h?.sampled ? "no stream in the last hour" : "no sample in the last hour" };
          }),
          usageTiles(usage)[0] as Kpi,
          tile(deployments, "Deployments ready", link("deployments"), () => {
            const states = (deployments.data?.data ?? []).map(rolloutState);
            const bad = states.filter((s) => s === "degraded").length;
            const moving = states.filter((s) => s !== "ready" && s !== "degraded").length;
            return {
              value: String(states.filter((s) => s === "ready").length),
              unit: `of ${states.length}`,
              tone: bad > 0 ? "bad" : undefined,
              hint: [bad > 0 && `${bad} degraded`, moving > 0 && `${moving} rolling out or pending`].filter(Boolean).join(", ") || "nothing in flight",
            };
          }),
          usageTiles(usage)[1] as Kpi,
        ]}
      />
      <h2 className="split">GPU compute</h2>
      <KpiRow label="GPU figures" items={gpu.items} />
      <div className="two">
        <Card id="home-cut" title="Requests cut short, 2 hours" more={{ href: link("requests"), text: "Requests" }}>
          {cut.error && <ErrorState error={cut.error} staleSince={cut.updatedAt} onRetry={cut.refresh} />}
          {!requests && cut.loading && <LoadingState label="Loading the requests that were cut short" tiles={0} />}
          {requests && !answered(requests.source) && <NotKnown what="Requests are" source={requests.source} />}
          {requests && answered(requests.source) && requests.requests.length === 0 && <EmptyState title="None">No request was cut short in the last 2 hours.</EmptyState>}
          {requests && requests.requests.length > 0 && <RequestTable brief requests={requests.requests} label="Requests cut short in the last 2 hours" />}
        </Card>
        <Card id="home-changes" title="Recent changes" more={{ href: link("audit"), text: "Audit log" }}>
          {audit.error && <ErrorState error={audit.error} staleSince={audit.updatedAt} onRetry={audit.refresh} />}
          {!changes && audit.loading && <LoadingState label="Loading the recent changes" tiles={0} />}
          {changes?.length === 0 && <EmptyState title="No change yet" />}
          {changes && changes.length > 0 && <ChangeList withDay label="Recent changes, newest first" changes={changes.map((c) => ({ ...c, who: c.actor }))} />}
        </Card>
      </div>
    </section>
  );
}

// oldest is the time of the least fresh part, so the page never claims to be newer than any of its figures.
function oldest(polls: { updatedAt: Date | undefined }[]): Date | undefined {
  const times = polls.flatMap((p) => (p.updatedAt ? [p.updatedAt.getTime()] : []));
  return times.length === 0 ? undefined : new Date(Math.min(...times));
}

function jobTile(list: { truncated: boolean; items: { state: string }[] } | undefined, state: string, hint: string): Omit<Kpi, "label"> {
  const n = list?.items.filter((j) => j.state === state).length ?? 0;
  return list?.truncated ? { value: "—", hint: "more jobs than one answer holds" } : { value: String(n), tone: state === "WAITING" && n > 0 ? "warn" : undefined, hint };
}

function TenantHome({ api, tenant }: { api: ConsoleApi; tenant: string }) {
  const deployments = usePoll((signal) => api.listTenantDeployments(signal), HOME_POLL_MS, "home-tenant-deployments");
  const usage = useUsageOfDay(api);
  const audit = usePoll((signal) => api.listTenantAudit(undefined, signal), HOME_POLL_MS, "home-tenant-audit");
  const quota = usePoll((signal) => api.getTenantQuota(signal), HOME_POLL_MS, "home-quota");
  const training = usePoll((signal) => api.listTenantTraining(signal), HOME_POLL_MS, "home-tenant-training");
  const all = [deployments, usage, audit, quota, training];
  const items = deployments.data?.data;
  const silent = items?.filter((d) => !isAnswering(d)) ?? [];
  const changes = audit.data?.data.entries.slice(0, FEW);
  const row = usage.data?.data.tenants[0];
  return (
    <section aria-labelledby="home-h" data-state={all.every((p) => p.data || p.error) ? "ready" : "loading"}>
      <PageHeader id="home-h" title="Overview" headline={`Tenant ${tenant}.`}>
        <Updated at={oldest(all)} loading={all.some((p) => p.loading)} onRefresh={() => all.forEach((p) => p.refresh())} />
      </PageHeader>
      <SourceBadge source={deployments.data?.source ?? usage.data?.source} />
      <KpiRow
        items={[
          tile(deployments, "Deployments ready", link("deployments"), () => ({
            value: String((items?.length ?? 0) - silent.length),
            unit: `of ${items?.length ?? 0}`,
            tone: silent.length > 0 ? "bad" : undefined,
            hint: silent.length > 0 ? `${silent.length} not ready` : "every one that you have",
          })),
          usageTiles(usage)[0] as Kpi,
          tile(usage, "Output tokens, 24 hours", link("usage"), () => ({ value: fmtCompact(row?.outputTokens ?? 0), unit: "tokens", hint: "of the requests whose tokens were counted" })),
          usageTiles(usage)[1] as Kpi,
        ]}
      />
      <h2 className="split">GPU compute</h2>
      <KpiRow
        items={[
          tile(quota, "GPUs in use", link("quota"), () => ({ value: orDash(quota.data?.data.gpusUsed), unit: `of ${quota.data?.data.gpuLimit}`, hint: "of your quota" })),
          tile(training, "Training jobs waiting", link("training"), () => jobTile(training.data?.data, "WAITING", "for GPUs, in a queue")),
          tile(training, "Training jobs running", link("training"), () => jobTile(training.data?.data, "RUNNING", "with every GPU they asked for")),
        ]}
      />
      <div className="two">
        <Card id="home-silent" title="Not ready" more={{ href: link("deployments"), text: "Deployments" }}>
          {deployments.error && <ErrorState error={deployments.error} staleSince={deployments.updatedAt} onRetry={deployments.refresh} />}
          {!items && deployments.loading && <LoadingState label="Loading your deployments" tiles={0} />}
          {items && silent.length === 0 && <EmptyState title={items.length === 0 ? "No deployments" : "Every deployment is ready"} />}
          {silent.length > 0 && (
            <ul className="change-list">
              {silent.map((d) => (
                <li key={d.name} className="silent">
                  <StatusPill tone="bad">{d.name}</StatusPill>
                  <span className="sub">{d.reason ? `${d.reason.message} ${d.reason.action}` : "No copy of it is ready."}</span>
                </li>
              ))}
            </ul>
          )}
        </Card>
        <Card id="home-changes" title="Recent changes" more={{ href: link("audit"), text: "Audit log" }}>
          {audit.error && <ErrorState error={audit.error} staleSince={audit.updatedAt} onRetry={audit.refresh} />}
          {!changes && audit.loading && <LoadingState label="Loading the recent changes" tiles={0} />}
          {changes?.length === 0 && <EmptyState title="No change yet" />}
          {changes && changes.length > 0 && (
            <ChangeList
              withDay
              label="Recent changes, newest first"
              changes={changes.map((c) => ({
                id: c.position,
                at: c.at,
                action: c.action,
                target: c.target,
                who: c.actorKind === "YOU" ? "You" : c.actorKind === "ADMINISTRATOR" ? "An administrator" : "A member",
              }))}
            />
          )}
        </Card>
      </div>
    </section>
  );
}

// Home is the first page: what needs somebody, then the served models, then the GPUs.
export function Home({ api, alarms, tenant }: { api: ConsoleApi; alarms: Alarms; tenant: string | undefined }) {
  return tenant === undefined ? <PlatformHome api={api} alarms={alarms} /> : <TenantHome api={api} tenant={tenant} />;
}
