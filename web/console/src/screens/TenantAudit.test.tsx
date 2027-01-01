import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { describe, expect, it, vi } from "vitest";
import { ApiError } from "../api/client";
import type { Page, Sourced, TenantAuditEntry } from "../api/types";
import { LIVE, fakeApi, never } from "../test-helpers";
import { TenantAudit } from "./TenantAudit";

const entry = (position: number, over: Partial<TenantAuditEntry> = {}): TenantAuditEntry => ({
  position,
  at: "2026-12-28T12:00:00Z",
  action: "key.revoke",
  actorKind: "YOU",
  actor: "100000000000000000001",
  target: `key-${position}`,
  detail: null,
  ...over,
});

type Load = (before: number | undefined) => Promise<Sourced<Page<TenantAuditEntry>>>;
const page = (entries: TenantAuditEntry[], next: number | null = null) => Promise.resolve({ data: { entries, next }, source: LIVE });
const show = (load: Load) => render(<TenantAudit api={fakeApi({ listTenantAudit: load })} />);

describe("A tenant's audit log", () => {
  it("shows a loading, an empty, a refused and a failed state", async () => {
    const states: [Load, string][] = [
      [() => never(), "Loading the audit log"],
      [() => page([]), "Nothing has been changed yet"],
      [() => Promise.reject(new ApiError(403, "x")), "The source refused the request"],
      [() => Promise.reject(new ApiError(500, "x")), "The source failed with 500"],
    ];
    for (const [load, words] of states) {
      const { unmount } = show(load);
      expect(await screen.findByText(words)).toBeInTheDocument();
      expect(screen.queryByRole("group", { name: "Pages" })).toBeNull();
      unmount();
    }
  });

  it("tells each change as a sentence, by day", async () => {
    show(() =>
      page([
        entry(7, { action: "release.outcome", target: "chat", detail: "Release v12: applied." }),
        entry(6, { action: "release.outcome", target: null, actorKind: "MEMBER", actor: "service account deployer", detail: "Release: refused, and nothing was changed." }),
        entry(5, { action: "key.issue", actorKind: "MEMBER", actor: "200" }),
        entry(4, { action: "usage.settle", actorKind: "ADMINISTRATOR", actor: null, target: null, at: "2026-12-27T12:00:00Z" }),
        entry(3, { action: "tenant.create", actorKind: "ADMINISTRATOR", actor: null, target: null, at: "2026-12-27T12:00:00Z" }),
        entry(2, { action: "quota.raise", at: "2026-12-27T12:00:00Z" }),
      ]),
    );
    const said = (await screen.findAllByRole("listitem")).map((li) => li.querySelector("div")?.textContent);
    expect(said).toEqual([
      "You asked for a release of chatRelease v12: applied.",
      "Service account deployer asked for a releaseRelease: refused, and nothing was changed.",
      "Member 200 issued the API key key-5",
      "An administrator settled a gap in your usage record",
      "An administrator created this tenant",
      "You made a change this page has no words for, quota.raise",
    ]);
    const days = screen.getAllByRole("heading", { level: 2 });
    expect(days).toHaveLength(2);
    expect(within(days[0]?.closest("section") as HTMLElement).getAllByRole("listitem")).toHaveLength(3);
    expect(days[0]).not.toHaveTextContent(/today/i);
  });

  it("goes to older entries and back by keyboard, from a place that new entries do not move", async () => {
    let log = [5, 4, 3, 2, 1];
    const load = vi.fn((before?: number) => {
      const below = log.filter((p) => p < (before ?? Infinity));
      const shown = below.slice(0, 2);
      return page(shown.map((p) => entry(p)), below.length > 2 ? (shown[1] ?? null) : null);
    });
    show(load);
    expect(await screen.findByText("Entries 4 to 5")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Newer" })).toBeDisabled();
    log = [7, 6, ...log];
    screen.getByRole("button", { name: "Older" }).focus();
    await userEvent.keyboard("{Enter}");
    expect(await screen.findByText("Entries 2 to 3")).toBeInTheDocument();
    expect(screen.getByRole("region", { name: "Changes, newest first" })).toHaveFocus();
    await userEvent.click(screen.getByRole("button", { name: "Refresh" }));
    await waitFor(() => expect(load).toHaveBeenCalledTimes(3));
    expect(load).toHaveBeenLastCalledWith(4, expect.anything());
    expect(await screen.findByText("Entries 2 to 3")).toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: "Older" }));
    expect(await screen.findByText("Entry 1")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Older" })).toBeDisabled();
    await userEvent.click(screen.getByRole("button", { name: "Newer" }));
    await userEvent.click(screen.getByRole("button", { name: "Newer" }));
    expect(await screen.findByText("Entries 6 to 7")).toBeInTheDocument();
  });

  it("keeps the way back when an older page fails, and shows no other page's rows under it", async () => {
    show((before) => (before === undefined ? page([entry(5)], 5) : Promise.reject(new ApiError(500, "x"))));
    await userEvent.click(await screen.findByRole("button", { name: "Older" }));
    expect(await screen.findByText("This page did not load")).toBeInTheDocument();
    expect(screen.queryByText("key-5")).toBeNull();
    await userEvent.click(screen.getByRole("button", { name: "Newer" }));
    expect(await screen.findByText("key-5")).toBeInTheDocument();
  });

  it("marks a page stale when it cannot be loaded again", async () => {
    const load = vi.fn<Load>(() => page([entry(5)]));
    show(load);
    await screen.findByText("key-5");
    load.mockImplementation(() => Promise.reject(new ApiError(502, "x")));
    await userEvent.click(screen.getByRole("button", { name: "Refresh" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("Stale");
    expect(screen.getByText("key-5")).toBeInTheDocument();
  });
});
