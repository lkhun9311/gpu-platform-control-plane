import { render, screen, within } from "@testing-library/react";
import { describe, expect, it } from "vitest";
import { ApiError } from "../api/client";
import { MOCK_AUDIT_SOURCE, mockAuditEvents } from "../api/mock";
import type { AuditEvent } from "../api/types";
import { LIVE, fakeApi, never } from "../test-helpers";
import { Audit } from "./Audit";

const EVENT: AuditEvent = {
  id: "1",
  at: "2026-12-04T08:40:00Z",
  type: "key.revoked",
  actor: "operator",
  target: "tenant-b/key-0002",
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
    render(<Audit api={fakeApi({ listAuditEvents: () => Promise.resolve({ data: [], source: LIVE }) })} />);
    expect(await screen.findByText("No key or deployment events yet")).toBeInTheDocument();
  });

  it("labels sample data with a badge on the screen and on every row", async () => {
    const data = mockAuditEvents(100);
    render(<Audit api={fakeApi({ listAuditEvents: () => Promise.resolve({ data, source: MOCK_AUDIT_SOURCE }) })} />);
    const note = await screen.findByRole("note", { name: "data source" });
    expect(note).toHaveTextContent("Sample data");
    expect(note).toHaveTextContent("not connected to the control API's audit log yet");
    const rows = within(screen.getByRole("table")).getAllByRole("row").slice(1);
    expect(rows).toHaveLength(data.length);
    for (const row of rows) expect(row).toHaveTextContent(/^Sample /);
  });

  it("counts key events in the KPI tiles and does not label live rows", async () => {
    render(<Audit api={fakeApi({ listAuditEvents: () => Promise.resolve({ data: [EVENT], source: LIVE }) })} />);
    expect(await screen.findByText("API key revoked")).toBeInTheDocument();
    expect(screen.getByRole("list", { name: "Key figures" })).toHaveTextContent("Keys revoked1");
    expect(screen.queryByText(/Sample/)).toBeNull();
  });
});
