import { useLayoutEffect, useRef, useState, type KeyboardEvent, type PointerEvent, type ReactNode } from "react";
import type { Axis } from "./scale";

export interface Stop {
  // Where on the horizontal axis it is, from 0 at the left to 1 at the right.
  x: number;
  when: string;
  rows: { name: string; value: string; swatch?: string }[];
}

export interface Box {
  left: number;
  right: number;
  top: number;
  bottom: number;
  x: (share: number) => number;
  y: (value: number) => number;
}

// useWidth is the width an element has on the screen.
// A graph is drawn in real pixels, because one that is scaled to fit has unreadable numbers on a phone.
export function useWidth(before: number) {
  const ref = useRef<HTMLDivElement>(null);
  const [width, setWidth] = useState(before);
  useLayoutEffect(() => {
    const el = ref.current;
    if (!el || typeof ResizeObserver === "undefined") return;
    const seen = new ResizeObserver(([entry]) => {
      const w = Math.floor(entry?.contentRect.width ?? 0);
      // An element that is hidden for a moment has no width, and a graph drawn for none would be gone when it comes back.
      if (w > 0) setWidth(w);
    });
    seen.observe(el);
    return () => seen.disconnect();
  }, []);
  return [ref, width] as const;
}

// Plot is the frame of every graph: both axes with their units, and a reading of exact values by pointer or by keyboard.
export function Plot({
  title,
  summary,
  height,
  yAxis,
  xName,
  xTicks,
  stops,
  marginRight = 16,
  marginTop = 34,
  children,
}: {
  title: string;
  // What a screen reader hears in place of the picture.
  summary: string;
  height: number;
  yAxis: Axis;
  xName: string;
  xTicks: (width: number) => { x: number; text: string }[];
  stops: Stop[];
  marginRight?: number;
  marginTop?: number;
  children: (box: Box, width: number) => ReactNode;
}) {
  const [ref, width] = useWidth(900);
  const [at, setAt] = useState<number>();
  const longest = Math.max(...yAxis.ticks.map((t) => t.text.length));
  const left = 18 + longest * 8.5;
  const right = width - marginRight;
  const bottom = height - 52;
  const box: Box = {
    left,
    right,
    top: marginTop,
    bottom,
    x: (share) => left + share * (right - left),
    y: (value) => bottom - (value / yAxis.top) * (bottom - marginTop),
  };
  const last = stops.length - 1;
  // A refresh can bring fewer stops than the one that was being read.
  const index = at === undefined ? undefined : Math.min(at, last);
  const stop = index === undefined ? undefined : stops[index];
  const heard = stops[index ?? last];

  const onPointer = (e: PointerEvent<HTMLDivElement>) => {
    const area = e.currentTarget.getBoundingClientRect();
    if (area.width === 0 || last < 0) return;
    const share = (e.clientX - area.left) / area.width;
    let near = 0;
    stops.forEach((s, i) => {
      if (Math.abs(s.x - share) < Math.abs((stops[near]?.x ?? 0) - share)) near = i;
    });
    setAt(near);
  };
  const onKeyDown = (e: KeyboardEvent) => {
    const now = index ?? last;
    const to = { ArrowLeft: now - 1, ArrowDown: now - 1, ArrowRight: now + 1, ArrowUp: now + 1, Home: 0, End: last }[e.key];
    if (to === undefined) return;
    e.preventDefault();
    setAt(Math.min(Math.max(to, 0), last));
  };

  return (
    <div className="plot" ref={ref} style={{ height }}>
      <svg width={width} height={height} role="img" aria-label={summary}>
        <text className="axis-name" x={0} y={12}>
          {yAxis.name}
        </text>
        {yAxis.ticks.map((t) => (
          <g key={t.value}>
            <line className={t.value === 0 ? "base" : "grid"} x1={left} x2={right} y1={box.y(t.value)} y2={box.y(t.value)} />
            <text x={left - 10} y={box.y(t.value) + 5} textAnchor="end">
              {t.text}
            </text>
          </g>
        ))}
        {xTicks(right - left).map((t) => (
          <text key={t.x} x={box.x(t.x)} y={bottom + 22} textAnchor="middle">
            {t.text}
          </text>
        ))}
        <text className="axis-name" x={right} y={height - 4} textAnchor="end">
          {xName}
        </text>
        {stop && <line className="cursor" x1={box.x(stop.x)} x2={box.x(stop.x)} y1={marginTop} y2={bottom} />}
        {children(box, width)}
      </svg>
      {last >= 0 && (
        <div
          className="plot-reader"
          style={{ left, top: marginTop, width: Math.max(right - left, 0), height: bottom - marginTop }}
          tabIndex={0}
          role="slider"
          aria-label={`Read ${title}`}
          aria-valuemin={0}
          aria-valuemax={last}
          aria-valuenow={index ?? last}
          aria-valuetext={heard && `${heard.when}: ${heard.rows.map((r) => `${r.name} ${r.value}`).join(", ")}`}
          onPointerMove={onPointer}
          onPointerDown={onPointer}
          onPointerLeave={() => setAt(undefined)}
          onFocus={(e) => {
            // A pointer press also focuses, and it has already chosen its own place.
            if (e.currentTarget.matches(":focus-visible")) setAt((i) => i ?? last);
          }}
          onBlur={() => setAt(undefined)}
          onKeyDown={onKeyDown}
        />
      )}
      {stop && (
        <div className={`plot-tip${stop.x > 0.5 ? " plot-tip-left" : ""}`} style={{ left: box.x(stop.x), top: marginTop }} aria-hidden="true">
          <b>{stop.when}</b>
          {stop.rows.map((r) => (
            <span key={r.name}>
              {r.swatch && <i className={`swatch ${r.swatch}`} />}
              {r.name} <b>{r.value}</b>
            </span>
          ))}
        </div>
      )}
    </div>
  );
}
