import { cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { ApiError, type ConsoleApi } from "../api/client";
import { sampleAlarms, sampleChanges, sampleGraph, sampleIncident, sampleLogs, sampleRequests } from "../api/sample-ops";
import type { Incident } from "../api/types";
import { parseRoute, useRoute } from "../route";
import { LIVE, fakeApi, never } from "../test-helpers";
import { useAlarms } from "../useAlarms";
import { AlarmDetail } from "./AlarmDetail";
import { Alarms } from "./Alarms";
import { Home } from "./Home";
import { Logs } from "./Logs";
import { RequestDetail } from "./RequestDetail";
import { Requests } from "./Requests";

const NOW = Date.now();
const live = <T,>(data: T) => Promise.resolve({ data, source: LIVE });
const MISSING = { state: "missing", detail: "Prometheus did not answer in 5 s" };

function opsApi(over: Partial<ConsoleApi> = {}): ConsoleApi {
  return fakeApi({
    listAlarms: vi.fn(() => live(sampleAlarms(NOW))),
    getAlarmGraph: vi.fn((_: string, r) => live(sampleGraph(r.from, r.to, NOW))),
    searchLogs: vi.fn((f) => live(sampleLogs(f, NOW))),
    listRequests: vi.fn((f) => live(sampleRequests(f, NOW))),
    explainRequest: vi.fn(({ requestId }) => live(sampleIncident(requestId, NOW))),
    listAuditEvents: vi.fn(() => live({ entries: sampleChanges(NOW), next: null })),
    listDeployments: vi.fn(() => live([])),
    getUsage: vi.fn(() => live({ scope: "s", notice: "n", from: "", to: "", lostRecords: 0, tenants: [] })),
    getLatency: vi.fn(() => live({ window: "1h" as const, histograms: [] })),
    ...over,
  });
}

type Draw = (p: { api: ConsoleApi; alarms: ReturnType<typeof useAlarms>; route: ReturnType<typeof useRoute> }) => React.ReactNode;

function Page({ api, draw }: { api: ConsoleApi; draw: Draw }) {
  return draw({ api, alarms: useAlarms(api, true), route: useRoute() });
}

function open(hash: string, draw: Draw, over: Partial<ConsoleApi> = {}) {
  window.location.hash = hash;
  const api = opsApi(over);
  render(<Page api={api} draw={draw} />);
  return api;
}

beforeEach(() => {
  window.location.hash = "";
});
afterEach(() => {
  window.location.hash = "";
});

describe("Alarms", () => {
  const draw: Draw = ({ alarms }) => <Alarms alarms={alarms} />;

  it("puts a firing critical alarm first, and shows the quiet rules on asking", async () => {
    open("#/alarms", draw);
    const names = () => within(screen.getByRole("table")).getAllByRole("rowheader").map((c) => within(c).getByRole("link").textContent);
    await screen.findByRole("table");
    expect(names()).toEqual(["GatewayStreamLossBurnFast", "GatewayResponsesCutShort", "GatewayStreamFirstContentBurnFast"]);
    await userEvent.click(screen.getByRole("radio", { name: "All rules" }));
    expect(names()).toHaveLength(4);
  });

  it("does not call a source that did not answer a calm platform", async () => {
    open("#/alarms", draw, { listAlarms: () => live({ alarms: [], truncated: false, source: MISSING }) });
    expect(await screen.findByText(/Prometheus did not answer in 5 s/)).toBeInTheDocument();
    expect(screen.queryByText("No alarm is set up")).toBeNull();
    expect(screen.queryByText("Nothing needs attention")).toBeNull();
    expect(screen.queryByText(/0 firing/)).toBeNull();
  });

  it("does not show a rule nobody could evaluate as one that is met", async () => {
    const list = sampleAlarms(NOW);
    open("#/alarms", draw, { listAlarms: () => live({ ...list, alarms: list.alarms.slice(3).map((a) => ({ ...a, state: "unknown", summary: "Model {{ $labels.model }} is late" })) }) });
    expect(await screen.findByText("Not known")).toBeInTheDocument();
    expect(screen.getByText("Model (model) is late")).toBeInTheDocument();
    expect(screen.queryByText("Nothing needs attention")).toBeNull();
  });

  it("keeps the last answer through a failure and says how old it is", async () => {
    let fail = false;
    open("#/alarms", draw, { listAlarms: () => (fail ? Promise.reject(new ApiError(503, "no answer")) : live(sampleAlarms(NOW))) });
    await screen.findByRole("table");
    fail = true;
    await userEvent.click(screen.getByRole("button", { name: "Refresh" }));
    expect(await screen.findByRole("alert")).toHaveTextContent(/UTC/);
    expect(screen.getByRole("table")).toBeInTheDocument();
    expect(screen.queryByText(/2 firing/)).toBeNull();
  });

  it("says when it is refused", async () => {
    open("#/alarms", draw, { listAlarms: () => Promise.reject(new ApiError(403, "admins only")) });
    expect(await screen.findByRole("alert")).toBeInTheDocument();
    expect(screen.queryByRole("table")).toBeNull();
  });
});

describe("AlarmDetail", () => {
  const draw: Draw = (p) => <AlarmDetail {...p} />;
  const PAGE = "#/alarms/GatewayStreamLossBurnFast";

  it("does not say that an alarm is gone when the list it is not in was cut", async () => {
    const first = open("#/alarms/NoSuchAlarm", draw, { listAlarms: () => live({ ...sampleAlarms(NOW), truncated: true }) });
    expect(await screen.findByText("This alarm is not among those listed")).toBeInTheDocument();
    expect(first.getAlarmGraph).toHaveBeenCalled();
    cleanup();
    open("#/alarms/NoSuchAlarm", draw);
    expect(await screen.findByText("Prometheus has no alarm of this name")).toBeInTheDocument();
  });

  it("counts firing alarms as at least so many only when the list was cut within them", async () => {
    const all = sampleAlarms(NOW);
    const firing = all.alarms.filter((a) => a.state === "firing");
    for (const [list, want] of [
      [{ ...all, alarms: firing, truncated: true }, `${firing.length}+`],
      [{ ...all, alarms: firing, truncated: false }, String(firing.length)],
      [{ ...all, truncated: true }, String(firing.length)],
    ] as const) {
      open("#/alarms", ({ alarms }) => <output>{alarms.firingText}</output>, { listAlarms: () => live(list) });
      await waitFor(() => expect(screen.getByRole("status")).toHaveTextContent(new RegExp(`^${want.replace("+", "\\+")}$`)));
      cleanup();
    }
  });

  it("shows the graph, what was cut short, and the change before it as a place to look and not the cause", async () => {
    open(PAGE, draw);
    expect(await screen.findByRole("slider")).toBeInTheDocument();
    const before = screen.getByRole("region", { name: "Changes in the hour before" });
    expect(await within(before).findByText("load/qwen-long")).toBeInTheDocument();
    // The older changes are more than an hour before the alarm.
    expect(within(before).getAllByText(/minutes before$/).map((e) => e.textContent)).toEqual(["4 minutes before", "42 minutes before", "54 minutes before"]);
    expect(before).toHaveTextContent("a place to look first. It is not proof of the cause.");
    expect(within(screen.getByRole("region", { name: "Requests cut short" })).getAllByRole("row").length).toBeGreaterThan(1);
  });

  it("asks for the range in the address, and hands it to the logs", async () => {
    const from = "2026-12-28T06:00:00.000Z";
    const to = "2026-12-28T07:00:00.000Z";
    const api = open(`${PAGE}?from=${from}&to=${to}`, draw);
    await waitFor(() => expect(api.getAlarmGraph).toHaveBeenCalledWith("GatewayStreamLossBurnFast", { from: new Date(from), to: new Date(to) }, expect.anything()));
    const logs = parseRoute(screen.getByRole("link", { name: "View logs" }).getAttribute("href") ?? "");
    expect(Object.fromEntries(logs.query)).toEqual({ from, to });
    await userEvent.click(screen.getByRole("radio", { name: "6 hours" }));
    await waitFor(() => expect(window.location.hash).toBe(`${PAGE}?range=6h`));
  });

  it("says that an alarm has no graph, and a graph without values is no zero", async () => {
    open(PAGE, draw, { getAlarmGraph: () => Promise.reject(new ApiError(404, "no graph")) });
    expect(await screen.findByText("This alarm has no graph")).toBeInTheDocument();
  });

  it("does not draw a graph without values as zero", async () => {
    open(PAGE, draw, { getAlarmGraph: () => live({ unit: "ratio" as const, stepSeconds: 60, limit: 0.1, condition: "c", truncated: false, series: [{ name: "a", labels: {}, limit: null, points: [[new Date().toISOString(), null]] }], source: { state: "answered" } }) });
    expect(await screen.findByText("No value in this window")).toBeInTheDocument();
    expect(screen.queryByRole("slider")).toBeNull();
  });

  it("says when the audit log was not read back far enough", async () => {
    open(PAGE, draw, { listAuditEvents: () => live({ entries: [], next: 5 }) });
    expect(await screen.findByText(/was not read back that far/)).toBeInTheDocument();
    expect(screen.queryByText("No recorded change")).toBeNull();
  });

  it("draws the model the alarm is about, and another on asking", async () => {
    const both = (from: Date, to: Date) => {
      const g = sampleGraph(from, to, NOW);
      return { ...g, series: ["chat-8b", "qwen-long"].flatMap((model) => g.series.map((s) => ({ ...s, labels: { ...s.labels, model } }))) };
    };
    open(PAGE, draw, { getAlarmGraph: (_, r) => live(both(r.from, r.to)) });
    const choice = await screen.findByLabelText("Shown for");
    await waitFor(() => expect(choice).toHaveValue("model qwen-long, namespace gpu-platform-control-plane-system"));
    await userEvent.selectOptions(choice, "model chat-8b, namespace gpu-platform-control-plane-system");
    expect(choice).toHaveValue("model chat-8b, namespace gpu-platform-control-plane-system");
    expect(within(screen.getByRole("list", { name: "Legend" })).getAllByRole("listitem")).toHaveLength(4);
  });

  it("opens no address of a rule that is not a web page", async () => {
    const alarms = sampleAlarms(NOW);
    alarms.alarms = alarms.alarms.map((a) => ({ ...a, runbook: "javascript:alert(1)" }));
    open(PAGE, draw, { listAlarms: () => live(alarms) });
    expect(await screen.findByText(/^Runbook: javascript/)).toBeInTheDocument();
    expect(screen.queryByRole("link", { name: /Runbook/ })).toBeNull();
  });
});

describe("Logs", () => {
  const draw: Draw = ({ api, route }) => <Logs api={api} route={route} />;

  it("searches what the address says, and puts a new search in the address", async () => {
    const api = open("#/logs?range=6h&tenant=load", draw);
    await screen.findByRole("list", { name: "Log lines, newest first" });
    expect(api.searchLogs).toHaveBeenLastCalledWith(expect.objectContaining({ tenant: "load", component: "" }), expect.anything());
    await userEvent.type(screen.getByLabelText("Component"), "gateway{Enter}");
    await waitFor(() => expect(api.searchLogs).toHaveBeenLastCalledWith(expect.objectContaining({ tenant: "load", component: "gateway" }), expect.anything()));
    expect(window.location.hash).toBe("#/logs?range=6h&tenant=load&component=gateway");
    // The same search again asks again, for newer lines.
    const before = vi.mocked(api.searchLogs).mock.calls.length;
    await userEvent.click(screen.getByRole("button", { name: "Search" }));
    await waitFor(() => expect(api.searchLogs).toHaveBeenCalledTimes(before + 1));
  });

  it("shows the chosen line in full, with a link to its request that names the tenant and the entry", async () => {
    open("#/logs", draw);
    const list = await screen.findByRole("list", { name: "Log lines, newest first" });
    await userEvent.click(within(list).getByRole("button", { name: /request finished/ }));
    const line = screen.getByRole("complementary", { name: "The chosen line" });
    expect(line).toHaveTextContent("upstream_aborted");
    expect(within(line).getByRole("link", { name: "Open request" })).toHaveAttribute("href", "#/requests/446de20d27a7dbf7?tenant=load&entryId=e-446de2");
  });

  it("offers no report for a request whose ID was kept as a hash only", async () => {
    open("#/logs", draw, {
      searchLogs: (f) => {
        const a = sampleLogs(f, NOW);
        return live({ ...a, lines: a.lines.slice(1, 2).map((l) => ({ ...l, requestId: `sha256:${"a".repeat(64)}` })) });
      },
    });
    expect(await screen.findByText(/Only a hash of this request ID was kept/)).toBeInTheDocument();
    expect(screen.queryByRole("link", { name: "Open request" })).toBeNull();
  });

  it("tells no match, no answer and a cut list apart", async () => {
    const empty = { bucketSeconds: 60, lines: [], buckets: [], truncated: false, source: { state: "answered" } };
    const { unmount } = render(<Page api={opsApi({ searchLogs: () => live(empty) })} draw={draw} />);
    expect(await screen.findByText("No line matches")).toBeInTheDocument();
    unmount();
    const second = render(<Page api={opsApi({ searchLogs: () => live({ ...empty, source: { state: "missing", detail: "store down" } }) })} draw={draw} />);
    expect(await screen.findByText(/store down/)).toBeInTheDocument();
    expect(screen.queryByText("No line matches")).toBeNull();
    expect(screen.queryByText(/Live from/)).toBeNull();
    second.unmount();
    render(<Page api={opsApi({ searchLogs: (f) => live({ ...sampleLogs(f, NOW), truncated: true }) })} draw={draw} />);
    expect(await screen.findByText(/There are more lines than the/)).toBeInTheDocument();
  });

  it("shows loading", () => {
    open("#/logs", draw, { searchLogs: () => never() });
    expect(screen.getByRole("status", { name: "Searching the logs" })).toBeInTheDocument();
  });
});

describe("Requests", () => {
  const draw: Draw = ({ api, route }) => <Requests api={api} route={route} />;

  it("opens on the ones cut short, and lists all on asking", async () => {
    const api = open("#/requests", draw);
    await screen.findByRole("table");
    expect(api.listRequests).toHaveBeenLastCalledWith(expect.objectContaining({ outcome: "cut" }), expect.anything());
    await userEvent.click(screen.getByRole("radio", { name: "All" }));
    await waitFor(() => expect(api.listRequests).toHaveBeenLastCalledWith(expect.objectContaining({ outcome: undefined }), expect.anything()));
  });

  it("links no request whose ID was kept as a hash only, and calls no client that left a fault", async () => {
    open("#/requests", draw);
    await screen.findByRole("table");
    expect(screen.getByText("sha256:7be1f0c49…")).toBeInTheDocument();
    expect(screen.queryByRole("link", { name: /^sha256/ })).toBeNull();
    const left = screen.getByRole("row", { name: /client left/ });
    expect(left.querySelector(".status-bad")).toBeNull();
    expect(screen.getByRole("row", { name: /446de20d27a7dbf7/ }).querySelector(".status-bad")).not.toBeNull();
    expect(screen.getByRole("link", { name: "446de20d27a7dbf7" })).toHaveAttribute("href", expect.stringMatching(/tenant=load&entryId=/));
  });

  it("shows a duration nobody measured as a dash", async () => {
    const list = sampleRequests({ outcome: "cut", from: new Date(NOW - 7200e3), to: new Date(NOW) }, NOW);
    open("#/requests", draw, { listRequests: () => live({ ...list, truncated: true, requests: list.requests.slice(0, 1).map((r) => ({ ...r, durationMs: null, status: 0 })) }) });
    const row = (await screen.findAllByRole("row"))[1];
    expect(within(row as HTMLElement).getAllByText("—")).toHaveLength(2);
    expect(screen.getByText(/There are more/)).toBeInTheDocument();
  });
});

describe("RequestDetail", () => {
  const draw: Draw = ({ api, route }) => <RequestDetail api={api} route={route} />;

  it("answers why it ended, whether it was charged and what changed before it", async () => {
    const api = open("#/requests/446de20d27a7dbf7?tenant=load&entryId=e-446de2", draw);
    expect(await screen.findByText("The model server stopped after the answer had started.")).toBeInTheDocument();
    expect(api.explainRequest).toHaveBeenCalledWith({ requestId: "446de20d27a7dbf7", tenant: "load", entryId: "e-446de2" }, expect.anything());
    expect(screen.getByText("Not known")).toBeInTheDocument();
    expect(screen.getByText(/It is not proof of the cause/)).toBeInTheDocument();
    expect(within(screen.getByRole("list", { name: "What happened, in order" })).getAllByRole("listitem")).toHaveLength(9);
  });

  it("names a source that did not answer, and says nothing it held", async () => {
    const report: Incident = {
      ...sampleIncident("x", NOW),
      sources: { logs: { state: "missing", reason: "store down" }, usage: { state: "empty", reason: "no row" } },
      timeline: null, handlings: null, leftOut: null, ledgerGaps: null, changes: undefined, verdict: "unknown", why: "no source names a handling",
    } as unknown as Incident;
    open("#/requests/x", draw, { explainRequest: () => live(report) });
    expect(await screen.findByText("Logs: did not answer")).toBeInTheDocument();
    expect(screen.getByText("Logs: store down")).toBeInTheDocument();
    expect(screen.getAllByText("Not known")).toHaveLength(3);
    expect(screen.queryByText("Trace")).toBeNull();
  });
});

describe("Home", () => {
  const draw: Draw = ({ api, alarms }) => <Home api={api} alarms={alarms} tenant={undefined} />;

  it("asks for no graph of an alarm the server has none for", async () => {
    const getAlarmGraph = vi.fn(() => Promise.reject(new Error("asked")));
    const alarms = sampleAlarms(NOW);
    alarms.alarms = alarms.alarms.map((a) => ({ ...a, graph: false }));
    open("#/home", draw, { getAlarmGraph, listAlarms: () => live(alarms) });
    await screen.findByText(/losing streams fast enough/);
    expect(getAlarmGraph).not.toHaveBeenCalled();
    expect(screen.queryByText(/no graph/)).toBeNull();
  });

  it("leads with the most urgent alarm and links to it", async () => {
    open("#/home", draw);
    expect(await screen.findByRole("link", { name: "Investigate" })).toHaveAttribute("href", "#/alarms/GatewayStreamLossBurnFast");
    expect(screen.getByRole("link", { name: "1 more in alarm" })).toBeInTheDocument();
  });

  it("gives the count of the other alarms as a lower bound when the list was cut", async () => {
    open("#/home", draw, { listAlarms: () => live({ ...sampleAlarms(NOW), alarms: sampleAlarms(NOW).alarms.map((a) => ({ ...a, state: "firing" as const })), truncated: true }) });
    expect(await screen.findByRole("link", { name: /^at least \d+ more in alarm$/ })).toBeInTheDocument();
    expect(screen.queryByRole("link", { name: /^\d+ more in alarm$/ })).toBeNull();
  });

  it("shows a dash and the reason for a figure whose source failed, and never a zero", async () => {
    open("#/home", draw, { getUsage: () => Promise.reject(new ApiError(503, "down")), listDeployments: () => never() });
    const tiles = await screen.findByRole("list", { name: "Key figures" });
    await waitFor(() => expect(within(tiles).getAllByText(/^Not known now/)).toHaveLength(2));
    expect(within(tiles).getAllByText("—")).toHaveLength(4);
  });

  it("does not say that no alarm fires when nobody could ask", async () => {
    open("#/home", draw, { listAlarms: () => live({ alarms: [], truncated: false, source: MISSING }) });
    expect(await screen.findByText(/Prometheus did not answer in 5 s/)).toBeInTheDocument();
    expect(screen.queryByText(/No alarm/)).toBeNull();
  });
});
