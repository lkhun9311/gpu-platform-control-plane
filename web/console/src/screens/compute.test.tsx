import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { ApiError, type ConsoleApi } from "../api/client";
import type { GpuNode, NodeList, QueueList, RecoveryTest, TrainingJob, WaitingWorkload } from "../api/compute-types";
import { createControlApi } from "../api/controlApi";
import { createSampleApi } from "../api/sample";
import { DEFAULT_BASES } from "../api/sources";
import { fmtKrwText, fmtUsdText } from "../money";
import { parseRoute } from "../route";
import { LIVE, fakeApi } from "../test-helpers";
import { ApiKeys } from "./ApiKeys";
import { DeploymentDetail } from "./DeploymentDetail";
import { GpuNodes, cellsOf } from "./GpuNodes";
import { Home } from "./Home";
import { Invoices } from "./Invoices";
import { Models, modelState, modelsOf } from "./Models";
import { Queues, quotaRow } from "./Queues";
import { Quotas } from "./Quotas";
import { resultOf } from "./RecoveryTests";
import { TenantDeployments } from "./TenantDeployments";
import { Tenants } from "./Tenants";
import { whyOf } from "./Training";
import { UsageRecords } from "./UsageRecords";

const OK = { state: "answered" };
const MISSING = { state: "missing", detail: "nodes: the cluster did not answer in 5 s" };
const live = <T,>(data: T) => Promise.resolve({ data, source: LIVE });
const figure = async (label: string) => (await screen.findByText(label)).closest("li") as HTMLElement;

const NODE: GpuNode = { name: "n1", ready: true, schedulable: true, gpus: 4, gpusAllocatable: 4, gpusHeld: 2, health: null, holders: [{ tenant: "team-a", namespace: "a", pod: "p", gpus: 2 }] };
const nodes = (over: Partial<NodeList>): NodeList => ({ sources: { nodes: OK, nodeHealth: OK, pods: OK, quotaPolicies: OK }, truncated: false, nodes: [NODE], ...over });

beforeEach(() => {
  window.location.hash = "";
});

describe("GPU nodes", () => {
  const kinds = (n: GpuNode, watched = true) => cellsOf(n, (t) => `colour of ${t}`, watched).map((c) => c.kind);

  it("gives each GPU a cell, by who holds it", () => {
    expect(kinds(NODE)).toEqual(["colour of team-a", "colour of team-a", "free", "free"]);
    expect(kinds({ ...NODE, gpusAllocatable: 3 })).toEqual(["colour of team-a", "colour of team-a", "free", "off"]);
  });

  it("does not call the cards of a node that is out of use free, nor those whose use nobody knows", () => {
    expect(kinds({ ...NODE, holders: [], gpusHeld: 0, health: { phase: "Quarantine", since: null } })).toEqual(["off", "off", "off", "off"]);
    expect(kinds(NODE, false)).toEqual(["colour of team-a", "colour of team-a", "unknown", "unknown"]);
    expect(kinds({ ...NODE, schedulable: false }, false)).toEqual(["colour of team-a", "colour of team-a", "off", "off"]);
    expect(kinds({ ...NODE, holders: [], gpusHeld: null })).toEqual(["unknown", "unknown", "unknown", "unknown"]);
  });

  it("does not call a card free on a node that did not say how many it offers", () => {
    expect(kinds({ ...NODE, gpusAllocatable: null })).toEqual(["colour of team-a", "colour of team-a", "unknown", "unknown"]);
  });

  it("gives no total where one node did not say", async () => {
    render(<GpuNodes api={fakeApi({ listNodes: () => live(nodes({ nodes: [NODE, { ...NODE, name: "n2", gpusHeld: null, holders: [] }] })) })} />);
    expect(await figure("GPUs in use")).toHaveTextContent("—");
  });

  it("gives no total of a list that was cut, and says that it was", async () => {
    render(<GpuNodes api={fakeApi({ listNodes: () => live(nodes({ truncated: true })) })} />);
    expect(await figure("GPUs in use")).toHaveTextContent("—");
    expect(screen.getByText(/more nodes than/)).toBeInTheDocument();
  });

  it("does not show a cluster without GPUs when the cluster did not answer", async () => {
    render(<GpuNodes api={fakeApi({ listNodes: () => live(nodes({ nodes: [], sources: { nodes: MISSING } })) })} />);
    expect(await screen.findByText(/the cluster did not answer in 5 s/)).toBeInTheDocument();
    expect(screen.queryByText("No GPU node")).toBeNull();
    expect(screen.queryByText("GPUs in use")).toBeNull();
  });

  it("has the same in a table, with the pod that holds each GPU", async () => {
    render(<GpuNodes api={createSampleApi()} />);
    await userEvent.click(await screen.findByRole("button", { name: "Table" }));
    expect(screen.getByRole("row", { name: /gpu-node-3/ })).toHaveTextContent("finetune-code-0");
  });
});

describe("Queues and quotas", () => {
  it("counts what a queue borrowed as a part of its use, and not again", () => {
    expect(quotaRow("q", 9, 8, 1)?.parts.map((p) => p.value)).toEqual([8, 1, 0]);
    expect(quotaRow("q", 3, 8)?.parts.map((p) => p.value)).toEqual([3, 0, 5]);
    expect(quotaRow("q", null, 8)).toBeUndefined();
  });

  it("names a queue that has no bar, and says why work waits in Kueue's words", async () => {
    const q = { name: "gpu-a", tenant: "team-a", active: true, gpuQuota: 8, gpusUsed: 3, gpusBorrowed: 0, waiting: 1, admitted: 1 };
    const list: QueueList = { sources: { clusterQueues: OK, localQueues: OK, quotaPolicies: OK }, truncated: false, clusterQueues: [q, { ...q, name: "gpu-b", gpusUsed: null }], localQueues: [] };
    const work: WaitingWorkload = { namespace: "a", name: "job-later", tenant: "team-a", queue: "gpu-a", ownerKind: "Job", ownerName: "later", gpus: 4, priority: 5, stage: "queued", reason: "Pending", message: "4 more needed", createdAt: "2026-12-28T02:00:00Z", since: null };
    const unread = { ...work, name: "job-new", ownerName: "new", reason: "", message: "" };
    render(<Queues api={fakeApi({ listQueues: () => live(list), listWaiting: () => live({ sources: { workloads: OK }, truncated: false, workloads: [work, unread] }) })} />);
    expect(await screen.findByText(/^Without a bar.*gpu-b\.$/)).toBeInTheDocument();
    expect(await figure("GPUs in use")).toHaveTextContent("—");
    expect(await screen.findByRole("row", { name: /later/ })).toHaveTextContent("4 more needed");
    expect(screen.getByRole("row", { name: /new/ })).toHaveTextContent("Kueue has not looked at it yet");
  });

  it("does not say that nothing waits when Kueue's list is missing", async () => {
    render(<Queues api={{ ...createSampleApi(), listWaiting: () => live({ sources: { workloads: MISSING }, truncated: false, workloads: [] }) }} />);
    expect(await screen.findByText("What waits is not known")).toBeInTheDocument();
    expect(screen.queryByText("Nothing waits")).toBeNull();
  });

  it("does not call every queue open while one has no state", async () => {
    const { data } = await createSampleApi().listQueues();
    const listQueues = () => live({ ...data, truncated: false, clusterQueues: data.clusterQueues.map((q) => ({ ...q, active: q.active === false ? true : q.active })).map((q, i) => (i === 0 ? { ...q, active: null } : q)) }) as never;
    render(<Queues api={{ ...createSampleApi(), listQueues }} />);
    const tile = (await screen.findByText("Queues", { selector: "li *" })).closest("li") as HTMLElement;
    expect(tile).toHaveTextContent("1 not known to be open");
    expect(tile).not.toHaveTextContent("all of them open");
  });

  it("shows a quota whose use is not known without a bar and without a total", async () => {
    const q = { name: "a", tenant: "team-a", namespace: "a", gpuLimit: 4, gpusUsed: 4, usedFrom: "resourceQuota", requestsPerMinute: 60, burst: 10, phase: "Synced", phaseSince: null };
    const other = { ...q, name: "c", tenant: "team-c", gpusUsed: null, requestsPerMinute: null, burst: null, phase: "Degraded", message: "it exists already" };
    render(<Quotas api={fakeApi({ listQuotas: () => live({ sources: { quotaPolicies: OK }, truncated: false, quotas: [q, other] }) })} />);
    expect(await screen.findByText(/^Without a bar.*team-c\.$/)).toBeInTheDocument();
    expect(await figure("GPUs in use")).toHaveTextContent("—");
    expect(screen.getByRole("row", { name: /team-c/ })).toHaveTextContent("it exists already");
    expect(await figure("At their limit")).toHaveTextContent("At their limit—at least 1 with no room left");
  });
});

describe("Quotas in force", () => {
  it("does not say that every quota is in force while one is still being set up", async () => {
    const q = { name: "a", tenant: "team-a", namespace: "a", gpuLimit: 4, gpusUsed: 1, usedFrom: "resourceQuota", requestsPerMinute: 60, burst: 10, phase: "Synced", phaseSince: null };
    const listQuotas = () => live({ sources: { quotaPolicies: OK }, truncated: false, quotas: [q, { ...q, name: "b", tenant: "team-b", phase: "Pending" }] });
    render(<Quotas api={fakeApi({ listQuotas })} />);
    const tile = (await screen.findByText("Quotas", { selector: "li *" })).closest("li") as HTMLElement;
    expect(tile).toHaveTextContent("1 not in force yet");
    expect(tile).not.toHaveTextContent("all of them in force");
  });
});

describe("Training jobs", () => {
  const NOW = Date.parse("2026-12-28T02:30:00Z");
  const JOB: TrainingJob = { namespace: "a", name: "ddp", tenant: "team-a", queue: "gpu-a", phase: "Pending", pods: 2, gpusPerPod: 4, gpus: 8, distributed: true, readyRanks: null, maxRestarts: 2, attempts: [], createdAt: "2026-12-28T02:00:00Z", admittedAt: null, runningAt: null, admitToRunningSeconds: null, phaseSince: null };
  const WAIT: WaitingWorkload = { namespace: "a", name: "job-ddp", tenant: "team-a", queue: "gpu-a", ownerKind: "Job", ownerName: "ddp", gpus: 8, priority: 0, stage: "queued", reason: "Pending", message: "4 more needed", createdAt: "2026-12-28T02:00:00Z", since: "2026-12-28T02:10:00Z" };

  it("says where a job waits, for how long and why", () => {
    expect(whyOf(JOB, [WAIT], NOW)).toMatch(/gpu-a for 20 minutes.*Kueue says: 4 more needed/);
  });

  it("does not give a job the reason of another namespace's job with its name", () => {
    expect(whyOf(JOB, [{ ...WAIT, namespace: "b" }], NOW)).not.toContain("4 more needed");
  });

  it("tells a queue without a reason from one that did not answer", () => {
    expect(whyOf(JOB, undefined, NOW)).toContain("did not answer");
    expect(whyOf(JOB, [], NOW)).not.toContain("did not answer");
  });
});

describe("Recovery tests", () => {
  const TEST: RecoveryTest = { namespace: "a", name: "kill", scenario: "ServingPodKilled", targetKind: "InferenceDeployment", targetName: "chat", phase: "Complete", verdict: "Recovered", windowSeconds: 300, recoversWithinSeconds: 120, observedUnhealthy: true, recoveredAtSeconds: 41, relapsedAtSeconds: null, createdAt: "", startedAt: null, lastObservedAt: null };

  it("does not call a refused or a relapsed test recovered", () => {
    expect(resultOf(TEST)).toMatchObject({ label: "Recovered", tone: "ok" });
    expect(resultOf({ ...TEST, relapsedAtSeconds: 200 }).tone).toBe("warn");
    expect(resultOf({ ...TEST, phase: "Refused", verdict: null, reason: "nobody watched" })).toMatchObject({ label: "No result", text: "nobody watched" });
    expect(resultOf({ ...TEST, verdict: "NotRecovered", recoveredAtSeconds: 150 }).tone).toBe("bad");
  });
});

describe("Tenants, keys and invoices", () => {
  it("keeps every digit of an amount and never turns a missing one into nothing", () => {
    expect(fmtUsdText("1234567.123456789012")).toBe("$1,234,567.123456789012");
    expect(fmtKrwText("1680")).toBe("₩1,680");
    expect([fmtUsdText(null), fmtUsdText(""), fmtUsdText("n/a")]).toEqual(["—", "—", "—"]);
  });

  it("does not say that a tenant has no quota when the quotas did not answer", async () => {
    render(<Tenants api={{ ...createSampleApi(), listQuotas: () => Promise.reject(new ApiError(502, "x")) }} />);
    expect(await screen.findByRole("row", { name: /tenant-a/ })).toHaveTextContent("—");
    expect(await figure("Without a quota")).toHaveTextContent("—");
  });

  it("asks for a tenant's own keys whatever the address says, and not for the gateway's copy", async () => {
    const listKeys = vi.fn(createSampleApi("tenant-a").listKeys);
    const api = fakeApi({ listKeys });
    render(<ApiKeys api={api} own="tenant-a" route={parseRoute("#/keys?tenant=tenant-b")} />);
    expect(await screen.findByRole("row", { name: /key-0007/ })).not.toHaveTextContent("platform-admin");
    expect(listKeys.mock.calls.every(([t]) => t === "tenant-a")).toBe(true);
    expect(api.listTenants).not.toHaveBeenCalled();
    expect(api.getKeySnapshot).not.toHaveBeenCalled();
  });

  it("does not call missing billing an empty list", async () => {
    render(<Invoices api={fakeApi({ listInvoices: () => live({ source: { state: "missing", detail: "billing: no answer" }, truncated: false, invoices: [] }) })} own="tenant-a" route={parseRoute("#/invoices")} />);
    expect(await screen.findByText("The invoices are not known")).toBeInTheDocument();
    expect(screen.queryByText("No invoice yet")).toBeNull();
  });

  it("shows no total for an invoice that is not final", async () => {
    render(<Invoices api={createSampleApi()} own="tenant-a" route={parseRoute("#/invoices")} />);
    expect(within(await screen.findByRole("row", { name: /Dec 4, 00:00 to Dec 5/ })).getAllByText("—").length).toBeGreaterThan(0);
  });

  it("shows no other tenant's invoice when the one in a link is not there", async () => {
    const sample = createSampleApi();
    const { data } = await sample.listInvoices("tenant-a");
    const [invoice] = data.invoices;
    const getInvoice = vi.fn(sample.getInvoice);
    const link = (tenant: string) => parseRoute(`#/invoices/one?tenant=${tenant}&from=${invoice?.windowFrom}&to=${invoice?.windowTo}`);
    const { unmount } = render(<Invoices api={{ ...sample, getInvoice }} own={undefined} route={link("tenant-gone")} />);
    expect(await screen.findByText(/no tenant named tenant-gone, so its invoice cannot be shown/)).toBeInTheDocument();
    expect(getInvoice).not.toHaveBeenCalled();
    unmount();
    // A link that names no tenant is not answered with the first one's invoice.
    const unnamed = render(<Invoices api={{ ...sample, getInvoice }} own={undefined} route={parseRoute(`#/invoices/one?from=${invoice?.windowFrom}&to=${invoice?.windowTo}`)} />);
    expect(await screen.findByText(/does not say whose invoice it is/)).toBeInTheDocument();
    expect(getInvoice).not.toHaveBeenCalled();
    unnamed.unmount();
    const list = render(<Invoices api={sample} own="tenant-a" route={parseRoute("#/invoices")} />);
    expect((await screen.findAllByRole("link", { name: / to / }))[0]).toHaveAttribute("href", expect.stringContaining("tenant=tenant-a"));
    list.unmount();
    // A tenant's own link names the tenant too, and it is not in the list that only an administrator loads.
    render(<Invoices api={{ ...sample, getInvoice }} own="tenant-a" route={link("tenant-a")} />);
    await waitFor(() => expect(getInvoice).toHaveBeenCalled());
    expect(getInvoice.mock.calls[0]?.[0]).toBe("tenant-a");
    // Long enough for the empty list of tenants to arrive, after which the name could look unknown.
    await new Promise((done) => setTimeout(done, 50));
    expect(screen.queryByText(/no tenant named/)).toBeNull();
  });

  it("does not take an empty list of losses for proof that every record arrived", async () => {
    const source = { source: "gw-0", configured: true, holdsInvoices: true, caughtUp: "2026-12-28T09:00:00Z", stoppedAt: null };
    const show = (sources: object[], truncated = false) =>
      render(
        <UsageRecords
          api={{ ...createSampleApi(), listUsageSources: () => live({ sources, truncated }) as never, listUsageGaps: () => live({ gaps: [], truncated: false }) as never }}
          route={parseRoute("#/records?tenant=tenant-a")}
        />,
      );
    const first = show([source, { ...source, source: "gw-1", caughtUp: "2026-12-28T10:00:00Z" }]);
    expect(await screen.findByText(/read until Dec 28, 09:00 UTC, and a loss after that would not show yet/)).toBeInTheDocument();
    first.unmount();
    for (const [sources, truncated] of [[[source, { ...source, source: "gw-1", caughtUp: null }], false], [[source], true], [[], false], [[source, { ...source, source: "gw-2", configured: false, caughtUp: null }], false]] as const) {
      const again = show([...sources], truncated);
      expect(await screen.findByText(/Not every gateway is known to have been read, so a loss may not show/)).toBeInTheDocument();
      again.unmount();
    }
  });

  it("does not call read records complete, and leaves out a gateway no invoice waits for", async () => {
    const source = { source: "gw-0", configured: true, holdsInvoices: true, caughtUp: "2026-12-28T09:00:00Z", stoppedAt: null };
    const old = { ...source, source: "gw-9", configured: false, holdsInvoices: false, caughtUp: "2026-12-01T09:00:00Z" };
    render(<UsageRecords api={{ ...createSampleApi(), listUsageSources: () => live({ sources: [source, old], truncated: false }) as never }} route={parseRoute("#/records?tenant=tenant-a")} />);
    expect((await screen.findByText("Records read until")).closest("li")).toHaveTextContent("Dec 28, 09:00");
    expect(screen.queryByText(/complete until/)).toBeNull();
  });

  it("tells no time since the records were read from a list of gateways that was cut", async () => {
    const source = { source: "gw-0", configured: true, holdsInvoices: true, caughtUp: "2026-12-28T09:00:00Z", stoppedAt: null };
    render(<UsageRecords api={{ ...createSampleApi(), listUsageSources: () => live({ sources: [source], truncated: true }) as never }} route={parseRoute("#/records?tenant=tenant-a")} />);
    const tile = (await screen.findByText("Records read until")).closest("li") as HTMLElement;
    expect(tile).toHaveTextContent("the rest is not in this answer");
    expect(tile).not.toHaveTextContent("ago");
  });

  it("does not call every invoice final when the list was cut", async () => {
    const { data } = await createSampleApi().listInvoices("tenant-a");
    const listInvoices = () => live({ ...data, truncated: true, invoices: data.invoices.map((i) => ({ ...i, final: true })) }) as never;
    render(<Invoices api={{ ...createSampleApi(), listInvoices }} own="tenant-a" route={parseRoute("#/invoices")} />);
    expect((await screen.findByText("Not final")).closest("li")).toHaveTextContent("Not final—the rest is not in this answer");
  });

  it("does not say that no invoice is final when the list was cut and none of the seen ones is", async () => {
    const { data } = await createSampleApi().listInvoices("tenant-a");
    const listInvoices = () => live({ ...data, truncated: true, invoices: data.invoices.map((i) => ({ ...i, final: false })) }) as never;
    render(<Invoices api={{ ...createSampleApi(), listInvoices }} own="tenant-a" route={parseRoute("#/invoices")} />);
    expect((await screen.findByText("Last final invoice")).closest("li")).toHaveTextContent("the rest is not in this answer");
    expect(screen.queryByText("none is final yet")).toBeNull();
  });

  it("tells how far a gateway was read apart from when it stopped, and counts one that is configured again", async () => {
    const back = { source: "gw-0", configured: true, holdsInvoices: true, caughtUp: "2026-12-28T09:00:00Z", stoppedAt: "2026-12-28T11:00:00Z" };
    const gone = { source: "gw-1", configured: false, holdsInvoices: false, caughtUp: null, stoppedAt: "2026-12-28T12:00:00Z" };
    render(<UsageRecords api={{ ...createSampleApi(), listUsageSources: () => live({ sources: [back, gone], truncated: false }) as never }} route={parseRoute("#/records?tenant=tenant-a")} />);
    const table = await screen.findByRole("table", { name: "Gateways that write records" });
    const [first, second] = within(table).getAllByRole("row").slice(1);
    expect(first).toHaveTextContent(/Being read.*Dec 28, 09:00 UTC.*said to have stopped Dec 28, 11:00 UTC/);
    expect(second).toHaveTextContent(/Stopped for good—said to have stopped Dec 28, 12:00 UTC/);
    expect(screen.getByText("Gateways being read").closest("li")).toHaveTextContent("1 of 2");
  });

  it("asks for settlements by the exact window of an invoice", async () => {
    const sample = createSampleApi();
    const listSettlements = vi.fn(sample.listSettlements);
    const api: ConsoleApi = { ...sample, listSettlements };
    render(<UsageRecords api={api} route={parseRoute("#/records?tenant=tenant-a")} />);
    await waitFor(() => expect(listSettlements).toHaveBeenCalled());
    const { data } = await sample.listInvoices("tenant-a");
    const [tenant, range] = listSettlements.mock.calls[0] ?? [];
    expect(tenant).toBe("tenant-a");
    expect(data.invoices.map((i) => `${i.windowFrom} ${i.windowTo}`)).toContain(`${range?.from} ${range?.to}`);
  });
});

describe("Models and deployments", () => {
  it("calls a model ready only while the gateway offers it, when the gateway could be asked", async () => {
    const one = { name: "chat", model: "m", readyReplicas: 1 } as never;
    const state = (offered: string[] | undefined, deployments = [one]) => modelsOf(deployments, offered).map((m) => modelState(m).label);
    expect(state(["m"])).toEqual(["Ready"]);
    expect(state(undefined)).toEqual(["Ready"]);
    expect(state([])).toEqual(["Ready, but the gateway does not offer it"]);
    expect(state(["m"], [{ name: "chat", model: "m", readyReplicas: 0 } as never])).toEqual(["No copy ready"]);
    expect(state(["m"], [])).toEqual(["Not a deployment of yours"]);
    const sample = createSampleApi("tenant-a");
    render(<Models api={{ ...sample, listModels: () => live({ tenant: "tenant-a", models: [] }) as never }} mayChat />);
    await waitFor(() => expect(screen.getByText("Models ready").closest("li")).toHaveTextContent(/^Models ready0 of/));
  });

  it("does not take the gateway's list when it was made for another tenant than the one asked for", async () => {
    const sample = createSampleApi("tenant-a");
    render(<Models api={{ ...sample, listModels: () => live({ tenant: "tenant-b", models: ["m-b"] }) as never }} mayChat tenant="tenant-a" />);
    expect(await screen.findByRole("alert")).toBeInTheDocument();
    expect(screen.getByText("Offered by the gateway").closest("li")).toHaveTextContent("—");
    expect(screen.queryByText("m-b")).toBeNull();
  });

  it("does not ask the gateway for somebody who may not chat, because a refusal would end the session", async () => {
    const api = fakeApi({ listTenantDeployments: createSampleApi("tenant-a").listTenantDeployments });
    render(<Models api={api} mayChat={false} />);
    await screen.findByRole("table");
    expect(api.listModels).not.toHaveBeenCalled();
  });

  it("says the name of a deployment and of its model once when they are the same", async () => {
    const d = { name: "qwen-long", model: "qwen-long", state: "READY", readyReplicas: 1, desiredReplicas: 1, changedAt: null, reason: null };
    render(<TenantDeployments api={{ ...createSampleApi("tenant-a"), listTenantDeployments: () => live([d, { ...d, name: "other" }]) }} />);
    const [same, other] = (await screen.findAllByRole("rowheader")).map((c) => c.textContent);
    expect(same?.match(/qwen-long/g)).toHaveLength(1);
    expect(other).toContain("qwen-long");
  });

  it("leaves the figures around the deployments unknown when their sources fail", async () => {
    const d = { name: "chat", model: "m", state: "READY", readyReplicas: 1, desiredReplicas: 1, changedAt: null, reason: null };
    const down = () => Promise.reject(new ApiError(503, "x"));
    render(<TenantDeployments api={fakeApi({ listTenantDeployments: () => live([d]), getUsage: down, getTenantQuota: down })} />);
    const strip = await screen.findByRole("list", { name: "Key figures" });
    await waitFor(() => expect(within(strip).getAllByText("—").length).toBeGreaterThanOrEqual(3));
    expect(strip).toHaveTextContent("1 of 1");
  });

  it("shows one deployment, and one that is not there as unknown", async () => {
    const { unmount } = render(<DeploymentDetail api={createSampleApi()} item="tenant-c/embed-small" />);
    expect(await screen.findByRole("region", { name: "Release" })).toHaveTextContent("rel-embed-small-3");
    unmount();
    render(<DeploymentDetail api={createSampleApi()} item="tenant-c/gone" />);
    expect(await screen.findByText("This deployment is not known")).toBeInTheDocument();
  });
});

describe("The GPU side of Home", () => {
  const alarms = { list: undefined, data: undefined, error: undefined, updatedAt: undefined, loading: false, firing: undefined, firingText: undefined, refresh: () => undefined };

  it("links each figure to its page", async () => {
    render(<Home api={createSampleApi()} alarms={alarms} tenant={undefined} />);
    const tiles = await screen.findByRole("list", { name: "GPU figures" });
    await waitFor(() => expect(tiles).toHaveTextContent("16 of 21"));
    const to = within(tiles).getAllByRole("link").map((a) => a.getAttribute("href"));
    for (const page of ["#/nodes", "#/queues", "#/training"]) expect(to).toContain(page);
  });

  it("shows no zero for a cluster that did not answer", async () => {
    render(<Home api={{ ...createSampleApi(), listNodes: () => live(nodes({ nodes: [], sources: { nodes: MISSING } })) }} alarms={alarms} tenant={undefined} />);
    const tiles = await screen.findByRole("list", { name: "GPU figures" });
    await waitFor(() => expect(within(tiles).getAllByText("—")).toHaveLength(2));
  });
});

describe("The addresses of these reads", () => {
  it("names the session's own tenant, and refuses to ask without one", async () => {
    const asked: string[] = [];
    const fetchFn = vi.fn((url: RequestInfo | URL) => {
      asked.push(String(url));
      return Promise.resolve(new Response("{}", { headers: { "Content-Type": "application/json" } }));
    });
    const api = createControlApi({ ...DEFAULT_BASES, fetch: fetchFn }, "team-a");
    await api.listTenantTraining();
    await api.listTenantQueues();
    await api.getTenantQuota();
    await api.getDeployment("serve-a", "chat");
    expect(asked).toEqual(["/api/v1/tenants/team-a/training-jobs", "/api/v1/tenants/team-a/queues", "/api/v1/tenants/team-a/quota", "/api/v1/ops/deployments/serve-a/chat"]);
    await expect((async () => createControlApi({ ...DEFAULT_BASES, fetch: fetchFn }).getTenantQuota())()).rejects.toThrow();
  });
});
