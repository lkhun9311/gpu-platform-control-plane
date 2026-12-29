import { act, render, screen, within } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { ApiError } from "../api/client";
import type { Deployment } from "../api/types";
import { fmtSecond } from "../time";
import { LIVE, fakeApi, never } from "../test-helpers";
import { Deployments, ROLLOUT_POLL_MS, SETTLED_POLL_MS, rolloutState } from "./Deployments";

function dep(over: Partial<Deployment>): Deployment {
  return {
    namespace: "tenant-a",
    name: "llm",
    model: "example-model",
    generation: 2,
    observedGeneration: 2,
    desiredReplicas: 2,
    readyReplicas: 2,
    engineProfile: null,
    routingPolicy: null,
    phase: "Ready",
    lastTransitionTime: "2026-12-04T09:00:00Z",
    conditions: [{ type: "Available", status: "True", reason: "MinimumReplicasAvailable" }],
    ...over,
  };
}

function kpi(label: string): HTMLElement {
  const tile = within(screen.getByRole("list", { name: "Key figures" }))
    .getAllByRole("listitem")
    .find((li) => li.textContent?.startsWith(label));
  if (!tile) throw new Error(`no KPI tile ${label}`);
  return tile;
}

afterEach(() => {
  vi.useRealTimers();
});

describe("rolloutState", () => {
  it("says a spec change the controller has not observed before trusting the phase", () => {
    expect(rolloutState(dep({ generation: 3, observedGeneration: 2, phase: "Ready" }))).toBe("not-observed");
  });
  it("counts missing ready replicas as a rollout even when the phase lags", () => {
    expect(rolloutState(dep({ readyReplicas: 1 }))).toBe("rolling-out");
  });
  it("does not judge an externally scaled deployment against spec.replicas", () => {
    expect(rolloutState(dep({ desiredReplicas: null, readyReplicas: 1 }))).toBe("ready");
  });
  it("keeps the controller's Pending rather than calling it a rollout", () => {
    expect(rolloutState(dep({ phase: "Pending", readyReplicas: 0 }))).toBe("pending");
  });
  it("reports degraded", () => {
    expect(rolloutState(dep({ phase: "Degraded", readyReplicas: 0 }))).toBe("degraded");
  });
});

describe("Deployments screen", () => {
  it("opens with a plain-English headline", () => {
    render(<Deployments api={fakeApi({ listDeployments: () => never() })} />);
    expect(screen.getByRole("heading", { level: 1 })).toHaveTextContent("Deployments");
    expect(screen.getByText(/whether its rollout has finished/)).toBeInTheDocument();
  });

  it("shows a loading state", () => {
    render(<Deployments api={fakeApi({ listDeployments: () => never() })} />);
    expect(screen.getByRole("status", { name: "Loading deployments" })).toBeInTheDocument();
  });

  it("shows an unreachable source as an error with a hint and a retry", async () => {
    const api = fakeApi({ listDeployments: () => Promise.reject(new ApiError(0, "could not reach /k8s")) });
    render(<Deployments api={api} />);
    const alert = await screen.findByRole("alert");
    expect(alert).toHaveTextContent("unreachable");
    expect(alert).toHaveTextContent("could not reach /k8s");
    expect(within(alert).getByRole("button", { name: "Retry" })).toBeInTheDocument();
  });

  it("shows an empty state", async () => {
    render(<Deployments api={fakeApi({ listDeployments: () => Promise.resolve({ data: [], source: LIVE }) })} />);
    expect(await screen.findByText("No model deployments yet")).toBeInTheDocument();
  });

  it("shows KPI tiles and rows with measured replica counts and source", async () => {
    const data = [
      dep({ name: "a" }),
      dep({ name: "b", phase: "Progressing", readyReplicas: 1, generation: 4, observedGeneration: 4 }),
    ];
    render(<Deployments api={fakeApi({ listDeployments: () => Promise.resolve({ data, source: LIVE }) })} />);
    await screen.findByRole("table");
    expect(kpi("Model deployments")).toHaveTextContent("2");
    expect(kpi("Ready")).toHaveTextContent(/^Ready\s*1\s*of 2/);
    expect(kpi("Ready replicas")).toHaveTextContent(/3\s*of 4/);
    expect(screen.getByText("1 / 2")).toBeInTheDocument();
    expect(screen.getByText("4 / 4")).toBeInTheDocument();
    expect(within(screen.getByRole("table")).getByText("Rolling out")).toBeInTheDocument();
    expect(screen.getByLabelText("data source")).toHaveTextContent("Live");
  });

  it("polls fast while a rollout is in progress and picks up the finished state", async () => {
    vi.useFakeTimers();
    const list = vi
      .fn()
      .mockResolvedValueOnce({ data: [dep({ readyReplicas: 1, phase: "Progressing" })], source: LIVE })
      .mockResolvedValue({ data: [dep({})], source: LIVE });
    render(<Deployments api={fakeApi({ listDeployments: list })} />);
    await act(() => vi.advanceTimersByTimeAsync(0));
    expect(within(screen.getByRole("table")).getByText("Rolling out")).toBeInTheDocument();
    await act(() => vi.advanceTimersByTimeAsync(ROLLOUT_POLL_MS));
    expect(list).toHaveBeenCalledTimes(2);
    expect(within(screen.getByRole("table")).getByText("Ready")).toBeInTheDocument();
    // Once settled, the next poll waits the long interval.
    await act(() => vi.advanceTimersByTimeAsync(ROLLOUT_POLL_MS));
    expect(list).toHaveBeenCalledTimes(2);
    await act(() => vi.advanceTimersByTimeAsync(SETTLED_POLL_MS));
    expect(list).toHaveBeenCalledTimes(3);
  });

  it("keeps the last table on a failed poll and marks it stale", async () => {
    vi.useFakeTimers();
    const list = vi
      .fn()
      .mockResolvedValueOnce({ data: [dep({ readyReplicas: 1 })], source: LIVE })
      .mockRejectedValue(new ApiError(503, "/k8s answered 503"));
    render(<Deployments api={fakeApi({ listDeployments: list })} />);
    await act(() => vi.advanceTimersByTimeAsync(0));
    const loaded = fmtSecond(new Date());
    await act(() => vi.advanceTimersByTimeAsync(ROLLOUT_POLL_MS));
    expect(screen.getByRole("alert")).toHaveTextContent("Stale");
    // The time is the last good load's and not the failed one's.
    expect(screen.getByRole("alert")).toHaveTextContent(`at ${loaded} UTC, and may be out of date`);
    expect(screen.getByText("1 / 2")).toBeInTheDocument();
  });

  it("explains prefix cache with a glossary tooltip", async () => {
    const data = [dep({ engineProfile: "v0.27.1-a10g-prefix-cache", routingPolicy: "PrefixAffinity" })];
    render(<Deployments api={fakeApi({ listDeployments: () => Promise.resolve({ data, source: LIVE }) })} />);
    const trigger = await screen.findByRole("button", { name: "Prefix cache" });
    expect(trigger).toHaveAccessibleDescription(/computed start of recent prompts/);
  });
});
