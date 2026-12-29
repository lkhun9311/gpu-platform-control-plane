import type { Alarm, AlarmGraph, AlarmList, AuditEvent, GraphSeries, Incident, LogAnswer, LogFilter, LogLine, RequestFilter, RequestList, RequestSummary } from "./types";

// Example answers of the operations pages, for sample mode and for the capture of the pages.
// Nothing here was measured, and a live page never reads this file.
// Every time is counted back from the moment it is asked, because a graph of a fixed day would be empty in every window.

const MINUTE = 60e3;
const ANSWERED = { state: "answered" };

const back = (now: number, minutes: number) => new Date(Math.floor(now / MINUTE) * MINUTE - minutes * MINUTE).toISOString();

const BEGAN = 70;
const FIRED = 30;
const RELEASED = 72;

export function sampleAlarms(now: number): AlarmList {
  const alarm = (over: Partial<Alarm> & Pick<Alarm, "name">): Alarm => ({
    state: "inactive",
    severity: "warning",
    labels: {},
    summary: "",
    description: "",
    expr: "",
    forSeconds: 0,
    graph: true,
    ...over,
  });
  return {
    source: ANSWERED,
    truncated: false,
    alarms: [
      alarm({
        name: "GatewayStreamLossBurnFast",
        state: "firing",
        severity: "critical",
        since: back(now, FIRED),
        labels: { namespace: "gpu-platform-control-plane-system", model: "qwen-long", slo: "stream-completion" },
        summary: "Model qwen-long is losing streams fast enough to spend its monthly budget in days",
        description: "Streams are being cut, ending in an engine error or failing outright. A cut stream has already sent its 200, so no status code shows it.",
        runbook: "https://example.com/runbook#gatewaystreamlossburnfast",
        expr: "gateway:stream_lost:ratio_rate1h > (14.4 * 0.01)\n  and\ngateway:stream_lost:ratio_rate5m > (14.4 * 0.01)",
      }),
      alarm({
        name: "GatewayResponsesCutShort",
        state: "firing",
        since: back(now, 52),
        labels: { model: "qwen-long" },
        summary: "Responses are ending before their upstream finished them",
        description: "The engine or its connection went away after the response had started, so its client got a 200 and half an answer.",
        expr: "sum by (model) (increase(gpuaas_gateway_responses_cut_short_total{cause!=\"client_gone\"}[2m])) > 0",
      }),
      alarm({
        name: "GatewayStreamFirstContentBurnFast",
        state: "pending",
        severity: "critical",
        since: back(now, 3),
        labels: { namespace: "gpu-platform-control-plane-system", model: "chat-8b" },
        summary: "Model chat-8b is late with its first content on a large share of streams",
        description: "Streams get their first content after 1.5 s, or their clients give up after waiting that long.",
        expr: "gateway:stream_late:ratio_rate1h > (14.4 * 0.05)",
        forSeconds: 600,
      }),
      alarm({
        name: "GatewayUsageNotCollected",
        graph: false,
        summary: "The gateway's usage records are not being collected",
        description: "The control API has not read a new record for some time, so the totals are behind.",
        expr: "increase(gpuaas_gateway_usage_collected_total[15m]) == 0",
        forSeconds: 900,
      }),
    ],
  };
}

// The gateway is scraped in its own namespace, so its series carry that one and not the tenant's.
const LABELS = { model: "qwen-long", namespace: "gpu-platform-control-plane-system" };

// How a lost stream was lost, as a share of all that were.
const CAUSES = { cut_after_content: 0.62, cut_before_content: 0.11, engine_error: 0.21, failed: 0.06 };

export function sampleGraph(from: Date, to: Date, now: number): AlarmGraph {
  const step = 5 * MINUTE;
  const began = Date.parse(back(now, BEGAN));
  const lost = (t: number) => (t < began ? 0.0015 + 0.0005 * (Math.round(t / step) % 5) : 0.236 + 0.003 * (Math.round(t / step) % 5));
  // over is the share of the last so many steps, as a longer window sees it.
  const over = (steps: number) => (t: number) => Array.from({ length: steps }, (_, i) => lost(t - i * step)).reduce((a, b) => a + b) / steps;
  const points = (value: (t: number) => number | null): GraphSeries["points"] => {
    const out: GraphSeries["points"] = [];
    for (let t = Math.ceil(from.getTime() / step) * step; t <= to.getTime(); t += step) out.push([new Date(t).toISOString(), value(t)]);
    return out;
  };
  return {
    source: ANSWERED,
    unit: "ratio",
    stepSeconds: step / 1000,
    limit: null,
    condition:
      "It fires when the 1 hour and the 5 minutes share are both above 14.4% and at least 5 streams missed the objective in 1 hour, or when the 6 hours and the 30 minutes share are both above 6% and at least 5 streams missed the objective in 6 hours.",
    truncated: false,
    series: [
      { name: "5 minutes", labels: LABELS, limit: 0.144, points: points(lost) },
      { name: "1 hour", labels: LABELS, limit: 0.144, points: points(over(12)) },
      { name: "30 minutes", labels: LABELS, limit: 0.06, points: points(over(6)) },
      { name: "6 hours", labels: LABELS, limit: 0.06, points: points(over(72)) },
    ],
    parts: {
      source: ANSWERED,
      of: "5 minutes",
      series: Object.entries(CAUSES).map(([cause, part]) => ({ cause, labels: LABELS, points: points((t) => lost(t) * part) })),
    },
  };
}

const CUT = ["446de20d27a7dbf7", "91b07c1e55d04a3c", "c2f4a7d01b6e9f28", "0d9a63be7f1c4452", `sha256:7be1f0c49a2d8836${"0".repeat(48)}`];

export function sampleRequests(filter: Pick<RequestFilter, "outcome" | "from" | "to">, now: number): RequestList {
  const times = (minutes: number, durationMs: number) => {
    const startedAt = back(now, minutes);
    return { startedAt, durationMs, endedAt: new Date(Date.parse(startedAt) + durationMs).toISOString() };
  };
  const requests: RequestSummary[] = CUT.map((requestId, i) => ({
    requestId,
    entryId: `e-${requestId.slice(0, 6)}`,
    tenant: i === 3 ? "team-a" : "load",
    model: i === 3 ? "chat-8b" : "qwen-long",
    hashed: i === 4,
    ...times(8 + i * 9, [3625, 2981, 3307, 41200, 2760][i] ?? 0),
    outcome: "cut",
    cause: i === 3 ? "client_gone" : "upstream_aborted",
    status: 200,
  }));
  const whole: RequestSummary[] = ["5a1d3308c97be624", "e83f0b71d6a2c95f", "2c60d8fa94b7e113"].map((requestId, i) => ({
    requestId,
    entryId: `e-${requestId.slice(0, 6)}`,
    tenant: "team-a",
    model: "chat-8b",
    hashed: false,
    ...times(5 + i * 13, [1840, 912, 4][i] ?? 0),
    outcome: i === 2 ? "refused" : "ended",
    status: i === 2 ? 429 : 200,
  }));
  const all = [...requests, ...whole].filter((r) => filter.outcome === undefined || r.outcome === filter.outcome);
  return {
    source: ANSWERED,
    truncated: false,
    ...sampleEnds(filter.from, filter.to, now),
    requests: all
      .filter((r) => Date.parse(r.endedAt) >= filter.from.getTime() && Date.parse(r.endedAt) <= filter.to.getTime())
      .sort((a, b) => Date.parse(b.endedAt) - Date.parse(a.endedAt)),
  };
}

function sampleEnds(from: Date, to: Date, now: number): Pick<RequestList, "bucketSeconds" | "buckets"> {
  const bucketSeconds = to.getTime() - from.getTime() > 12 * 60 * MINUTE ? 3600 : 300;
  const step = bucketSeconds * 1000;
  const began = Date.parse(back(now, BEGAN));
  const buckets: RequestList["buckets"] = [];
  for (let t = Math.floor(from.getTime() / step) * step, i = 0; t < to.getTime(); t += step, i++)
    buckets.push({ at: new Date(t).toISOString(), cut: t >= began ? 5 + (i % 4) : 0, refused: i % 5 === 0 ? 2 : 0, failed: t >= began && i % 2 === 0 ? 1 : 0, ended: 24 + ((i * 7) % 11) });
  return { bucketSeconds, buckets };
}

export function sampleLogs({ from, to, component, requestId, tenant, q }: LogFilter, now: number): LogAnswer {
  const start = Date.parse(back(now, 8));
  const id = CUT[0];
  const at = (ms: number) => new Date(start + ms).toISOString();
  const lines: LogLine[] = [
    { at: at(5310), component: "engine", message: "the engine's own output says: start", fields: { level: "lifecycle", pod: "qwen-long-0", fact: "start", window: "10s", log_count: "1" } },
    {
      at: at(3626),
      component: "gateway",
      message: "request finished",
      requestId: id,
      tenant: "load",
      fields: { level: "info", status: "200", cut_short: "upstream_aborted", model: "qwen-long", duration_ms: "3625" },
      entryId: "e-446de2",
    },
    { at: at(2837), component: "engine", message: "the engine's own output says: exit", fields: { level: "lifecycle", pod: "qwen-long-0", fact: "exit", window: "10s", log_count: "1" } },
    { at: at(8), component: "gateway", message: "request handed to backend", requestId: id, tenant: "load", fields: { level: "info", model: "qwen-long", backend: "qwen-long-0" }, entryId: "e-446de2" },
    { at: at(7), component: "gateway", message: "request accepted", requestId: id, tenant: "load", fields: { level: "info", model: "qwen-long" }, entryId: "e-446de2" },
  ];
  const span = to.getTime() - from.getTime();
  const width = Math.max(MINUTE, Math.ceil(span / 48 / MINUTE) * MINUTE);
  const began = Date.parse(back(now, BEGAN));
  const buckets = [];
  for (let t = Math.floor(from.getTime() / width) * width, i = 0; t < to.getTime(); t += width, i++) {
    const cutShort = t >= began ? 4 + ((i * 7) % 6) : 0;
    buckets.push({ at: new Date(t).toISOString(), lines: 40 + ((i * 11) % 13) + cutShort, cutShort });
  }
  return {
    source: ANSWERED,
    truncated: false,
    bucketSeconds: width / 1000,
    buckets,
    lines: lines.filter(
      (l) =>
        (!component || l.component === component) &&
        (!requestId || l.requestId === requestId) &&
        (!tenant || l.tenant === tenant) &&
        (!q || l.message.includes(q)) &&
        Date.parse(l.at) >= from.getTime() &&
        Date.parse(l.at) <= to.getTime(),
    ),
  };
}

export function sampleIncident(requestId: string, now: number): Incident {
  const start = Date.parse(back(now, 8));
  const at = (ms: number) => new Date(start + ms).toISOString();
  const entryId = "e-446de2";
  const why = "it has an invoice line of 0.000000 USD, and that invoice is not final";
  return {
    requestId,
    tenant: "load",
    entryId,
    sources: {
      logs: { state: "answered" },
      usage: { state: "answered" },
      trace: { state: "answered" },
      invoice: { state: "answered" },
    },
    ledgerGaps: [],
    ledgerReadTo: back(now, 1),
    leftOut: [],
    timeline: [
      { at: at(0), source: "trace", text: '"gateway.request" took 3625ms error="true" gateway.cut_short="upstream_aborted" http.response.status_code="200"' },
      { at: at(2), source: "trace", text: '"gateway.auth" took 1ms' },
      { at: at(7), source: 'log "gateway"', entryId, text: '"request accepted" model="qwen-long"' },
      { at: at(8), source: 'log "gateway"', entryId, text: '"request handed to backend" model="qwen-long" backend="qwen-long-0"' },
      { at: at(8), source: "trace", text: '"gateway.upstream" took 3618ms error="true"' },
      { at: at(2837), source: 'around "engine"', text: '"the engine\'s own output says: exit" pod="qwen-long-0"' },
      { at: at(3626), source: 'log "gateway"', entryId, text: '"request finished" status="200" cut_short="upstream_aborted" model="qwen-long" duration_ms="3625"' },
      { at: at(3626), source: "usage", entryId, text: '"cut_short", status 200, cut short by "upstream_aborted", 0 tokens in and 0 out ("unknown")' },
      { at: at(247000), source: "invoice", entryId, text: 'line of "0.000000" USD, "OPEN", final=false' },
    ],
    handlings: [
      {
        entryId,
        tenant: "load",
        cause: 'the response had started and was cut short by: "upstream_aborted"',
        verdict: "unknown",
        why,
      },
    ],
    verdict: "unknown",
    why: "1 of the 1 known handlings are not settled",
    truncated: false,
    changes: {
      source: ANSWERED,
      truncated: false,
      from: at(-60 * MINUTE),
      to: at(3626),
      entries: [
        { id: 812, at: back(now, 34), actor: "platform-admin", action: "key.issue", tenantId: "load", targetId: "key-0007", detail: "{}" },
        { id: 811, at: back(now, 61), actor: "platform-admin", action: "release.outcome", tenantId: "load", targetId: "load/qwen-long", detail: '{"kind":"UPDATE","effect":"APPLIED"}' },
      ],
    },
  };
}

export function sampleChanges(now: number): AuditEvent[] {
  const event = (id: number, minutes: number, action: string, tenant: string, target: string, detail = "{}"): AuditEvent => ({
    id,
    at: back(now, minutes),
    action,
    actor: "platform-admin",
    tenant,
    target,
    detail,
  });
  return [
    event(812, 34, "key.issue", "load", "key-0007"),
    event(811, RELEASED, "release.outcome", "load", "load/qwen-long", '{"kind":"UPDATE","effect":"APPLIED"}'),
    event(810, 84, "key.revoke", "team-a", "key-0002"),
    event(809, 190, "release.outcome", "team-a", "team-a/doc-summary", '{"kind":"CREATE","effect":"APPLIED"}'),
    event(808, 1500, "tenant.create", "team-a", "team-a"),
  ];
}
