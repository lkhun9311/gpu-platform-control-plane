import { describe, expect, it } from "vitest";
import { curveOf, runs, stackOf, thick } from "./curve";

type Points = { t: number; v: number | null }[];
// Readings are not evenly apart here, because a gap or a new range can make them so.
const TIMES = [0, 60, 120, 180, 300, 360, 420];
const of = (...values: (number | null)[]): Points => values.map((v, i) => ({ t: TIMES[i] ?? 0, v }));
const known = (points: Points) => runs(points)[0] ?? [];

describe("curveOf", () => {
  const SHAPES = [of(0, 0, 25, 25), of(25, 25, 0, 0), of(3, 9, 1, 14, 2, 2, 30), of(0, 0.001, 1000, 1000.5, 0), of(5, 6)];

  it("goes through every measured point", () => {
    for (const points of SHAPES) {
      const at = curveOf(known(points));
      for (const p of known(points)) expect(at(p.t)).toBeCloseTo(p.v, 9);
    }
  });

  it("stays between the two readings beside it, and so never under zero", () => {
    for (const points of SHAPES) {
      const run = known(points);
      const at = curveOf(run);
      for (let k = 1; k < run.length; k++) {
        const [a, b] = [run[k - 1], run[k]];
        if (!a || !b) continue;
        let last = a.v;
        for (let n = 1; n <= 100; n++) {
          const v = at(a.t + ((b.t - a.t) * n) / 100);
          // One direction from one reading to the next, without a wave between them.
          expect((v - last) * Math.sign(b.v - a.v)).toBeGreaterThanOrEqual(-1e-9);
          // It reaches the next reading at its own time and not before, which is what a curve cut off at its peak would do.
          if (n < 100 && b.v !== a.v) expect(v).not.toBe(b.v);
          last = v;
        }
      }
    }
  });

  it("is a curve and not the straight line between two readings", () => {
    expect(curveOf(known(of(0, 0, 25, 25)))(75)).toBeLessThan(25 / 4);
  });

  it("is straight between two readings alone", () => {
    expect(curveOf(known(of(5, 6)))(15)).toBeCloseTo(5.25);
  });
});

describe("stackOf", () => {
  const PARTS = [of(20, 0, 25, 25, 1, 0, 9), of(0, 30, 0, 0, 40, 3, 0), of(1, 1, 0, 12, 0, 0, 0)];

  it("never gives a part a negative thickness, and lays each on the one under it", () => {
    const stack = stackOf(PARTS, 40);
    stack.forEach((edges, i) => {
      expect(edges).toHaveLength(1);
      edges[0]?.forEach((e, k) => {
        expect(e.top).toBeGreaterThanOrEqual(e.floor);
        if (i > 0) expect(e.floor).toBeCloseTo(stack[i - 1]?.[0]?.[k]?.top ?? NaN, 9);
      });
    });
  });

  it("reaches the sum of the readings at each reading", () => {
    const top = stackOf(PARTS, 40)[2]?.[0] ?? [];
    TIMES.forEach((t, i) => expect(top.find((e) => e.t === t)?.top).toBeCloseTo(PARTS.reduce((sum, p) => sum + (p[i]?.v ?? 0), 0), 9));
  });

  it("ends the curve at a missing reading and starts a new one after it", () => {
    const [edges] = stackOf([of(1, 2, null, 4, 5)], 4);
    expect(edges?.map((e) => [e[0]?.t, e.at(-1)?.t])).toEqual([[0, 60], [180, 300]]);
  });

  it("ends a part where the floor under it is not known", () => {
    const [, upper] = stackOf([of(1, 1, null, 1, 1), of(2, 2, 2, 2, 2)], 4);
    expect(upper?.map((e) => [e[0]?.t, e.at(-1)?.t])).toEqual([[0, 60], [120, 120], [180, 300]]);
  });

  it("draws no line where a part counted nothing", () => {
    const [edges] = stackOf([of(0, 0, 0, 5, 0, 0, 0)], 4);
    expect(thick(edges?.[0] ?? []).map((e) => [e[0]?.t, e.at(-1)?.t])).toEqual([[120, 300]]);
  });
});
