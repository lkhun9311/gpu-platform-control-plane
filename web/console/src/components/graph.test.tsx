import { fireEvent, render, screen, within } from "@testing-library/react";
import { describe, expect, it } from "vitest";
import type { AlarmGraph, GraphPart, GraphSeries } from "../api/types";
import { everyBucket } from "./StackBars";
import { partsOf, subjectsOf } from "./AlarmFigure";
import { LineGraph, SeriesTable, layersOf, limitsOf, spread } from "./LineGraph";
import { runs } from "./curve";
import { axisOf, fmtValue, niceTicks, timeTicks } from "./scale";

const at = (m: number) => new Date(Date.UTC(2026, 11, 28, 6, m)).toISOString();
const RANGE = { from: new Date(at(0)), to: new Date(at(120)) };
const SERIES: GraphSeries[] = [
  { name: "5 minutes", labels: {}, limit: null, points: [[at(0), 0.002], [at(30), null], [at(60), 0.24], [at(120), 0.236]] },
  { name: "1 hour", labels: {}, limit: null, points: [[at(0), 0.002], [at(60), 0.11], [at(120), null]] },
];

describe("scale", () => {
  it("puts round numbers with their unit on the axis, up to at least the largest value", () => {
    expect(axisOf("ratio", 0.24).ticks.map((t) => t.text)).toEqual(["0%", "5%", "10%", "15%", "20%", "25%"]);
    expect(axisOf("seconds", 0.3)).toMatchObject({ name: "Milliseconds" });
    expect(axisOf("seconds", 0.3).ticks.at(-1)?.text).toMatch(/ms$/);
    expect(axisOf("seconds", 3)).toMatchObject({ name: "Seconds" });
    expect(axisOf("ratio", 0.24).top).toBeGreaterThanOrEqual(0.24);
  });

  it("counts in whole numbers and never prints a rounding error", () => {
    expect(niceTicks(2, 5, true)).toEqual([0, 1, 2]);
    expect(niceTicks(0.3, 3)).toEqual([0, 0.1, 0.2, 0.3]);
  });

  it("says missing for a value nobody has, and 0 only for a measured zero", () => {
    for (const v of [null, undefined, NaN, Infinity]) expect(fmtValue(v, "ratio")).toBe("missing");
    expect(fmtValue(0, "ratio")).toBe("0%");
    expect(fmtValue(0.144, "ratio")).toBe("14.4%");
  });

  it("puts the time ticks on round UTC times", () => {
    expect(timeTicks({ from: new Date(at(7)), to: new Date(at(127)) }, 5).map((t) => t.text)).toEqual(["06:30", "07:00", "07:30", "08:00"]);
  });
});

describe("everyBucket", () => {
  it("draws a time without a line as zero, and changes no bucket the server sent", () => {
    const at = (m: number) => new Date(Date.parse("2026-12-28T10:00:00.000Z") + m * 60e3).toISOString();
    const held = [
      { at: at(5), lines: 7, cutShort: 1 },
      { at: at(20), lines: 2, cutShort: 0 },
    ];
    const all = everyBucket(held, 300, { from: new Date(at(1)), to: new Date(at(22)) }, { lines: 0, cutShort: 0 });
    expect(all.map((b) => [b.at, b.lines, b.cutShort])).toEqual([[at(0), 0, 0], [at(5), 7, 1], [at(10), 0, 0], [at(15), 0, 0], [at(20), 2, 0]]);
  });
});

describe("LineGraph", () => {
  it("breaks a line at a missing value, and drops no label on another", () => {
    expect(runs([{ t: 1, v: 1 }, { t: 2, v: null }, { t: 3, v: 0 }])).toEqual([[{ t: 1, v: 1 }], [{ t: 3, v: 0 }]]);
    const ys = spread([100, 101, 102], 20, 110);
    expect(ys).toEqual([70, 90, 110]);
  });

  it("names both axes and labels the latest value and the limit with their numbers", () => {
    render(<LineGraph title="Lost streams" series={SERIES} unit="ratio" limit={0.144} range={RANGE} />);
    const figure = screen.getByRole("figure");
    expect(figure).toHaveTextContent("Percent");
    expect(figure).toHaveTextContent("Time in UTC");
    expect(figure).toHaveTextContent("Limit 14.4%");
    expect(within(figure).getAllByText("23.6%")).toHaveLength(2);
    // The one-hour line ends in a missing value, so its latest is the last one that was measured.
    expect(within(figure).getAllByText("11%").length).toBeGreaterThan(0);
  });

  it("gives the exact time and value under the keyboard, and missing where there is none", () => {
    render(<LineGraph title="Lost streams" series={SERIES} unit="ratio" limit={0.144} range={RANGE} />);
    const reader = screen.getByRole("slider", { name: /Lost streams/ });
    fireEvent.focus(reader);
    fireEvent.keyDown(reader, { key: "Home" });
    fireEvent.keyDown(reader, { key: "ArrowRight" });
    expect(reader).toHaveAttribute("aria-valuetext", expect.stringContaining("06:30:00 UTC"));
    expect(reader).toHaveAttribute("aria-valuetext", expect.stringContaining("5 minutes missing"));
    fireEvent.keyDown(reader, { key: "End" });
    expect(reader).toHaveAttribute("aria-valuetext", expect.stringContaining("5 minutes 23.6%"));
  });

  it("gives each limit its own line and says which windows it is for", () => {
    const two = SERIES.map((s, i) => ({ ...s, limit: i === 0 ? 0.144 : 0.06 }));
    expect(limitsOf(two, null)).toEqual([
      { value: 0.144, name: "Limit of 5 minutes" },
      { value: 0.06, name: "Limit of 1 hour" },
    ]);
    render(<LineGraph title="Lost streams" series={two} unit="ratio" limit={null} range={RANGE} />);
    expect(screen.getByText("Limit 14.4%")).toBeInTheDocument();
    expect(screen.getByText("Limit 6%")).toBeInTheDocument();
  });

  it("keeps the lines of one model together and out of another's", () => {
    const of = (name: string, model: string): GraphSeries => ({ name: `${name}, model ${model}, namespace load`, labels: { namespace: "load", model }, limit: 0.1, points: [[at(0), 1]] });
    const subjects = subjectsOf([of("5 minutes", "a"), of("5 minutes", "b"), of("1 hour", "a")]);
    expect(subjects.map((s) => [s.name, s.series.map((x) => x.name)])).toEqual([
      ["model a, namespace load", ["5 minutes", "1 hour"]],
      ["model b, namespace load", ["5 minutes"]],
    ]);
  });

  it("draws one curve for each run of readings, through each of them", () => {
    const minutes = [0, 20, 40, 60, 80, 100];
    const series: GraphSeries[] = [{ name: "5 minutes", labels: {}, limit: null, points: minutes.map((m) => [at(m), m === 40 ? null : m / 1000]) }];
    const { container } = render(<LineGraph title="Lost streams" series={series} unit="ratio" limit={null} range={RANGE} />);
    const curves = [...container.querySelectorAll("path.line")].map((c) => c.getAttribute("d") ?? "");
    expect(curves).toHaveLength(2);
    // Many short pieces make a curve, and one piece between two readings would be a straight line.
    expect(curves[1]?.split("L").length).toBeGreaterThan(50);
  });

  it("holds the same numbers in the table, newest first", () => {
    render(<SeriesTable title="Lost streams" series={SERIES} unit="ratio" limit={0.144} />);
    const rows = screen.getAllByRole("row").slice(1);
    expect(rows[0]).toHaveTextContent("Dec 28, 2026, 08:00 UTC23.6%missing");
    expect(screen.getByText("Limit: 14.4%.")).toBeInTheDocument();
    expect(rows).toHaveLength(4);
  });

  const cause = (name: string, points: GraphPart["points"]): GraphPart => ({ cause: name, labels: {}, points });
  // Written in another order than the stack has.
  const PARTS = [cause("engine_error", [[at(0), null], [at(60), 0.04], [at(120), 0.036]]), cause("cut_after_content", [[at(0), null], [at(60), 0.2], [at(120), 0.2]])];

  it("puts the causes in one order, each with its own colour", () => {
    const layers = layersOf(PARTS);
    expect(layers.map((l) => [l.name, l.colour])).toEqual([["Cut after the first text", "part-1"], ["Engine error", "part-3"]]);
  });

  it("names the causes and draws the other windows nowhere but in the reading and the table", () => {
    const six: GraphSeries = { name: "6 hours", labels: {}, limit: 0.06, points: [[at(120), 0.031]] };
    render(<LineGraph title="Lost streams" series={[...SERIES.map((s) => ({ ...s, limit: 0.144 })), six]} parts={PARTS} unit="ratio" limit={null} range={RANGE} />);
    const legend = screen.getByRole("list", { name: "Legend" });
    expect(legend).toHaveTextContent("Cut after the first text 20%");
    expect(legend).toHaveTextContent("Engine error 3.6%");
    expect(legend).not.toHaveTextContent("6 hours 3.1%");
    expect(screen.getByRole("slider")).toHaveAttribute("aria-valuetext", expect.stringContaining("6 hours 3.1%"));
    // Before the causes were known there is a total, and it is said to be one without causes.
    expect(screen.getByText(/causes are not known/)).toBeInTheDocument();
    expect(screen.getByRole("slider")).toHaveAttribute("aria-valuetext", expect.stringContaining("5 minutes, all causes 23.6%"));
  });

  it("draws the total alone and says so when no cause is known, and says nothing when there are none to know", () => {
    const { rerender } = render(<LineGraph title="Lost streams" series={SERIES} parts={[]} partsMissing="Prometheus did not answer" unit="ratio" limit={null} range={RANGE} />);
    expect(screen.getByText(/The causes are not known, so only their total is drawn: Prometheus did not answer/)).toBeInTheDocument();
    rerender(<LineGraph title="Lost streams" series={SERIES} unit="ratio" limit={null} range={RANGE} />);
    expect(screen.queryByText(/causes/)).toBeNull();
  });

  it("gives a line only its own causes", () => {
    const labels = { model: "a" };
    const graph = { parts: { source: { state: "answered", detail: "" }, of: "5 minutes", series: [{ ...cause("failed", [[at(0), 0]]), labels }, { ...cause("failed", [[at(0), 0.1]]), labels: { model: "b" } }] } } as unknown as AlarmGraph;
    const subject = { name: "model a", labels, series: SERIES };
    expect(partsOf(graph, subject)).toHaveLength(1);
    expect(partsOf(graph, { ...subject, series: SERIES.slice(1) })).toBeUndefined();
  });
});
