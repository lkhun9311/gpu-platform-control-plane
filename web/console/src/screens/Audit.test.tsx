import { render, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { describe, expect, it, vi } from "vitest";
import { ApiError } from "../api/client";
import { MOCK_AUDIT, MOCK_AUDIT_SOURCE } from "../api/mock";
import type { AuditEvent } from "../api/types";
import { LIVE, fakeApi, never } from "../test-helpers";
import { Audit } from "./Audit";

const EVENT: AuditEvent = {
  id: 1,
  at: "2026-12-04T08:40:00Z",
  action: "key.revoke",
  actor: "operator",
  tenant: "tenant-b",
  target: "key-0002",
  detail: '{"snapshotVersion":7}',
};

describe("Audit screen", () => {
  it("shows a loading state", () => {
    render(<Audit api={fakeApi({ listAuditEvents: () => never() })} />);
    expect(screen.getByRole("status", { name: "Loading audit events" })).toBeInTheDocument();
  });

  it("shows an error", async () => {
    render(<Audit api={fakeApi({ listAuditEvents: () => Promise.reject(new ApiError(500, "boom")) })} />);
    expect(await screen.findByRole("alert")).toHaveTextContent("boom");
  });

  it("shows an empty state", async () => {
    render(<Audit api={fakeApi({ listAuditEvents: () => Promise.resolve({ data: { entries: [], next: null }, source: LIVE }) })} />);
    expect(await screen.findByText("No key or deployment events yet")).toBeInTheDocument();
  });

  it("labels sample data with a badge on the screen and on every row", async () => {
    render(<Audit api={fakeApi({ listAuditEvents: () => Promise.resolve({ data: MOCK_AUDIT, source: MOCK_AUDIT_SOURCE }) })} />);
    const note = await screen.findByRole("note", { name: "data source" });
    expect(note).toHaveTextContent("Sample data");
    expect(note).toHaveTextContent("These are example rows");
    const rows = within(screen.getByRole("table")).getAllByRole("row").slice(1);
    expect(rows).toHaveLength(MOCK_AUDIT.entries.length);
    for (const row of rows) expect(row).toHaveTextContent(/^Sample /);
  });

  it("names the action, the tenant and who did it, counts only what is on the page and does not label live rows", async () => {
    render(<Audit api={fakeApi({ listAuditEvents: () => Promise.resolve({ data: { entries: [EVENT], next: null }, source: LIVE }) })} />);
    expect(await screen.findByText("API key revoked")).toBeInTheDocument();
    expect(screen.getByText("key.revoke")).toBeInTheDocument();
    expect(screen.getByRole("cell", { name: "tenant-b" })).toBeInTheDocument();
    expect(screen.getByRole("cell", { name: "operator" })).toBeInTheDocument();
    expect(screen.getByText("1 event, back to Dec 4, 2026, 08:40 UTC")).toBeInTheDocument();
    expect(screen.queryByText(/Sample/)).toBeNull();
  });

  it("asks for older events below the last one shown, and goes back the same way", async () => {
    const load = vi.fn((before?: number) =>
      Promise.resolve({
        data: { entries: [{ ...EVENT, target: before ? "an older key" : "the newest key" }], next: before ? null : 9 },
        source: LIVE,
      }),
    );
    render(<Audit api={fakeApi({ listAuditEvents: load })} />);
    await screen.findByText("the newest key");
    expect(screen.getByRole("button", { name: "Newer" })).toBeDisabled();
    await userEvent.click(screen.getByRole("button", { name: "Older" }));
    expect(await screen.findByText("an older key")).toBeInTheDocument();
    expect(load).toHaveBeenLastCalledWith(9, expect.anything());
    expect(screen.getByRole("button", { name: "Older" })).toBeDisabled();
    await userEvent.click(screen.getByRole("button", { name: "Newer" }));
    expect(await screen.findByText("the newest key")).toBeInTheDocument();
  });
});
