// Every time on the console is in UTC and says so, because the logs, the alarms and the ledger are in UTC.
// A time in the browser's own zone could not be compared with any of them.
const clock = new Intl.DateTimeFormat("en-GB", { timeZone: "UTC", hour: "2-digit", minute: "2-digit", hourCycle: "h23" });
const seconds = new Intl.DateTimeFormat("en-GB", { timeZone: "UTC", hour: "2-digit", minute: "2-digit", second: "2-digit", hourCycle: "h23" });
const day = new Intl.DateTimeFormat("en-US", { timeZone: "UTC", month: "short", day: "numeric" });
const fullDay = new Intl.DateTimeFormat("en-US", { timeZone: "UTC", weekday: "long", month: "long", day: "numeric", year: "numeric" });

type When = Date | string | number;

function valid(at: When): Date | null {
  const d = new Date(at);
  return Number.isNaN(d.getTime()) ? null : d;
}

const say = (f: (d: Date) => string) => (at: When) => {
  const d = valid(at);
  // A time that cannot be read is missing, and never the start of 1970.
  return d ? f(d) : "—";
};

export const fmtClock = say((d) => clock.format(d));
export const fmtSecond = say((d) => seconds.format(d));
export const fmtMillis = say((d) => `${seconds.format(d)}.${String(d.getUTCMilliseconds()).padStart(3, "0")}`);
export const fmtDay = say((d) => day.format(d));
export const fmtFullDay = say((d) => fullDay.format(d));
export const fmtWhen = say((d) => `${day.format(d)}, ${d.getUTCFullYear()}, ${clock.format(d)} UTC`);
export const fmtShortWhen = say((d) => `${day.format(d)}, ${clock.format(d)}`);

export interface Range {
  from: Date;
  to: Date;
}

export const HOUR = 3600e3;

// fmtRange leaves the day out only when both ends have the same one.
export function fmtRange({ from, to }: Range): string {
  return fmtDay(from) === fmtDay(to)
    ? `${fmtDay(from)}, ${fmtClock(from)} to ${fmtClock(to)} UTC`
    : `${fmtShortWhen(from)} to ${fmtShortWhen(to)} UTC`;
}

export const lastOf = (ms: number): Range => {
  const to = new Date();
  return { from: new Date(to.getTime() - ms), to };
};

// fmtSpan says how long lies between two times, in the largest unit that keeps it readable.
export function fmtSpan(ms: number): string {
  const unit = (n: number, name: string) => `${n} ${name}${n === 1 ? "" : "s"}`;
  const s = Math.round(Math.abs(ms) / 1000);
  if (s < 90) return unit(s, "second");
  const m = Math.round(s / 60);
  if (m < 90) return unit(m, "minute");
  const h = Math.round(m / 60);
  return h < 48 ? unit(h, "hour") : unit(Math.round(h / 24), "day");
}
