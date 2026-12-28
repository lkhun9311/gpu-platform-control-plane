import { act, render, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";
import { ApiError } from "../api/client";
import type { Sourced, TenantDeployment } from "../api/types";
import { LIVE, fakeApi, never } from "../test-helpers";
import { MOVING_POLL_MS, SETTLED_POLL_MS, TenantDeployments } from "./TenantDeployments";

const READY: TenantDeployment = {
  name: "doc-summary",
  model: "llama-3.1-8b",
  state: "READY",
  readyReplicas: 2,
  desiredReplicas: 2,
  changedAt: "2026-12-27T09:12:00Z",
  reason: null,
};
const WAITING: TenantDeployment = {
  ...READY,
  name: "search-rerank",
  model: "bge-reranker",
  state: "WAITING",
  readyReplicas: 0,
  reason: { code: "QUOTA_USED_UP", message: "It is waiting for GPU quota.", action: "Stop something else that your tenant runs." },
};

const answer = (...data: TenantDeployment[]): Promise<Sourced<TenantDeployment[]>> => Promise.resolve({ data, source: LIVE });
const show = (load: () => Promise<Sourced<TenantDeployment[]>>) =>
  render(<TenantDeployments api={fakeApi({ listTenantDeployments: load })} />);

describe("A tenant's deployments", () => {
  afterEach(() => vi.useRealTimers());

  it("shows a loading state", () => {
    show(() => never());
    expect(screen.getByRole("status", { name: "Loading your deployments" })).toBeInTheDocument();
  });

  it("says when there is none", async () => {
    show(() => answer());
    expect(await screen.findByText("No deployments")).toBeInTheDocument();
  });

  it("puts the ones that do not answer first, with the reason and what to do", async () => {
    show(() => answer(READY, WAITING));
    expect(await screen.findByRole("heading", { name: "1 of 2 deployments are not answering" })).toBeInTheDocument();
    const silent = within(document.querySelector(".need-list") as HTMLElement).getByRole("listitem");
    expect(silent).toHaveTextContent("search-rerank");
    expect(silent).toHaveTextContent("Waiting");
    expect(silent).toHaveTextContent("0 of 2 ready");
    expect(silent).toHaveTextContent("It is waiting for GPU quota.Stop something else that your tenant runs.");
    expect(within(screen.getByRole("table")).getByRole("row", { name: /doc-summary/ })).toHaveTextContent("2 of 2 ready");
  });

  it("says when all of them answer", async () => {
    show(() => answer(READY, { ...READY, name: "chat", model: "qwen" }));
    expect(await screen.findByRole("heading", { name: "All 2 deployments are answering" })).toBeInTheDocument();
  });

  it("does not call an unreachable cluster an empty list", async () => {
    show(() => Promise.reject(new ApiError(503, "x", { code: "cluster_unreachable" })));
    expect(await screen.findByRole("alert")).toHaveTextContent("The cluster cannot be reached");
    expect(screen.getByRole("heading", { name: "Current state unknown" })).toBeInTheDocument();
    expect(screen.queryByText(/^No deployments/)).toBeNull();
  });

  it("keeps the last list with its time when the cluster stops answering", async () => {
    const load = vi.fn(() => answer(READY, WAITING));
    show(load);
    await screen.findByText("doc-summary");
    load.mockImplementation(() => Promise.reject(new ApiError(503, "x", { code: "cluster_unreachable" })));
    await userEvent.click(screen.getByRole("button", { name: "Refresh" }));
    expect(await screen.findByRole("heading", { name: "Current state unknown" })).toBeInTheDocument();
    expect(screen.getByRole("alert")).toHaveTextContent("Stale");
    expect(screen.getByRole("heading", { name: /^Not answering at \d/ })).toBeInTheDocument();
    expect(screen.getByRole("heading", { name: /^Answering requests at \d/ })).toBeInTheDocument();
    expect(screen.getByText("doc-summary")).toBeInTheDocument();
  });

  it("tells a tenant without a namespace so, and a refusal as one", async () => {
    const { unmount } = show(() => Promise.reject(new ApiError(404, "x", { code: "no_namespace" })));
    expect(await screen.findByRole("alert")).toHaveTextContent("Nothing is set up for this tenant yet");
    unmount();
    show(() => Promise.reject(new ApiError(403, "x")));
    expect(await screen.findByRole("alert")).toHaveTextContent("The source refused the request");
  });

  it("lets a deleted deployment go with the next load", async () => {
    const load = vi.fn(() => answer(READY, { ...READY, name: "chat", model: "qwen" }));
    show(load);
    await screen.findByText("chat");
    load.mockImplementation(() => answer(READY));
    await userEvent.click(screen.getByRole("button", { name: "Refresh" }));
    expect(await screen.findByRole("heading", { name: "Your deployment is answering" })).toBeInTheDocument();
    expect(screen.queryByText("chat")).toBeNull();
  });

  it("shows two deployments of one model as two", async () => {
    show(() => answer(READY, { ...READY, name: "doc-summary-2" }));
    expect(await screen.findByText("Same model name as doc-summary-2")).toBeInTheDocument();
    expect(screen.getByText("Same model name as doc-summary")).toBeInTheDocument();
  });

  it("does not count one without a model name as answering, and has words for a state it does not know", async () => {
    show(() => answer({ ...READY, model: "" }, { ...WAITING, state: "SOMETHING_NEW", reason: null }));
    expect(await screen.findByRole("heading", { name: "2 of 2 deployments are not answering" })).toBeInTheDocument();
    expect(screen.getByText("It has no model name, so no request can reach it.")).toBeInTheDocument();
    expect(screen.getByText("Unknown")).toBeInTheDocument();
    expect(screen.getByText("No copy of it is ready.")).toBeInTheDocument();
  });

  it("draws copies only while the wanted number is known and small", async () => {
    const { container } = show(() =>
      answer(
        { ...READY, readyReplicas: 1 },
        { ...READY, name: "many", desiredReplicas: 40, readyReplicas: 40 },
        { ...READY, name: "scaled", desiredReplicas: null },
      ),
    );
    expect(await screen.findByText("40 of 40 ready")).toBeInTheDocument();
    expect(container.querySelectorAll(".copies")).toHaveLength(1);
    expect(container.querySelectorAll(".copies i")).toHaveLength(2);
    expect(container.querySelectorAll(".copies i.on")).toHaveLength(1);
    expect(screen.getByText("2 ready, an autoscaler sets how many are wanted")).toBeInTheDocument();
  });

  it("asks sooner while one is moving", async () => {
    vi.useFakeTimers();
    const load = vi.fn(() => answer({ ...READY, state: "UPDATING" }));
    show(load);
    await act(() => vi.advanceTimersByTimeAsync(0));
    load.mockImplementation(() => answer(READY));
    await act(() => vi.advanceTimersByTimeAsync(MOVING_POLL_MS));
    expect(load).toHaveBeenCalledTimes(2);
    await act(() => vi.advanceTimersByTimeAsync(SETTLED_POLL_MS - 1));
    expect(load).toHaveBeenCalledTimes(2);
  });
});
