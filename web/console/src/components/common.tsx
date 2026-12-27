import { useId, useState, type ReactNode } from "react";
import { ApiError } from "../api/client";
import type { DataSource } from "../api/types";
import { GLOSSARY, type GlossaryKey } from "../glossary";

export type Tone = "ok" | "progress" | "warn" | "bad" | "neutral";

// Icons are drawn inline so the console needs no icon font or image request.
const ICON_PATHS: Record<string, string> = {
  ok: "M4 10.5 8 14.5 16 6",
  progress: "M15.5 7A6 6 0 1 0 16 11M16 3v4h-4",
  warn: "M10 3 18 17H2L10 3ZM10 8v4M10 14.5v.5",
  bad: "M5 5l10 10M15 5 5 15",
  neutral: "M5 10h10",
  info: "M10 9v5M10 6v.5M10 2a8 8 0 1 0 0 16 8 8 0 0 0 0-16Z",
  empty: "M3 6h14v10H3zM3 6l2-3h10l2 3",
  retry: "M15.5 7A6 6 0 1 0 16 11M16 3v4h-4",
  sample: "M4 4h12v12H4zM7 8h6M7 11h6M7 14h3",
};

export function Icon({ name, label }: { name: keyof typeof ICON_PATHS | Tone; label?: string }) {
  return (
    <svg
      className="icon"
      viewBox="0 0 20 20"
      width="16"
      height="16"
      aria-hidden={label ? undefined : true}
      role={label ? "img" : undefined}
      aria-label={label}
    >
      <path d={ICON_PATHS[name]} fill="none" stroke="currentColor" strokeWidth="2" strokeLinecap="round" strokeLinejoin="round" />
    </svg>
  );
}

// StatusPill pairs every status colour with an icon and a word, so colour is never the only signal.
export function StatusPill({ tone, children }: { tone: Tone; children: ReactNode }) {
  return (
    <span className={`pill pill-${tone}`}>
      <Icon name={tone} />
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

export function PageHeader({ title, headline, children }: { title: string; headline: string; children?: ReactNode }) {
  return (
    <div className="page-header">
      <div>
        <p className="eyebrow">{title}</p>
        <h2 className="headline">{headline}</h2>
      </div>
      <div className="page-header-side">{children}</div>
    </div>
  );
}

export interface Kpi {
  label: ReactNode;
  value: string;
  unit?: string;
  hint?: ReactNode;
  tone?: Tone;
}

export function KpiRow({ items }: { items: Kpi[] }) {
  return (
    <ul className="kpis" aria-label="Key figures">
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

// SourceBadge names the origin of the numbers on a screen.
// Sample data carries a note role and the words "Sample data", so it is told apart by text and not only by colour.
export function SourceBadge({ source }: { source: DataSource | undefined }) {
  if (!source) return null;
  if (source.kind === "mock") {
    return (
      <p className="source source-sample" role="note" aria-label="data source">
        <span className="badge badge-sample">
          <Icon name="sample" />
          Sample data
        </span>
        <span className="source-via">Not measured. {source.via}</span>
      </p>
    );
  }
  return (
    <p className="source source-live" aria-label="data source">
      <span className="badge badge-live">
        <Icon name="ok" />
        Live
      </span>
      <span className="source-via">{source.via}</span>
    </p>
  );
}

export function Updated({ at, loading, onRefresh }: { at: Date | undefined; loading: boolean; onRefresh: () => void }) {
  return (
    <div className="updated">
      <span aria-live="polite">
        {loading ? "Refreshing…" : at ? `Updated ${at.toLocaleTimeString()}` : "Not loaded yet"}
      </span>
      <button type="button" className="btn btn-quiet" onClick={onRefresh} disabled={loading}>
        <Icon name="retry" />
        Refresh
      </button>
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

function errorAdvice(error: Error): { title: string; advice: string } {
  if (error instanceof ApiError) {
    if (error.status === 401 || error.status === 403)
      return { title: "The source refused the request", advice: "Your account may not read this, or the credential the server holds for it is missing or wrong." };
    if (error.status === 0)
      return { title: "The source is unreachable", advice: "Check that the proxy to it is running." };
    return { title: `The source answered ${error.status}`, advice: "The details below are what it said." };
  }
  return { title: "Something failed while loading", advice: "The details below say what." };
}

// ErrorState explains a failure in terms of what the operator can do about it.
// When older data is still on screen it says so, because a stale table must not pass for a current one.
export function ErrorState({ error, stale, onRetry }: { error: Error; stale: boolean; onRetry: () => void }) {
  const { title, advice } = errorAdvice(error);
  return (
    <div className="state state-error" role="alert">
      <Icon name="bad" />
      <div>
        <p className="state-title">{title}</p>
        <p>{advice}</p>
        {stale && <p>The figures below are from the last successful load and may be out of date.</p>}
        <details>
          <summary>Details</summary>
          <p className="mono">{error.message}</p>
        </details>
      </div>
      <button type="button" className="btn" onClick={onRetry}>
        <Icon name="retry" />
        Retry
      </button>
    </div>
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

// ViewToggle switches a figure between its chart and the table of the same numbers.
export function useViewToggle(): [boolean, ReactNode] {
  const [table, setTable] = useState(false);
  const toggle = (
    <div className="toggle" role="group" aria-label="View">
      <button type="button" aria-pressed={!table} onClick={() => setTable(false)}>
        Chart
      </button>
      <button type="button" aria-pressed={table} onClick={() => setTable(true)}>
        Table
      </button>
    </div>
  );
  return [table, toggle];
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
