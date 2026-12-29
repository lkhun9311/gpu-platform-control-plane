import { describe, expect, it } from "vitest";
import { endOf, scaleOf, stepOf } from "./incident";

const at = "2026-12-28T06:00:00.000Z";

describe("incident", () => {
  it("reads how long a span took and whether it failed", () => {
    expect(stepOf({ at, source: "trace", text: '"gateway.upstream" took 3618ms error="true"' })).toMatchObject({ kind: "Trace", name: "gateway.upstream", ms: 3618, bad: true });
    expect(stepOf({ at, source: "trace", text: '"gateway.auth" took 1ms' })).toMatchObject({ ms: 1, bad: false });
  });

  it("does not take a duration from the words of a log line", () => {
    expect(stepOf({ at, source: 'log "gateway"', text: '"x" took 5ms' })).toMatchObject({ kind: "Log", ms: null });
  });

  it("does not call a usage row bad when nothing cut it short", () => {
    expect(stepOf({ at, source: "usage", text: '"completed", status 200, cut short by "", 5 tokens in and 9 out ("counted")' }).bad).toBe(false);
    expect(stepOf({ at, source: "usage", text: '"cut_short", status 200, cut short by "upstream_aborted", 0 tokens in and 0 out ("unknown")' }).bad).toBe(true);
  });

  it("measures the request itself and not what lies near it", () => {
    const steps = [
      { at: "2026-12-28T05:58:00Z", source: 'around "engine"', text: '"started"' },
      { at, source: "trace", text: '"gateway.request" took 2000ms' },
      { at: "2026-12-28T07:00:00Z", source: "invoice", text: "line" },
    ].map(stepOf);
    expect(scaleOf(steps)).toEqual({ from: Date.parse(at), ms: 2000 });
    expect(scaleOf([])).toBeUndefined();
  });

  it("puts a known reason in words, and gives an unknown one as it was written", () => {
    expect(endOf('the response had started and was cut short by: "upstream_aborted"')).toMatchObject({ cut: true, words: "The model server stopped after the answer had started." });
    expect(endOf('the response had started and was cut short by: "new_reason"')).toMatchObject({ cut: true, detail: 'The response had started and was cut short by: "new_reason".' });
    expect(endOf("not known")).toEqual({ cut: false, fault: false, words: "Not known.", detail: null });
    expect(endOf(`the response had started and was cut short by: "client_gone"`)).toMatchObject({ cut: true, fault: false });
  });
});
