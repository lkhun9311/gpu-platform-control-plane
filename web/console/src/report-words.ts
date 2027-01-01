import type { Incident } from "./api/types";

// The report is the one platformctl prints, so it tells its reader which flag to add.
// Nobody can add a flag to a page, so those parts name what the page offers for the same thing.
const FLAGS: [string, string][] = [
  ["-entry-id asks for one", "opening one request from a list asks for that one alone"],
  ["ask again with -tenant or -entry-id", "open the one you mean from the requests with this ID"],
];

export const withoutFlags = (text: string): string => FLAGS.reduce((t, [flag, words]) => t.replaceAll(flag, words), text);

// forThePage rewords what the report says itself.
// The timeline is left as it is, because it quotes what was stored.
export const forThePage = (report: Incident): Incident => ({
  ...report,
  why: withoutFlags(report.why),
  leftOut: report.leftOut?.map(withoutFlags) ?? null,
  handlings: report.handlings?.map((h) => ({ ...h, why: withoutFlags(h.why) })) ?? null,
});
