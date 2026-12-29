import { render, screen, waitFor, within } from "@testing-library/react";
import type { ReactElement } from "react";
import { describe, expect, it } from "vitest";
import type { ConsoleApi } from "../api/client";
import { createComputeApi } from "../api/compute";
import type { DeploymentAnswer } from "../api/compute-types";
import * as answers from "../api/route-answers";
import { createSampleApi } from "../api/sample";
import { parseRoute } from "../route";
import { LIVE, fakeApi } from "../test-helpers";
import { ApiKeys } from "./ApiKeys";
import { DeploymentDetail } from "./DeploymentDetail";
import { GpuNodes } from "./GpuNodes";
import { Home } from "./Home";
import { Invoices } from "./Invoices";
import { Queues, TenantQueues } from "./Queues";
import { Quotas, TenantQuota } from "./Quotas";
import { RecoveryTests } from "./RecoveryTests";
import { Tenants } from "./Tenants";
import { TenantTraining, TrainingJobs } from "./Training";
import { UsageRecords } from "./UsageRecords";

// The paths are written out, so that a client that asks for another one gets the 404 the server would give.
const ROUTES: Record<string, unknown> = {
  "/api/v1/ops/nodes": answers.NODES,
  "/api/v1/ops/queues": answers.QUEUES,
  "/api/v1/ops/waiting-workloads": answers.WAITING,
  "/api/v1/ops/training-jobs": answers.TRAINING,
  "/api/v1/ops/quotas": answers.QUOTAS,
  "/api/v1/ops/recovery-tests": answers.RECOVERY,
  "/api/v1/ops/deployments/serve-a/chat": answers.DEPLOYMENT,
  "/api/v1/tenants": answers.TENANTS,
  "/api/v1/key-snapshot": answers.SNAPSHOT,
  "/api/v1/usage/sources": answers.USAGE_SOURCES,
  "/api/v1/tenants/team-a/keys": answers.KEYS,
  "/api/v1/tenants/team-a/usage/gaps": answers.GAPS,
  "/api/v1/tenants/team-a/usage/settlements": answers.SETTLEMENTS,
  "/api/v1/tenants/team-a/invoices": answers.INVOICES,
  "/api/v1/tenants/team-a/invoices/window": answers.INVOICE,
  "/api/v1/tenants/team-a/training-jobs": answers.OWN_TRAINING,
  "/api/v1/tenants/team-a/queues": answers.OWN_QUEUES,
  "/api/v1/tenants/team-a/quota": answers.OWN_QUOTA,
};

const refused: string[] = [];
const server = (url: string): Promise<Response> => {
  const { pathname } = new URL(url, "http://console");
  const body = ROUTES[pathname];
  if (body === undefined) refused.push(pathname);
  return Promise.resolve(body === undefined ? new Response("{}", { status: 404 }) : new Response(JSON.stringify(body), { headers: { "content-type": "application/json" } }));
};
const api: ConsoleApi = fakeApi(createComputeApi((url) => server(String(url)), (path) => `/api/v1/tenants/team-a/${path}`));
const at = (hash: string) => parseRoute(hash);
const window = "from=2026-12-25T00%3A00%3A00Z&to=2026-12-26T00%3A00%3A00Z";

const NO_ALARMS = { list: undefined, data: undefined, error: undefined, updatedAt: undefined, loading: false, firing: undefined, firingText: undefined, refresh: () => undefined };

describe("the pages, on what the server really answers", () => {
  const PAGES: [string, ReactElement, string, string][] = [
    ["GPU nodes", <GpuNodes api={api} />, "GPUs in use", "13 of 17"],
    ["queues", <Queues api={api} />, "GPUs in use", "10 of 14"],
    ["training jobs", <TrainingJobs api={api} />, "Running", "3"],
    ["quotas", <Quotas api={api} />, "At their limit", "—at least 1"],
    ["recovery tests", <RecoveryTests api={api} />, "Recovered", "1 of 4"],
    ["one deployment", <DeploymentDetail api={api} item="serve-a/chat" />, "Copies ready", "2"],
    ["tenants", <Tenants api={api} />, "Tenants", "3"],
    ["API keys", <ApiKeys api={api} own="team-a" route={at("#/keys")} />, "Active", "2"],
    ["API keys", <ApiKeys api={api} own="team-a" route={at("#/keys")} />, "Revoked", "1refused once the gateway has the change"],
    ["invoices", <Invoices api={api} own="team-a" route={at("#/invoices")} />, "Last final invoice", "$0.02"],
    ["one invoice", <Invoices api={api} own="team-a" route={at(`#/invoices/window?${window}`)} />, "Requests", "120"],
    ["usage records", <UsageRecords api={api} route={at("#/records?tenant=team-a")} />, "Gateways being read", "2 of 3"],
    ["a tenant's training jobs", <TenantTraining api={api} />, "Waiting", "2"],
    ["a tenant's queues", <TenantQueues api={api} />, "GPUs in use", "1"],
    ["a tenant's quota", <TenantQuota api={api} />, "GPUs in use", "3 of 4"],
  ];

  it.each(PAGES)("fills %s", async (_, page, label, value) => {
    const { container } = render(page);
    await waitFor(() => expect(screen.getAllByText(label).map((t) => t.closest("li")?.textContent ?? "").join()).toContain(`${label}${value}`));
    expect(refused).toEqual([]);
    expect(container).not.toHaveTextContent(/undefined|NaN|Invalid Date|[Nn]ot known now/);
    expect(container.querySelector(".state-missing")).toBeNull();
  });

  // This invoice holds a settlement of $0.013 beside what its two models cost.
  it("puts no total beside the models' parts that they do not add up to", async () => {
    render(<Invoices api={api} own="team-a" route={at(`#/invoices/window?${window}`)} />);
    const bar = await screen.findByRole("img", { name: /^Amount per model/ });
    expect(bar.closest("figure")).not.toHaveTextContent("0.031734");
    expect(bar.closest("figure")).toHaveTextContent("What an administrator settled is not in it");
  });

  it("does not count the faults of nodes whose health nobody could read", async () => {
    const data = { ...answers.NODES, sources: { ...answers.NODES.sources, nodeHealth: { state: "missing", detail: "nodeHealth: it answered 403" } }, nodes: answers.NODES.nodes.map((n) => ({ ...n, health: null })) };
    const listNodes = () => Promise.resolve({ data, source: LIVE });
    const fault = async () => (await screen.findByText("Nodes with a fault")).closest("li") as HTMLElement;
    const { unmount } = render(<GpuNodes api={fakeApi({ listNodes })} />);
    expect(await fault()).toHaveTextContent("Nodes with a fault—");
    expect(screen.getByText("Free on ready nodes").closest("li")).toHaveTextContent("Free on ready nodes—not known without the faults");
    expect(screen.queryByText("Ready")).toBeNull();
    expect(screen.getAllByText("Ready, faults not known").length).toBeGreaterThan(0);
    unmount();
    render(<Home api={{ ...createSampleApi(), listNodes }} alarms={NO_ALARMS} tenant={undefined} />);
    const tile = await fault();
    await waitFor(() => expect(tile).toHaveTextContent("—GPU faults are not known now"));
  });

  it.each([
    ["GPU nodes", (cut: ConsoleApi) => <GpuNodes api={cut} />],
    ["queues", (cut: ConsoleApi) => <Queues api={cut} />],
    ["quotas", (cut: ConsoleApi) => <Quotas api={cut} />],
  ])("finds nothing calm in a list of %s that was cut", async (_, page) => {
    // Every row in it is sound, so only the cut itself keeps the page from saying that all is well.
    const cut = <T extends object>(data: T) => () => Promise.resolve({ data: { ...data, truncated: true }, source: LIVE });
    const listNodes = cut({ ...answers.NODES, nodes: answers.NODES.nodes.filter((n) => n.name === "gpu-node-2") });
    const listQueues = cut({ ...answers.QUEUES, clusterQueues: answers.QUEUES.clusterQueues.filter((q) => q.active) });
    const listQuotas = cut({ ...answers.QUOTAS, quotas: answers.QUOTAS.quotas.filter((q) => q.tenant === "team-a") });
    render(page(fakeApi({ listNodes, listQueues, listQuotas, listWaiting: cut(answers.WAITING) })));
    expect((await screen.findAllByText(/^There are more/)).length).toBeGreaterThan(0);
    expect(screen.getByRole("list", { name: "Key figures" })).not.toHaveTextContent(/none is out|nothing waits|all of them/);
  });

  // One of the four on the list is switched off and asks for nothing.
  it("counts only the work that waits for GPUs", async () => {
    render(<Home api={{ ...createSampleApi(), listWaiting: api.listWaiting }} alarms={NO_ALARMS} tenant={undefined} />);
    const tile = (await screen.findByText("Waiting for GPUs")).closest("li") as HTMLElement;
    await waitFor(() => expect(tile).toHaveTextContent("3 workloadsthey ask for 9 GPUs"));
  });

  it("does not repeat the server's key of a source that is missing", async () => {
    const sources = { recoveryTests: { state: "missing", detail: "recoveryTests: it could not be reached" } };
    render(<RecoveryTests api={fakeApi({ listRecoveryTests: () => Promise.resolve({ data: { ...answers.RECOVERY, sources, tests: [] }, source: LIVE }) })} />);
    expect(await screen.findByText("The source behind this did not answer: it could not be reached")).toBeInTheDocument();
  });

  // The server's schema lets a condition come without its time.
  it("shows a condition whose time the cluster did not give", async () => {
    const { deployment } = answers.DEPLOYMENT;
    const untimed: DeploymentAnswer = { ...answers.DEPLOYMENT, deployment: { ...deployment, conditions: deployment.conditions.map((c) => ({ ...c, lastTransitionTime: null })) } };
    render(<DeploymentDetail api={fakeApi({ getDeployment: () => Promise.resolve({ data: untimed, source: LIVE }) })} item="serve-a/chat" />);
    const row = (await screen.findByText("MinimumReplicasAvailable")).closest("tr") as HTMLElement;
    expect(within(row).getAllByRole("cell").at(-1)).toHaveTextContent(/^—$/);
  });
});
