import type { RequestList } from "../api/types";
import type { Range } from "../time";
import { StackBars, everyBucket } from "./StackBars";

// RequestBars shows how the requests of each span of time ended, with the bad ends at the bottom, where they can be compared.
export function RequestBars({ buckets: held, bucketSeconds, range }: Pick<RequestList, "buckets" | "bucketSeconds"> & { range: Range }) {
  const buckets = everyBucket(held, bucketSeconds, range, { cut: 0, refused: 0, failed: 0, ended: 0 });
  return (
    <StackBars
      title="Requests over time"
      unit="Requests"
      parts={[
        { name: "Cut short", colour: "part-1", counts: buckets.map((b) => b.cut) },
        { name: "Failed", colour: "part-4", counts: buckets.map((b) => b.failed) },
        { name: "Refused", colour: "part-5", counts: buckets.map((b) => b.refused) },
        { name: "Ended", colour: "whole", counts: buckets.map((b) => b.ended) },
      ]}
      times={buckets.map((b) => b.at)}
      bucketSeconds={bucketSeconds}
      range={range}
    />
  );
}
