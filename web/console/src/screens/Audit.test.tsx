import { render, screen, within } from "@testing-library/react";
import { describe, expect, it } from "vitest";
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

  it("counts key events in the KPI tiles, names the tenant and does not label live rows", async () => {
    render(<Audit api={fakeApi({ listAuditEvents: () => Promise.resolve({ data: { entries: [EVENT], next: 1 }, source: LIVE }) })} />);
    expect(await screen.findByText("API key revoked")).toBeInTheDocument();
    expect(screen.getByRole("list", { name: "Key figures" })).toHaveTextContent("Keys revoked1");
    expect(screen.getByText("the newest; older ones are not shown")).toBeInTheDocument();
    expect(screen.getByRole("cell", { name: "tenant-b" })).toBeInTheDocument();
    expect(screen.queryByText(/Sample/)).toBeNull();
  });
});
