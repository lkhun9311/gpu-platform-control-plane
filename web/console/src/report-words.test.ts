import { readFileSync } from "node:fs";
import { resolve } from "node:path";
import { sampleIncident } from "./api/sample-ops";
import { forThePage, withoutFlags } from "./report-words";

const FLAG = /(^|[\s(])--?[a-z][a-z-]+/;

// saidBy lists the texts in a Go file, without its comments.
const saidBy = (file: string): string[] =>
  readFileSync(resolve(process.cwd(), "../../internal/incident", file), "utf8")
    .split("\n")
    .filter((l) => !l.trim().startsWith("//"))
    .flatMap((l) => l.match(/"(?:[^"\\]|\\.)*"/g) ?? []);

describe("the report's words", () => {
  // The texts are read from the command's own source, so one that starts to name another flag fails here.
  it("name no flag of the command, whatever the report says", () => {
    const flagged = ["decide.go", "investigate.go"].flatMap(saidBy).filter((t) => FLAG.test(t));
    expect(flagged).toHaveLength(3);
    for (const t of flagged) expect(withoutFlags(t)).not.toMatch(FLAG);
  });

  it("are changed in every part the report says itself, and not in what it quotes", () => {
    const report = sampleIncident("x", Date.now());
    const flag = "it is one of many; -entry-id asks for one";
    const said = forThePage({
      ...report,
      why: flag,
      leftOut: [flag],
      handlings: (report.handlings ?? []).map((h) => ({ ...h, why: flag })),
      timeline: [{ at: "2026-12-28T10:00:00Z", source: "log", text: '"-entry-id asks for one"' }],
    });
    expect(JSON.stringify({ ...said, timeline: null })).not.toMatch(/-entry-id/);
    expect(said.timeline?.[0]?.text).toBe('"-entry-id asks for one"');
  });
});
