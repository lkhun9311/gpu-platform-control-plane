import type { AuditEvent, DataSource, Page } from "./types";

// The audit log is the control API's, which answers only somebody who is signed in.
// So the dev server on an operator's machine shows these example rows, and a signed-in page never does.
export const MOCK_AUDIT_SOURCE: DataSource = {
  kind: "mock",
  via: "Local mode reads no audit log, because the control API answers only somebody who is signed in. These are example rows.",
};

// Fixed timestamps keep the fixture from looking like it changes, which a live feed would.
export const MOCK_AUDIT: Page<AuditEvent> = {
  entries: [
    {
      id: 5,
      at: "2026-12-04T09:12:00Z",
      action: "release.outcome",
      actor: "example-operator",
      tenant: "tenant-a",
      target: "tenant-a/example-model",
      detail: '{"kind":"CREATE","effect":"APPLIED","to":{"releaseId":"v2"}}',
    },
    { id: 4, at: "2026-12-04T08:40:00Z", action: "key.revoke", actor: "example-operator", tenant: "tenant-b", target: "key-0002", detail: "{}" },
    {
      id: 3,
      at: "2026-12-03T17:05:00Z",
      action: "key.issue",
      actor: "example-operator",
      tenant: "tenant-b",
      target: "key-0003",
      detail: '{"scopes":["inference"]}',
    },
    {
      id: 2,
      at: "2026-12-03T16:58:00Z",
      action: "key.issue",
      actor: "example-operator",
      tenant: "tenant-a",
      target: "key-0001",
      detail: '{"scopes":["inference"]}',
    },
    { id: 1, at: "2026-12-03T16:50:00Z", action: "tenant.create", actor: "example-operator", tenant: "tenant-a", target: "tenant-a", detail: "{}" },
  ],
  next: null,
};
