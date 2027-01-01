import type { Route } from "./route";
import { rangeOf } from "./route";
import { HOUR, lastOf, type Range } from "./time";

export const WINDOWS = [
  { id: "2h", text: "2 hours", ms: 2 * HOUR },
  { id: "6h", text: "6 hours", ms: 6 * HOUR },
  { id: "3d", text: "3 days", ms: 72 * HOUR },
] as const;

export type WindowId = (typeof WINDOWS)[number]["id"];

export interface Window {
  // Undefined when a link carried a range of its own.
  id: WindowId | undefined;
  key: string;
  // The range as of now, for a window that moves with the clock.
  read: () => Range;
}

// windowOf reads the time window from the address, so a reload, the back button and a link all show the same one.
export function windowOf(query: URLSearchParams): Window {
  const fixed = rangeOf(query);
  if (fixed) return { id: undefined, key: `${fixed.from.toISOString()}/${fixed.to.toISOString()}`, read: () => fixed };
  const chosen = WINDOWS.find((w) => w.id === query.get("range")) ?? WINDOWS[0];
  return { id: chosen.id, key: chosen.id, read: () => lastOf(chosen.ms) };
}

// chooseWindow changes the window in the address and keeps every other setting there.
export function chooseWindow(route: Route, id: WindowId): void {
  const query = new URLSearchParams(route.query);
  query.delete("from");
  query.delete("to");
  query.set("range", id);
  window.location.hash = `#/${route.page}${route.item ? `/${encodeURIComponent(route.item)}` : ""}?${query.toString()}`;
}
