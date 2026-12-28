import { fireEvent, render, screen, within } from "@testing-library/react";
import { describe, expect, it } from "vitest";
import type { GraphSeries } from "../api/types";
import { subjectsOf } from "./AlarmFigure";
import { LineGraph, SeriesTable, limitsOf, runs, spread } from "./LineGraph";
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

  it("holds the same numbers in the table, newest first", () => {
    render(<SeriesTable title="Lost streams" series={SERIES} unit="ratio" limit={0.144} />);
    const rows = screen.getAllByRole("row").slice(1);
    expect(rows[0]).toHaveTextContent("Dec 28, 2026, 08:00 UTC23.6%missing14.4%");
    expect(rows).toHaveLength(4);
  });
});
