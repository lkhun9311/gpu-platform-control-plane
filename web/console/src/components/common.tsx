import type { ReactNode } from "react";
import { ApiError } from "../api/client";
import type { DataSource } from "../api/types";

// SourceBadge names the origin of the numbers on a screen.
// Mock data gets a note role and the words MOCK DATA, so it is told apart by text and not only by colour.
export function SourceBadge({ source }: { source: DataSource | undefined }) {
  if (!source) return null;
  if (source.kind === "mock") {
    return (
      <p className="source source-mock" role="note" aria-label="data source">
        <strong>MOCK DATA</strong> — not measured. {source.via}
      </p>
    );
  }
  return (
    <p className="source source-live" aria-label="data source">
      Live: {source.via}
    </p>
  );
}

export function Updated({ at, loading, onRefresh }: { at: Date | undefined; loading: boolean; onRefresh: () => void }) {
  return (
    <div className="updated">
      <span aria-live="polite">
        {loading ? "Loading…" : at ? `Updated ${at.toLocaleTimeString()}` : "Not loaded yet"}
      </span>
      <button type="button" onClick={onRefresh} disabled={loading}>
        Refresh
      </button>
    </div>
  );
}

// ErrorNotice explains a failure in terms of what the operator can do about it.
// When older data is still on screen it says so, because a stale table must not pass for a current one.
export function ErrorNotice({ error, stale }: { error: Error; stale: boolean }) {
  let hint = "";
  if (error instanceof ApiError) {
    if (error.status === 401 || error.status === 403) hint = "The source refused the request: check the token.";
    else if (error.status === 0) hint = "The source is unreachable: check that the proxy is running.";
  }
  return (
    <div className="error" role="alert">
      <p>
        <strong>Could not load.</strong> {hint}
      </p>
      <p className="mono">{error.message}</p>
      {stale && <p>The figures below are from the last successful load and may be out of date.</p>}
    </div>
  );
}

export function Empty({ children }: { children: ReactNode }) {
  return (
    <p className="empty" role="status">
      {children}
    </p>
  );
}

const integer = new Intl.NumberFormat("en-US", { maximumFractionDigits: 0 });

export function fmtInt(n: number): string {
  return integer.format(n);
}

// fmtSeconds keeps three significant figures and switches to milliseconds below one second.
export function fmtSeconds(s: number | null): string {
  if (s === null) return "—";
  if (s < 1) return `${(s * 1000).toPrecision(3)}ms`;
  return `${s.toPrecision(3)}s`;
}
