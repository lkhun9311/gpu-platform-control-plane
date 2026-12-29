import type { ConsoleApi } from "../api/client";
import { fmtCompact, type Kpi } from "../components/common";
import { problemOf } from "../problem";
import { link } from "../route";
import { HOUR, lastOf } from "../time";
import { usePoll } from "../usePoll";

export const HOME_POLL_MS = 60000;

const usd = new Intl.NumberFormat("en-US", { style: "currency", currency: "USD", maximumFractionDigits: 2 });

type Polled = { data: unknown; error: Error | undefined; loading: boolean };

// tile shows a dash and the reason while its source has not answered, because a zero there would be read as a measurement.
export function tile(poll: Polled, label: string, href: string, value: () => Omit<Kpi, "label">): Kpi {
  const name = <a href={href}>{label}</a>;
  if (poll.error) return { label: name, value: "—", tone: "warn", hint: `Not known now: ${problemOf(poll.error).title.toLowerCase()}` };
  if (!poll.data) return { label: name, value: "—", hint: "Loading" };
  return { label: name, ...value() };
}

export function useUsageOfDay(api: ConsoleApi) {
  return usePoll(
    (signal) => {
      const { from, to } = lastOf(24 * HOUR);
      return api.getUsage(from, to, signal);
    },
    HOME_POLL_MS,
    "home-usage",
  );
}

export function usageTiles(usage: ReturnType<typeof useUsageOfDay>): Kpi[] {
  const rows = usage.data?.data.tenants ?? [];
  const priced = rows.filter((t) => t.costUSD !== null);
  return [
    tile(usage, "Requests, 24 hours", link("usage"), () => ({
      value: fmtCompact(rows.reduce((a, t) => a + t.requests, 0)),
      hint: usage.data?.data.lostRecords ? "some records were lost, so there were more" : "counted at the gateway",
    })),
    tile(usage, "Cost, 24 hours", link("usage"), () => ({
      // No request costs nothing, and requests without a price cost an unknown amount.
      value: rows.length === 0 ? usd.format(0) : priced.length === 0 ? "—" : usd.format(priced.reduce((a, t) => a + (t.costUSD ?? 0), 0)),
      hint: rows.length > 0 && priced.length === 0 ? "no price is set" : priced.length < rows.length || priced.some((t) => t.unpriced !== 0) ? "without the requests that have no price" : "at the model prices, not an invoice",
    })),
  ];
}

