import { useEffect, useMemo, useState } from "react";
import type { ConsoleApi } from "./api/client";
import { Audit } from "./screens/Audit";
import { Deployments } from "./screens/Deployments";
import { Latency } from "./screens/Latency";
import { Usage } from "./screens/Usage";

const SCREENS = [
  { id: "deployments", label: "Deployments", blurb: "Rollouts and replicas" },
  { id: "usage", label: "Usage", blurb: "Tokens per tenant" },
  { id: "latency", label: "Latency", blurb: "Percentiles at the gateway" },
  { id: "audit", label: "Audit", blurb: "Keys and changes" },
] as const;

type ScreenId = (typeof SCREENS)[number]["id"];

function fromHash(hash: string): ScreenId {
  const id = hash.replace(/^#\/?/, "");
  return SCREENS.find((s) => s.id === id)?.id ?? "deployments";
}

// App takes a factory rather than a client so the token stays in React state and never in storage.
// A bearer token in localStorage would outlive the tab and be readable by any script on the origin.
// needsToken is false only in sample mode, where no request leaves the page.
export function App({
  makeApi,
  needsToken = true,
}: {
  makeApi: (token: () => string) => ConsoleApi;
  needsToken?: boolean;
}) {
  const [screen, setScreen] = useState<ScreenId>(() => fromHash(window.location.hash));
  const [token, setToken] = useState("");
  const [draft, setDraft] = useState("");
  // Rebuilt when the token changes, so no request can go out with a token the field no longer holds.
  const api = useMemo(() => makeApi(() => token), [makeApi, token]);

  useEffect(() => {
    const onHash = () => setScreen(fromHash(window.location.hash));
    window.addEventListener("hashchange", onHash);
    return () => window.removeEventListener("hashchange", onHash);
  }, []);

  return (
    <div className="app">
      <aside className="sidebar">
        <p className="product">
          GPU platform
          <span>operations console</span>
        </p>
        <nav aria-label="Screens">
          <ul>
            {SCREENS.map((s) => (
              <li key={s.id}>
                <a href={`#/${s.id}`} aria-current={screen === s.id ? "page" : undefined}>
                  <span className="nav-label">{s.label}</span>
                  <span className="nav-blurb">{s.blurb}</span>
                </a>
              </li>
            ))}
          </ul>
        </nav>
      </aside>
      <div className="main-col">
        <header className="topbar">
          {needsToken ? (
            <form
              className="token"
              onSubmit={(e) => {
                e.preventDefault();
                setToken(draft.trim());
              }}
            >
              <label htmlFor="token">Usage token</label>
              <input
                id="token"
                type="password"
                autoComplete="off"
                placeholder="Bearer token for /usage"
                value={draft}
                onChange={(e) => setDraft(e.target.value)}
              />
              <button type="submit" className="btn">
                Use
              </button>
              <span className="sub" aria-live="polite">
                {token ? "Token set for this tab" : "No token"}
              </span>
            </form>
          ) : (
            <p className="sub">Sample mode: no request leaves this page.</p>
          )}
        </header>
        <main>
          {screen === "deployments" && <Deployments api={api} />}
          {screen === "usage" && <Usage api={api} token={needsToken ? token : "sample"} />}
          {screen === "latency" && <Latency api={api} />}
          {screen === "audit" && <Audit api={api} />}
        </main>
      </div>
    </div>
  );
}
