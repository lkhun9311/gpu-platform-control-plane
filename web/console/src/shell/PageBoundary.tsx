import { Component, type ReactNode } from "react";

// PageBoundary keeps the menu when a page cannot be shown.
// A page's code is its own file, and after an update of the server the one this tab asks for can be gone.
export class PageBoundary extends Component<{ children: ReactNode }, { error?: Error }> {
  override state: { error?: Error } = {};

  static getDerivedStateFromError(error: Error) {
    return { error };
  }

  override render() {
    if (!this.state.error) return this.props.children;
    return (
      <div className="state state-error" role="alert">
        <div>
          <p className="state-title">This page could not be shown</p>
          <p>The console may have been updated since this tab was opened. Load it again.</p>
          <details>
            <summary>Details</summary>
            <p className="mono">{this.state.error.message}</p>
          </details>
        </div>
        <button type="button" className="link" onClick={() => window.location.reload()}>
          Load again
        </button>
      </div>
    );
  }
}
