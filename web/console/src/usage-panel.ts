import type { CacheUse } from "./api/compute-types";
import type { RequestRecord } from "./api/types";
import type { Tone } from "./components/common";

// From this share on a bar warns, which leaves time to act before the limit; a setting and not a measurement.
export const WARN_AT = 0.8;

export type Level = "calm" | "near" | "at" | "over";

export const LEVEL_TONE: Record<Level, Tone> = { calm: "ok", near: "warn", at: "bad", over: "bad" };

// shareOf is null where there is nothing to take a share of.
export const shareOf = (used: number | null, limit: number | null): number | null => (used === null || limit === null || limit <= 0 ? null : used / limit);

// shareOfText is shareOf for decimal text, compared as whole numbers because a double puts 80.16 of 100.20 below 80%.
// Less than a millionth is cut below the limit and added above it, so a share reads as 1 only when the two are equal.
export function shareOfText(used: string | null, limit: string | null): number | null {
  const parts = [used, limit].map((text) => /^(\d+)(?:\.(\d+))?$/.exec(text ?? ""));
  const places = Math.max(...parts.map((m) => m?.[2]?.length ?? 0));
  const [u, l] = parts.map((m) => (m ? BigInt(`${m[1]}${(m[2] ?? "").padEnd(places, "0")}`) : null));
  if (u == null || !l) return null;
  return Number((u * 1000000n + (u > l ? l - 1n : 0n)) / l) / 1000000;
}

export const levelOf =(share: number): Level => (share > 1 ? "over" : share === 1 ? "at" : share >= WARN_AT ? "near" : "calm");

// fmtShare cuts and does not round, because 99.96% shown as 100% would say that the limit is reached.
// The inner rounding takes away the last digits that a division of doubles leaves.
export const fmtShare = (share: number): string => `${Math.floor(Number((share * 1000).toFixed(6))) / 10}%`;

// hitRate is null when no row carries the count, which is not a rate of 0.
export const hitRate = (c: CacheUse): number | null => shareOf(c.cachedTokens, c.inputTokens);

// cacheOf sums the records of a few requests the way the ledger sums a month.
export function cacheOf(records: RequestRecord[]): CacheUse {
  const told = records.flatMap((r) => (r.cachedInputTokens === null || r.inputTokens === null ? [] : [{ input: r.inputTokens, cached: r.cachedInputTokens }]));
  return {
    reportingRows: told.length,
    silentRows: records.length - told.length,
    inputTokens: told.length === 0 ? null : told.reduce((a, r) => a + r.input, 0),
    cachedTokens: told.length === 0 ? null : told.reduce((a, r) => a + r.cached, 0),
  };
}
