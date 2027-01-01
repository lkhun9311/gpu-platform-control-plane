import { ApiError, type ConsoleApi } from "../api/client";
import type { TenantDeployment } from "../api/types";
import { DataTable } from "../components/DataTable";
import { Reading } from "../components/Reading";
import { EmptyState, ErrorState, KpiRow, StatusPill, type Tone } from "../components/common";
import { link } from "../route";
import { usePoll } from "../usePoll";
import { isAnswering } from "./TenantDeployments";

const MODELS_POLL_MS = 60000;

interface Model {
  name: string;
  deployments: TenantDeployment[];
  // Undefined when the gateway was not or could not be asked.
  offered: boolean | undefined;
}

export function modelsOf(deployments: TenantDeployment[], offered: string[] | undefined): Model[] {
  const names = new Set([...deployments.map((d) => d.model).filter((m) => m !== ""), ...(offered ?? [])]);
  return [...names].sort().map((name) => ({ name, deployments: deployments.filter((d) => d.model === name), offered: offered?.includes(name) }));
}

// A ready copy is not enough: the gateway can leave out a model whose copies it will not send requests to.
export function modelState(m: Model): { label: string; tone: Tone } {
  if (m.deployments.length === 0) return { label: "Not a deployment of yours", tone: "neutral" };
  if (!m.deployments.some(isAnswering)) return { label: "No copy ready", tone: "bad" };
  return m.offered === false ? { label: "Ready, but the gateway does not offer it", tone: "warn" } : { label: "Ready", tone: "ok" };
}

// Models shows the names a tenant's programs can put into a request, and what answers under each.
// mayChat is false for somebody who may not spend the tenant's budget; the server would refuse them the gateway's list.
export function Models({ api, mayChat, tenant }: { api: ConsoleApi; mayChat: boolean; tenant?: string }) {
  const poll = usePoll((signal) => api.listTenantDeployments(signal), MODELS_POLL_MS, "models-deployments");
  const gateway = usePoll(
    async (signal) => {
      if (!mayChat) return undefined;
      const { models, tenant: answered } = (await api.listModels(signal)).data;
      // A list of another tenant's models would mark this tenant's deployments as offered or not by somebody else's key.
      if (tenant !== undefined && answered !== tenant) throw new ApiError(502, "the gateway answered for another tenant", { code: "no_tenant_key" });
      return models;
    },
    MODELS_POLL_MS,
    `models:${mayChat}:${tenant ?? ""}`,
  );
  const offered = gateway.error ? undefined : gateway.data;
  return (
    <Reading id="models-h" title="Models" headline="The model names your requests can use, and what answers them." poll={poll} tiles={3}>
      {(deployments) => {
        const models = modelsOf(deployments, offered);
        const up = models.filter((m) => modelState(m).label === "Ready").length;
        return (
          <>
            {gateway.error && <ErrorState error={gateway.error} staleSince={gateway.updatedAt} onRetry={gateway.refresh} />}
            <KpiRow
              items={[
                { label: "Models ready", value: String(up), unit: `of ${models.length}`, tone: up < models.length ? "warn" : undefined, hint: offered ? "a copy is ready and the gateway offers it" : "at least one copy is ready" },
                { label: "Ready copies", value: String(deployments.reduce((a, d) => a + d.readyReplicas, 0)), hint: "of all your deployments together" },
                { label: "Offered by the gateway", value: offered ? String(offered.length) : "—", hint: mayChat ? "to your tenant's key" : "shown to those who may chat" },
              ]}
            />
            {models.length === 0 ? (
              <EmptyState title="No model">A model appears here when a deployment of your tenant serves it.</EmptyState>
            ) : (
              <div className="panel">
                <DataTable
                  label="Models"
                  rows={models}
                  keyOf={(m) => m.name}
                  columns={[
                    { name: "Model", cell: (m) => <span className="mono wrap">{m.name}</span> },
                    { name: "State", cell: (m) => <StatusPill tone={modelState(m).tone}>{modelState(m).label}</StatusPill> },
                    { name: "Deployments", cell: (m) => (m.deployments.length === 0 ? "—" : m.deployments.map((d) => <div key={d.name}>{d.name}, {d.readyReplicas} ready</div>)) },
                    ...(offered ? [{ name: "Gateway", cell: (m: Model) => (m.offered ? "Offers it" : "Does not offer it") }] : []),
                    ...(mayChat ? [{ name: "Try it", cell: (m: Model) => (m.offered ? <a href={link("chat")}>Open chat</a> : "—") }] : []),
                  ]}
                />
              </div>
            )}
          </>
        );
      }}
    </Reading>
  );
}
