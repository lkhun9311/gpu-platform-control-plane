import { useEffect, useState } from "react";
import type { Range } from "./time";

// Route is what the address after # says: a page, what it is about, and its settings.
export interface Route {
  page: string;
  // The one thing a detail page shows.
  item: string | undefined;
  query: URLSearchParams;
}

// Addresses that were given out before these pages were renamed.
const RENAMED: Record<string, string> = { playground: "chat", latency: "metrics" };

function decode(part: string): string {
  try {
    return decodeURIComponent(part);
  } catch {
    // An address someone cut short is taken as it stands, and the page then says that it knows no such thing.
    return part;
  }
}

export function parseRoute(hash: string): Route {
  const [path = "", query = ""] = hash.replace(/^#\/?/, "").split("?", 2);
  const [page = "", ...rest] = path.split("/");
  const item = rest.join("/");
  return { page: RENAMED[page] ?? page, item: item === "" ? undefined : decode(item), query: new URLSearchParams(query) };
}

export function useRoute(): Route {
  const [hash, setHash] = useState(() => window.location.hash);
  useEffect(() => {
    const onHash = () => setHash(window.location.hash);
    window.addEventListener("hashchange", onHash);
    return () => window.removeEventListener("hashchange", onHash);
  }, []);
  return parseRoute(hash);
}

type Settings = Record<string, string | Date | null | undefined>;

// link writes an address, leaving out settings that have no value.
export function link(page: string, item?: string | null, settings: Settings = {}): string {
  const query = new URLSearchParams();
  for (const [k, v] of Object.entries(settings)) {
    if (v instanceof Date) query.set(k, v.toISOString());
    else if (v) query.set(k, v);
  }
  const q = query.toString();
  return `#/${page}${item ? `/${encodeURIComponent(item)}` : ""}${q ? `?${q}` : ""}`;
}

// rangeOf reads the time range a link carried, and undefined when it carried none that makes sense.
export function rangeOf(query: URLSearchParams): Range | undefined {
  const from = new Date(query.get("from") ?? "");
  const to = new Date(query.get("to") ?? "");
  return from.getTime() < to.getTime() ? { from, to } : undefined;
}
