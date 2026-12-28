import { ApiError, type ConsoleApi } from "../api/client";
import type { TenantDeployment } from "../api/types";
import {
  EmptyState,
  ErrorState,
  KpiRow,
  LoadingState,
  PageHeader,
  SourceBadge,
  StatusPill,
  Updated,
  type Kpi,
  type Tone,
} from "../components/common";
import { StackRows } from "../components/StackRows";
import { TokenChart } from "../components/TokenChart";
import { HOME_POLL_MS, tile, usageTiles, useUsageOfDay } from "../components/tiles";
import { link } from "../route";
import { fmtSecond, fmtShortWhen } from "../time";
import { usePoll } from "../usePoll";
import { quotaRow } from "./Queues";

// Each read makes the control API ask the cluster five times, so even a rollout is not watched every second.
export const MOVING_POLL_MS = 5000;
export const SETTLED_POLL_MS = 15000;

// More marks than this are counted slower than the number beside them is read.
const MOST_MARKS = 8;

const UNKNOWN: { label: string; tone: Tone } = { label: "Unknown", tone: "warn" };
const STATE: Record<string, { label: string; tone: Tone }> = {
  READY: { label: "Ready", tone: "ok" },
  STARTING: { label: "Starting", tone: "progress" },
  UPDATING: { label: "Updating", tone: "progress" },
  WAITING: { label: "Waiting", tone: "warn" },
  FAILED: { label: "Failed", tone: "bad" },
  STOPPED: { label: "Stopped", tone: "neutral" },
  REMOVING: { label: "Being removed", tone: "progress" },
};

const isMoving = (d: TenantDeployment) => ["STARTING", "UPDATING", "REMOVING"].includes(d.state);

// A request names a model, so a deployment without one answers nobody however many copies are ready.
export const isAnswering = (d: TenantDeployment) => d.readyReplicas > 0 && d.model !== "";

function reasonOf(d: TenantDeployment): { message: string; action: string } {
  if (d.readyReplicas > 0 && d.model === "")
    return { message: "It has no model name, so no request can reach it.", action: "Tell a platform administrator the deployment's name." };
  return d.reason ?? { message: "No copy of it is ready.", action: "Load this page again in a minute. If it stays like this, tell a platform administrator." };
}

function Copies({ d }: { d: TenantDeployment }) {
  if (d.desiredReplicas === null) return <span>{d.readyReplicas} ready, an autoscaler sets how many are wanted</span>;
  const marks = d.desiredReplicas > 0 && d.desiredReplicas <= MOST_MARKS && d.readyReplicas <= d.desiredReplicas;
  return (
    <span className="nowrap">
      {marks && (
        <span className="copies" aria-hidden="true">
          {Array.from({ length: d.desiredReplicas }, (_, i) => (
            <i key={i} className={i < d.readyReplicas ? "on" : undefined} />
          ))}
        </span>
      )}
      {d.readyReplicas} of {d.desiredReplicas} ready
    </span>
  );
}

function Pill({ d }: { d: TenantDeployment }) {
  const { label, tone } = STATE[d.state] ?? UNKNOWN;
  return <StatusPill tone={tone}>{label}</StatusPill>;
}

// Two deployments of one model are two rows that a reader would otherwise take for one shown twice.
function sharing(d: TenantDeployment, all: TenantDeployment[]): string | undefined {
  const others = all.filter((o) => o.name !== d.name && o.model !== "" && o.model === d.model);
  if (others.length === 0) return undefined;
  return `Same model name as ${others[0]?.name}${others.length > 1 ? ` and ${others.length - 1} more` : ""}`;
}

function Model({ d, all }: { d: TenantDeployment; all: TenantDeployment[] }) {
  const shared = sharing(d, all);
  return (
    <>
      {/* A deployment that is named after its model has said the name already. */}
      {d.model !== d.name && <span className="mono">{d.model || "no model name"}</span>}
      {shared && <span>{shared}</span>}
    </>
  );
}

function headlineOf(items: TenantDeployment[] | undefined, error: Error | undefined): string {
  if (error) return error instanceof ApiError && error.code === "no_namespace" ? "Your deployments" : "Current state unknown";
  if (!items || items.length === 0) return "Your deployments";
  const silent = items.filter((d) => !isAnswering(d)).length;
  if (silent > 0) return `${silent} of ${items.length} ${items.length === 1 ? "deployment is" : "deployments are"} not answering`;
  return items.length === 1 ? "Your deployment is answering" : `All ${items.length} deployments are answering`;
}

// TenantDeployments shows what runs for one tenant, with what the tenant can do about the ones that do not answer first.
export function TenantDeployments({ api, mayChat = false }: { api: ConsoleApi; mayChat?: boolean }) {
  const poll = usePoll(
    (signal) => api.listTenantDeployments(signal),
    (last) => (last?.data.some(isMoving) ? MOVING_POLL_MS : SETTLED_POLL_MS),
    "tenant-deployments",
  );
  const usage = useUsageOfDay(api);
  const quota = usePoll((signal) => api.getTenantQuota(signal), HOME_POLL_MS, "deployments-quota");
  const q = quota.data?.data;
  const gpus = q && quotaRow("GPUs", q.gpusUsed, q.gpuLimit);
  const used = usage.data?.data.tenants ?? [];
  const items = poll.data?.data;
  const silent = items?.filter((d) => !isAnswering(d)) ?? [];
  const answering = items?.filter(isAnswering) ?? [];
  const at = poll.error && poll.updatedAt ? ` at ${fmtSecond(poll.updatedAt)} UTC` : "";
  return (
    <section aria-labelledby="deployments-h" data-state={items ? "ready" : "loading"}>
      <PageHeader id="deployments-h" title={headlineOf(items, poll.error)} headline="The models that run for your tenant.">
        <Updated at={poll.updatedAt} loading={poll.loading} onRefresh={poll.refresh} />
      </PageHeader>
      <SourceBadge source={poll.data?.source} />
      {poll.error && <ErrorState error={poll.error} staleSince={poll.updatedAt} onRetry={poll.refresh} />}
      {items === undefined && poll.loading && <LoadingState label="Loading your deployments" tiles={0} />}
      {items?.length === 0 && (
        <EmptyState title={`No deployments${at}`}>
          A platform administrator creates a deployment for your tenant, and it appears here with its state.
        </EmptyState>
      )}
      {items && items.length > 0 && (
        <KpiRow
          items={[
            {
              label: "Deployments answering",
              value: poll.error ? "—" : String(answering.length),
              unit: poll.error ? undefined : `of ${items.length}`,
              tone: !poll.error && silent.length > 0 ? "bad" : undefined,
              hint: poll.error ? "not known now" : `${items.reduce((a, d) => a + d.readyReplicas, 0)} ready copies in all`,
            },
            usageTiles(usage)[0] as Kpi,
            tile(quota, "GPUs in use", link("quota"), () => ({ value: q?.gpusUsed === null || !q ? "—" : String(q.gpusUsed), unit: `of ${q?.gpuLimit}`, hint: "of your quota" })),
            usageTiles(usage)[1] as Kpi,
          ]}
        />
      )}
      {silent.length > 0 && (
        <>
          <h2>Not answering{at}</h2>
          <ul className="panel need-list">
            {silent.map((d) => {
              const { message, action } = reasonOf(d);
              return (
                <li key={d.name} className="need">
                  <div>
                    <h3>{d.name}</h3>
                    <div className="meta">
                      <Pill d={d} />
                      <Model d={d} all={items ?? []} />
                    </div>
                    <div className="meta">
                      <Copies d={d} />
                      {d.changedAt && (
                        <span>
                          since <time dateTime={d.changedAt}>{fmtShortWhen(d.changedAt)} UTC</time>
                        </span>
                      )}
                    </div>
                  </div>
                  <div>
                    <p className="why">{message}</p>
                    <p className="todo">{action}</p>
                  </div>
                </li>
              );
            })}
          </ul>
        </>
      )}
      {answering.length > 0 && (
        <>
          <h2>Answering requests{at}</h2>
          {/* The roles are written out because the phone layout takes the table's display away, and some browsers take its meaning with it. */}
          <div className="panel table-wrap">
            <table className="rows" role="table">
              <caption className="visually-hidden">Deployments with at least one ready copy</caption>
              <thead role="rowgroup">
                <tr role="row">
                  <th scope="col" role="columnheader">Deployment</th>
                  <th scope="col" role="columnheader">Status</th>
                  <th scope="col" role="columnheader">Copies</th>
                  <th scope="col" role="columnheader">Last change</th>
                  {mayChat && <th scope="col" role="columnheader">Try it</th>}
                </tr>
              </thead>
              <tbody role="rowgroup">
                {answering.map((d) => (
                  <tr key={d.name} role="row">
                    <th scope="row" role="rowheader" className="wrap">
                      {d.name}
                      <div className="meta">
                        <Model d={d} all={items ?? []} />
                      </div>
                    </th>
                    <td role="cell">
                      <Pill d={d} />
                    </td>
                    <td role="cell">
                      <Copies d={d} />
                    </td>
                    <td role="cell" className="when">
                      {d.changedAt ? <time dateTime={d.changedAt}>{fmtShortWhen(d.changedAt)} UTC</time> : "Not known"}
                      {d.reason && (
                        <div className="sub">
                          {d.reason.message} {d.reason.action}
                        </div>
                      )}
                    </td>
                    {mayChat && (
                      <td role="cell">
                        <a href={link("chat")}>Open chat</a>
                      </td>
                    )}
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        </>
      )}
      {items && items.length > 0 && (gpus || used.length > 0) && (
        <div className="two">
          {gpus && (
            <section className="panel" aria-labelledby="gpus-h">
              <div className="panel-head">
                <h2 id="gpus-h">GPUs of your quota</h2>
                <a href={link("quota")}>Quota</a>
              </div>
              <StackRows label="GPUs of your quota" axis="GPUs" rows={[gpus]} />
            </section>
          )}
          {used.length > 0 && (
            <section className="panel" aria-labelledby="tokens-h">
              <div className="panel-head">
                <h2 id="tokens-h">Tokens, 24 hours</h2>
                <a href={link("usage")}>Usage and cost</a>
              </div>
              <TokenChart tenants={used} />
              <p className="footnote">For all your deployments together. The ledger does not split its totals by deployment.</p>
            </section>
          )}
        </div>
      )}
    </section>
  );
}
