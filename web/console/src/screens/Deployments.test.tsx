import { act, render, screen } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { ApiError } from "../api/client";
import type { Deployment } from "../api/types";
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
    phase: "Ready",
    lastTransitionTime: "2026-12-04T09:00:00Z",
    conditions: [{ type: "Available", status: "True", reason: "MinimumReplicasAvailable" }],
    ...over,
  };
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
  it("reports degraded", () => {
    expect(rolloutState(dep({ phase: "Degraded", readyReplicas: 0 }))).toBe("degraded");
  });
});

describe("Deployments screen", () => {
  it("shows a loading state", () => {
    render(<Deployments api={fakeApi({ listDeployments: () => never() })} />);
    expect(screen.getByText("Loading InferenceDeployments…")).toBeInTheDocument();
  });

  it("shows an unreachable source as an error with a hint", async () => {
    const api = fakeApi({ listDeployments: () => Promise.reject(new ApiError(0, "could not reach /k8s")) });
    render(<Deployments api={api} />);
    const alert = await screen.findByRole("alert");
    expect(alert).toHaveTextContent("unreachable");
    expect(alert).toHaveTextContent("could not reach /k8s");
  });

  it("shows an empty state", async () => {
    render(<Deployments api={fakeApi({ listDeployments: () => Promise.resolve({ data: [], source: LIVE }) })} />);
    expect(await screen.findByText(/No InferenceDeployment exists/)).toHaveAttribute("role", "status");
  });

  it("lists deployments with their measured replica counts and source", async () => {
    const data = [
      dep({ name: "a" }),
      dep({ name: "b", phase: "Progressing", readyReplicas: 1, generation: 4, observedGeneration: 4 }),
    ];
    render(<Deployments api={fakeApi({ listDeployments: () => Promise.resolve({ data, source: LIVE }) })} />);
    expect(await screen.findByText("2 InferenceDeployments, 1 not Ready (polling every 3s)")).toBeInTheDocument();
    expect(screen.getByText("1/2")).toBeInTheDocument();
    expect(screen.getByText("4/4")).toBeInTheDocument();
    expect(screen.getByText("Rolling out")).toBeInTheDocument();
    expect(screen.getByLabelText("data source")).toHaveTextContent("Live: test source");
  });

  it("polls fast while a rollout is in progress and picks up the finished state", async () => {
    vi.useFakeTimers();
    const list = vi
      .fn()
      .mockResolvedValueOnce({ data: [dep({ readyReplicas: 1, phase: "Progressing" })], source: LIVE })
      .mockResolvedValue({ data: [dep({})], source: LIVE });
    render(<Deployments api={fakeApi({ listDeployments: list })} />);
    await act(() => vi.advanceTimersByTimeAsync(0));
    expect(screen.getByText("Rolling out")).toBeInTheDocument();
    await act(() => vi.advanceTimersByTimeAsync(ROLLOUT_POLL_MS));
    expect(list).toHaveBeenCalledTimes(2);
    expect(screen.getByText("Ready")).toBeInTheDocument();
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
    await act(() => vi.advanceTimersByTimeAsync(ROLLOUT_POLL_MS));
    expect(screen.getByRole("alert")).toHaveTextContent("may be out of date");
    expect(screen.getByText("1/2")).toBeInTheDocument();
  });
});
