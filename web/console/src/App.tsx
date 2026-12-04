import { useEffect, useMemo, useState } from "react";
import type { ConsoleApi } from "./api/client";
import { Audit } from "./screens/Audit";
import { Deployments } from "./screens/Deployments";
import { Slo } from "./screens/Slo";
import { Usage } from "./screens/Usage";

const SCREENS = [
  { id: "deployments", label: "Deployments" },
  { id: "usage", label: "Usage" },
  { id: "slo", label: "SLO" },
  { id: "audit", label: "Audit" },
] as const;

type ScreenId = (typeof SCREENS)[number]["id"];

function fromHash(hash: string): ScreenId {
  const id = hash.replace(/^#\/?/, "");
  return SCREENS.find((s) => s.id === id)?.id ?? "deployments";
}

// App takes a factory rather than a client so the token stays in React state and never in storage.
// A bearer token in localStorage would outlive the tab and be readable by any script on the origin.
export function App({ makeApi }: { makeApi: (token: () => string) => ConsoleApi }) {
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
      <header>
        <h1>gpuaas operations</h1>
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
            value={draft}
            onChange={(e) => setDraft(e.target.value)}
          />
          <button type="submit">Use</button>
          <span className="sub" aria-live="polite">
            {token ? "token set" : "no token"}
          </span>
        </form>
        <nav aria-label="Screens">
          <ul>
            {SCREENS.map((s) => (
              <li key={s.id}>
                <a href={`#/${s.id}`} aria-current={screen === s.id ? "page" : undefined}>
                  {s.label}
                </a>
              </li>
            ))}
          </ul>
        </nav>
      </header>
      <main>
        {screen === "deployments" && <Deployments api={api} />}
        {screen === "usage" && <Usage api={api} token={token} />}
        {screen === "slo" && <Slo api={api} />}
        {screen === "audit" && <Audit api={api} />}
      </main>
    </div>
  );
}
