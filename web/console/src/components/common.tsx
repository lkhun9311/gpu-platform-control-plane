import Button from "@cloudscape-design/components/button";
import { useEffect, useId, useRef, useState, type ReactNode } from "react";
import { ApiError } from "../api/client";
import type { DataSource, SourceState } from "../api/types";
import { GLOSSARY, type GlossaryKey } from "../glossary";
import { problemOf } from "../problem";
import { fmtSecond } from "../time";

export type Tone = "ok" | "progress" | "warn" | "bad" | "neutral";

// Icons are drawn inline so the console needs no icon font or image request.
const ICON_PATHS: Record<string, string> = {
  bad: "M5 5l10 10M15 5 5 15",
  info: "M10 9v5M10 6v.5M10 2a8 8 0 1 0 0 16 8 8 0 0 0 0-16Z",
  empty: "M3 6h14v10H3zM3 6l2-3h10l2 3",
  sample: "M4 4h12v12H4zM7 8h6M7 11h6M7 14h3",
  key: "M10 13.5a3.5 3.5 0 1 1-7 0 3.5 3.5 0 0 1 7 0ZM9 11l7-7M13 7l3 3",
  release: "M10 16V4M5 9l5-5 5 5",
  usage: "M4 16V9M10 16V4M16 16v-5",
};

export function Icon({ name }: { name: string }) {
  return (
    <svg className="icon" viewBox="0 0 20 20" width="18" height="18" aria-hidden="true">
      <path d={ICON_PATHS[name]} />
    </svg>
  );
}

// StatusPill pairs every status colour with a word, so colour is never the only signal.
// Red is kept for a bad state, and no figure or button uses it for anything else.
export function StatusPill({ tone, children }: { tone: Tone; children: ReactNode }) {
  return (
    <span className={`status status-${tone}`}>
      <i aria-hidden="true" />
      {children}
    </span>
  );
}

// Term shows a plain-English definition on hover or keyboard focus.
// It is a button so a keyboard user can reach it, and the definition is linked by aria-describedby so a screen reader reads it too.
export function Term({ k, children }: { k: GlossaryKey; children?: ReactNode }) {
  const id = useId();
  const entry = GLOSSARY[k];
  return (
    <span className="term">
      <button type="button" className="term-trigger" aria-describedby={id}>
        {children ?? entry.term}
      </button>
      <span role="tooltip" id={id} className="term-tip">
        <strong>{entry.term}</strong> {entry.text}
      </span>
    </span>
  );
}

export interface Crumb {
  text: string;
  href?: string;
}

// PageHeader names its page: the section around it points at id with aria-labelledby.
export function PageHeader({
  id,
  title,
  headline,
  crumbs,
  status,
  children,
}: {
  id: string;
  title: string;
  headline?: ReactNode;
  crumbs?: Crumb[];
  status?: ReactNode;
  children?: ReactNode;
}) {
  return (
    <>
      {crumbs && (
        <nav aria-label="Breadcrumbs" className="crumbs">
          <ol>
            {crumbs.map((c) => (
              <li key={c.text}>{c.href ? <a href={c.href}>{c.text}</a> : <span aria-current="page">{c.text}</span>}</li>
            ))}
          </ol>
        </nav>
      )}
      <div className="page-header">
        <div>
          {status}
          <h1 id={id}>{title}</h1>
          {headline && <p className="lead">{headline}</p>}
        </div>
        {children && <div className="page-header-side">{children}</div>}
      </div>
    </>
  );
}

// Choice picks one of a few settings, as radio buttons so that arrow keys move through it.
export function Choice<T extends string>({
  legend,
  options,
  value,
  onChange,
}: {
  legend: string;
  options: readonly { id: T; text: string }[];
  // Undefined when what is shown is none of the options, such as a range that a link carried.
  value: T | undefined;
  onChange: (id: T) => void;
}) {
  const name = useId();
  return (
    <fieldset className="segmented">
      <legend className="visually-hidden">{legend}</legend>
      {options.map((o) => (
        <label key={o.id}>
          <input type="radio" name={name} checked={value === o.id} onChange={() => onChange(o.id)} />
          {o.text}
        </label>
      ))}
    </fieldset>
  );
}

export interface Kpi {
  label: ReactNode;
  value: string;
  unit?: string;
  hint?: ReactNode;
  tone?: Tone;
}

export function KpiRow({ items, label = "Key figures" }: { items: Kpi[]; label?: string }) {
  return (
    <ul className="kpis" aria-label={label}>
      {items.map((k, i) => (
        <li key={i} className={`kpi${k.tone ? ` kpi-${k.tone}` : ""}`}>
          <span className="kpi-label">{k.label}</span>
          <span className="kpi-value">
            {k.value}
            {k.unit && <span className="kpi-unit"> {k.unit}</span>}
          </span>
          {k.hint && <span className="kpi-hint">{k.hint}</span>}
        </li>
      ))}
    </ul>
  );
}

// SourceBadge marks sample data, by words and not only by colour, before any of its numbers is read.
export function SourceBadge({ source }: { source: DataSource | undefined }) {
  if (source?.kind !== "mock") return null;
  return (
    <p className="sample-note" role="note" aria-label="data source">
      <span className="badge">
        <Icon name="sample" />
        Sample data
      </span>
      <span>Not measured. {source.via}</span>
    </p>
  );
}

// SourceLine says at the end of a page where its live numbers came from, and nothing when that source did not answer.
export function SourceLine({ source, state }: { source: DataSource | undefined; state?: SourceState }) {
  if (source?.kind !== "live" || (state && !answered(state))) return null;
  return (
    <p className="footnote" aria-label="data source">
      Live from {source.via}.
    </p>
  );
}

// NotKnown stands where an answer would be when the source behind it did not speak.
// It is never drawn as an empty list, which would say that nothing happened.
export function NotKnown({ what, source }: { what: string; source: SourceState }) {
  return (
    <div className="state state-missing" role="status">
      <Icon name="info" />
      <div>
        <p className="state-title">{what} not known</p>
        <p>The source behind this did not answer{source.detail ? `: ${source.detail}` : ", and it gave no reason"}</p>
      </div>
    </div>
  );
}

// Limit shows what an answered source says its answer does not hold.
export function Limit({ source }: { source: SourceState | undefined }) {
  if (!source?.detail || !answered(source)) return null;
  const { detail } = source;
  return <p className="footnote">{`${detail.charAt(0).toUpperCase()}${detail.slice(1)}${/[.!?]$/.test(detail) ? "" : "."}`}</p>;
}

export const answered = (s: SourceState | undefined): boolean => s?.state === "answered";

export function Updated({ at, loading, onRefresh }: { at: Date | undefined; loading: boolean; onRefresh: () => void }) {
  return (
    <div className="updated">
      <span aria-live="polite">{at ? `Updated ${fmtSecond(at)} UTC` : loading ? "Loading" : "Not loaded yet"}</span>
      <Button iconName="refresh" variant="icon" ariaLabel="Refresh" loading={loading} loadingText="Refreshing" onClick={onRefresh} />
    </div>
  );
}

// LoadingState shows the page's shape while the first answer is on its way, so the layout does not jump when it arrives.
export function LoadingState({ label, tiles = 4 }: { label: string; tiles?: number }) {
  return (
    <div className="state state-loading" role="status" aria-label={label}>
      <ul className="kpis" aria-hidden="true">
        {Array.from({ length: tiles }, (_, i) => (
          <li key={i} className="kpi skeleton" />
        ))}
      </ul>
      <div className="skeleton skeleton-block" aria-hidden="true" />
      <span className="visually-hidden">{label}</span>
    </div>
  );
}

// RetryButton waits as long as the server asked before it can be pressed, because an earlier try would only be refused again.
export function RetryButton({ error, onRetry }: { error: Error; onRetry: () => void }) {
  const after = (error instanceof ApiError && error.retryAfter) || 0;
  const [left, setLeft] = useState(after);
  const [waitingFor, setWaitingFor] = useState(error);
  // A new failure starts a new wait, even when it asks for as many seconds as the last one.
  if (waitingFor !== error) {
    setWaitingFor(error);
    setLeft(after);
  }
  useEffect(() => {
    if (after <= 0) return;
    // Counted from the clock and not by ticks, because a browser slows the timers of a hidden tab.
    const until = Date.now() + after * 1000;
    const timer = setInterval(() => {
      const rest = Math.max(0, Math.ceil((until - Date.now()) / 1000));
      setLeft(rest);
      if (rest === 0) clearInterval(timer);
    }, 250);
    return () => clearInterval(timer);
  }, [error, after]);
  return (
    <Button iconName="refresh" onClick={onRetry} disabled={left > 0}>
      {left > 0 ? `Retry in ${left}s` : "Retry"}
    </Button>
  );
}

// ErrorState explains a failure in terms of what the person can do about it.
// staleSince is when the figures still on screen were loaded; it is said here because a stale table must not pass for a current one.
export function ErrorState({ error, staleSince, onRetry }: { error: Error; staleSince?: Date; onRetry: () => void }) {
  const { title, advice, retry } = problemOf(error);
  return (
    <div className="state state-error" role="alert">
      <Icon name="bad" />
      <div>
        <p className="state-title">{title}</p>
        <p>{advice}</p>
        {staleSince && (
          <p className="stale">
            <StatusPill tone="warn">Stale</StatusPill> The figures below are from the last successful load, at{" "}
            {fmtSecond(staleSince)} UTC, and may be out of date.
          </p>
        )}
        <details>
          <summary>Details</summary>
          <p className="mono">{error.message}</p>
        </details>
      </div>
      {retry && <RetryButton error={error} onRetry={onRetry} />}
    </div>
  );
}

// Facts is a short row of named figures, each with where it comes from.
export function Facts({ items, small }: { items: { label: string; value: ReactNode; hint?: ReactNode }[]; small?: boolean }) {
  return (
    <dl className={small ? "facts facts-small" : "facts"}>
      {items.map((f) => (
        <div key={f.label}>
          <dt>{f.label}</dt>
          <dd>{f.value}</dd>
          {f.hint && <dd className="sub">{f.hint}</dd>}
        </div>
      ))}
    </dl>
  );
}

export function EmptyState({ title, children }: { title: string; children?: ReactNode }) {
  return (
    <div className="state state-empty" role="status">
      <Icon name="empty" />
      <div>
        <p className="state-title">{title}</p>
        {children && <p>{children}</p>}
      </div>
    </div>
  );
}

// useViewToggle switches a figure between its chart and the table of the same numbers.
export function useViewToggle(chart = "Chart"): [boolean, ReactNode] {
  const [table, setTable] = useState(false);
  const toggle = (
    <div className="segmented" role="group" aria-label="View">
      <button type="button" aria-pressed={!table} onClick={() => setTable(false)}>
        {chart}
      </button>
      <button type="button" aria-pressed={table} onClick={() => setTable(true)}>
        Table
      </button>
    </div>
  );
  return [table, toggle];
}

// CopyButton copies a text and says whether it did, because a browser can refuse.
export function CopyButton({ text, children, small }: { text: () => string; children: string; small?: boolean }) {
  const [said, setSaid] = useState<string>();
  const timer = useRef<ReturnType<typeof setTimeout>>(undefined);
  useEffect(() => () => clearTimeout(timer.current), []);
  const copy = async () => {
    try {
      await navigator.clipboard.writeText(text());
      setSaid("Copied");
    } catch {
      setSaid("Not copied, the browser refused");
    }
    clearTimeout(timer.current);
    timer.current = setTimeout(() => setSaid(undefined), 3000);
  };
  return (
    <span className="copy">
      <Button iconName="copy" variant={small ? "inline-icon" : "normal"} ariaLabel={children} onClick={() => void copy()}>
        {children}
      </Button>
      <span role="status" className={small || !said ? "sub" : "sub copy-said"}>
        {said}
      </span>
    </span>
  );
}

const integer = new Intl.NumberFormat("en-US", { maximumFractionDigits: 0 });
const compact = new Intl.NumberFormat("en-US", { notation: "compact", maximumFractionDigits: 1 });

export function fmtInt(n: number): string {
  return integer.format(n);
}

// fmtCompact is for KPI tiles, where 1.2M reads faster than 1,234,567.
export function fmtCompact(n: number): string {
  return compact.format(n);
}

const smallUsd = new Intl.NumberFormat("en-US", { style: "currency", currency: "USD", maximumSignificantDigits: 3 });

// fmtSmallUsd is for one request, whose cost is a fraction of a cent and would round to $0.00.
export function fmtSmallUsd(n: number): string {
  return smallUsd.format(n);
}

// fmtSeconds keeps three significant figures and switches to milliseconds below one second.
export function fmtSeconds(s: number | null): string {
  if (s === null) return "—";
  if (s < 1) return `${Number((s * 1000).toPrecision(3))}ms`;
  return `${Number(s.toPrecision(3))}s`;
}

// splitSeconds returns a value and its unit separately, for tiles that set the unit smaller.
export function splitSeconds(s: number | null): { value: string; unit: string } {
  if (s === null) return { value: "—", unit: "" };
  if (s < 1) return { value: String(Number((s * 1000).toPrecision(3))), unit: "ms" };
  return { value: String(Number(s.toPrecision(3))), unit: "s" };
}
