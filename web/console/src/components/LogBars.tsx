import type { LogAnswer } from "../api/types";
import type { Range } from "../time";
import { StackBars, everyBucket } from "./StackBars";

// LogBars shows how many lines were written over time, with the lines of requests that were cut short at the bottom, where they can be compared.
export function LogBars({ buckets: held, bucketSeconds, range }: Pick<LogAnswer, "buckets" | "bucketSeconds"> & { range: Range }) {
  const buckets = everyBucket(held, bucketSeconds, range, { lines: 0, cutShort: 0 });
  return (
    <StackBars
      title="Log lines over time"
      unit="Lines"
      parts={[
        { name: "Say that a request was cut short", colour: "part-1", counts: buckets.map((b) => b.cutShort) },
        // A source that counts the two apart would give more cut lines than lines, and a bar cannot be shorter than nothing.
        { name: "Other lines", colour: "whole", counts: buckets.map((b) => Math.max(b.lines - b.cutShort, 0)) },
      ]}
      times={buckets.map((b) => b.at)}
      bucketSeconds={bucketSeconds}
      range={range}
    />
  );
}
