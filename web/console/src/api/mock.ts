import type { AuditEvent, DataSource } from "./types";

// The control API records key issue, key revoke and tenant creation in its audit_log and serves them to an admin at GET /api/v1/audit.
// The console does not read it: that endpoint has another row shape and no deploy events, and the console has no control API source yet.
// So the Audit screen shows example rows until GET /api/v1/audit-events of openapi.yaml is served.
export const MOCK_AUDIT_SOURCE: DataSource = {
  kind: "mock",
  via: "The console is not connected to the control API's audit log yet. These example rows stand in until GET /api/v1/audit-events is served.",
};

// Fixed timestamps keep the fixture from looking like it changes, which a live feed would.
const FIXTURE: AuditEvent[] = [
  {
    id: "mock-5",
    at: "2026-12-04T09:12:00Z",
    type: "deployment.updated",
    actor: "example-operator",
    target: "tenant-a/example-model",
    detail: "spec.replicas 1 -> 2",
  },
  { id: "mock-4", at: "2026-12-04T08:40:00Z", type: "key.revoked", actor: "example-operator", target: "tenant-b/key-0002" },
  { id: "mock-3", at: "2026-12-03T17:05:00Z", type: "key.issued", actor: "example-operator", target: "tenant-b/key-0003" },
  {
    id: "mock-2",
    at: "2026-12-03T16:58:00Z",
    type: "deployment.created",
    actor: "example-operator",
    target: "tenant-b/example-model",
  },
  { id: "mock-1", at: "2026-12-03T16:50:00Z", type: "key.issued", actor: "example-operator", target: "tenant-a/key-0001" },
];

export function mockAuditEvents(limit: number): AuditEvent[] {
  return FIXTURE.slice(0, limit);
}
