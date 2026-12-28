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
import { problemOf } from "../problem";
import { link } from "../route";
import { HOUR, lastOf } from "../time";
import type { Alarms } from "../useAlarms";
import { usePoll } from "../usePoll";
import { windowOf } from "../window";
import { rolloutState } from "./Deployments";
import { isAnswering } from "./TenantDeployments";

const HOME_POLL_MS = 60000;
const FEW = 5;

const usd = new Intl.NumberFormat("en-US", { style: "currency", currency: "USD", maximumFractionDigits: 2 });

type Polled = { data: unknown; error: Error | undefined; loading: boolean };

// tile shows a dash and the reason while its source has not answered, because a zero there would be read as a measurement.
function tile(poll: Polled, label: string, href: string, value: () => Omit<Kpi, "label">): Kpi {
  const name = <a href={href}>{label}</a>;
  if (poll.error) return { label: name, value: "—", tone: "warn", hint: `Not known now: ${problemOf(poll.error).title.toLowerCase()}` };
  if (!poll.data) return { label: name, value: "—", hint: "Loading" };
  return { label: name, ...value() };
}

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

function useUsageOfDay(api: ConsoleApi) {
  return usePoll(
    (signal) => {
      const { from, to } = lastOf(24 * HOUR);
      return api.getUsage(from, to, signal);
    },
    HOME_POLL_MS,
    "home-usage",
  );
}

function usageTiles(usage: ReturnType<typeof useUsageOfDay>): Kpi[] {
  const rows = usage.data?.data.tenants ?? [];
  const priced = rows.filter((t) => t.costUSD !== null);
  return [
    tile(usage, "Requests, 24 hours", link("usage"), () => ({
      value: fmtCompact(rows.reduce((a, t) => a + t.requests, 0)),
      hint: usage.data?.data.lostRecords ? "some records were lost, so there were more" : "counted at the gateway",
    })),
    tile(usage, "Cost, 24 hours", link("usage"), () => ({
      // No request costs nothing, and requests without a price cost an unknown amount.
      value: rows.length === 0 ? usd.format(0) : priced.length === 0 ? "—" : usd.format(priced.reduce((a, t) => a + (t.costUSD ?? 0), 0)),
      hint: rows.length > 0 && priced.length === 0 ? "no price is set" : priced.length < rows.length || priced.some((t) => t.unpriced !== 0) ? "without the requests that have no price" : "at the model prices, not an invoice",
    })),
  ];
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
        <AlarmCard key={top.name} api={api} name={top.name} summary={top.summary || top.name} description={top.description} more={urgent.length - 1} alarms={urgent.filter((a) => a.name === top.name)} />
      ) : (
        <section className="panel calm" aria-label="Alarms">
          <StatusPill tone={pending + unknown > 0 ? "warn" : list.alarms.length > 0 ? "ok" : "neutral"}>{list.alarms.length === 0 ? "No alarm is set up" : "No alarm is firing"}</StatusPill>
          <a href={link("alarms")}>{[pending > 0 && `${pending} pending`, unknown > 0 && `${unknown} could not be evaluated`].filter(Boolean).join(", ") || `${list.alarms.length} rules watched`}</a>
        </section>
      )}
    </>
  );
}

function AlarmCard({ api, name, summary, description, more, alarms }: { api: ConsoleApi; name: string; summary: string; description: string; more: number; alarms: Parameters<typeof startMarks>[0] }) {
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
          {more > 0 && <Button href={link("alarms")}>{`${more} more in alarm`}</Button>}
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

function PlatformHome({ api, alarms }: { api: ConsoleApi; alarms: Alarms }) {
  const latency = usePoll((signal) => api.getLatency("1h", signal), HOME_POLL_MS, "home-latency");
  const deployments = usePoll((signal) => api.listDeployments(signal), HOME_POLL_MS, "home-deployments");
  const usage = useUsageOfDay(api);
  const cut = usePoll((signal) => api.listRequests({ ...lastOf(2 * HOUR), outcome: "cut", limit: FEW }, signal), HOME_POLL_MS, "home-cut");
  const audit = usePoll((signal) => api.listAuditEvents(undefined, signal), HOME_POLL_MS, "home-audit");
  const all = [latency, deployments, usage, cut, audit];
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

function TenantHome({ api, tenant }: { api: ConsoleApi; tenant: string }) {
  const deployments = usePoll((signal) => api.listTenantDeployments(signal), HOME_POLL_MS, "home-tenant-deployments");
  const usage = useUsageOfDay(api);
  const audit = usePoll((signal) => api.listTenantAudit(undefined, signal), HOME_POLL_MS, "home-tenant-audit");
  const all = [deployments, usage, audit];
  const items = deployments.data?.data;
  const silent = items?.filter((d) => !isAnswering(d)) ?? [];
  const changes = audit.data?.data.entries.slice(0, FEW);
  const row = usage.data?.data.tenants[0];
  return (
    <section aria-labelledby="home-h" data-state={all.every((p) => p.data || p.error) ? "ready" : "loading"}>
      <PageHeader id="home-h" title="Overview" headline={`Tenant ${tenant}.`}>
        <Updated at={oldest(all)} loading={all.some((p) => p.loading)} onRefresh={() => all.forEach((p) => p.refresh())} />
      </PageHeader>
      <KpiRow
        items={[
          tile(deployments, "Deployments answering", link("deployments"), () => ({
            value: String((items?.length ?? 0) - silent.length),
            unit: `of ${items?.length ?? 0}`,
            tone: silent.length > 0 ? "bad" : undefined,
            hint: silent.length > 0 ? `${silent.length} not answering` : "every one that you have",
          })),
          usageTiles(usage)[0] as Kpi,
          tile(usage, "Output tokens, 24 hours", link("usage"), () => ({ value: fmtCompact(row?.outputTokens ?? 0), unit: "tokens", hint: "of the requests whose tokens were counted" })),
          usageTiles(usage)[1] as Kpi,
        ]}
      />
      <div className="two">
        <Card id="home-silent" title="Not answering" more={{ href: link("deployments"), text: "Deployments" }}>
          {deployments.error && <ErrorState error={deployments.error} staleSince={deployments.updatedAt} onRetry={deployments.refresh} />}
          {!items && deployments.loading && <LoadingState label="Loading your deployments" tiles={0} />}
          {items && silent.length === 0 && <EmptyState title={items.length === 0 ? "No deployments" : "Every deployment is answering"} />}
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

// Home shows only what a source really answers, so there is no tile for GPUs in use, which nothing reports to the console yet.
export function Home({ api, alarms, tenant }: { api: ConsoleApi; alarms: Alarms; tenant: string | undefined }) {
  return tenant === undefined ? <PlatformHome api={api} alarms={alarms} /> : <TenantHome api={api} tenant={tenant} />;
}
