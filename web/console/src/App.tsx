import { useEffect, useMemo, useState } from "react";
import type { ConsoleApi } from "./api/client";
import type { Session } from "./api/session";
import { ErrorState, LoadingState } from "./components/common";
import { Audit } from "./screens/Audit";
import { Deployments } from "./screens/Deployments";
import { Latency } from "./screens/Latency";
import { NoAccess, SignInDisabled, SignedOut } from "./screens/SignIn";
import { Usage } from "./screens/Usage";

const SCREENS = [
  { id: "deployments", label: "Deployments", blurb: "Rollouts and replicas", everyTenant: true },
  { id: "usage", label: "Usage", blurb: "Tokens per tenant", everyTenant: false },
  { id: "latency", label: "Latency", blurb: "Percentiles at the gateway", everyTenant: true },
  { id: "audit", label: "Audit", blurb: "Keys and changes", everyTenant: true },
] as const;

type ScreenId = (typeof SCREENS)[number]["id"];

function useHash(): string {
  const [hash, setHash] = useState(() => window.location.hash);
  useEffect(() => {
    const onHash = () => setHash(window.location.hash);
    window.addEventListener("hashchange", onHash);
    return () => window.removeEventListener("hashchange", onHash);
  }, []);
  return hash.replace(/^#\/?/, "");
}

type Viewer = Extract<Session, { state: "local" | "sample" | "signedIn" }>;

function whoLine(viewer: Viewer): string {
  switch (viewer.state) {
    case "sample":
      return "Sample mode: no request leaves this page.";
    case "local":
      return "Local mode: no sign-in, and your own cluster credentials.";
    case "signedIn":
      return viewer.admin ? "Platform administrator, every tenant" : `Tenant ${viewer.tenant ?? "unknown"}`;
  }
}

function Console({ viewer, api, onSignOut }: { viewer: Viewer; api: ConsoleApi; onSignOut: () => void }) {
  const hash = useHash();
  // Leaving a screen out only spares a tenant user its refusal; the server is what refuses it.
  const screens = SCREENS.filter((s) => viewer.state !== "signedIn" || viewer.admin || !s.everyTenant);
  const screen: ScreenId | undefined = (screens.find((s) => s.id === hash) ?? screens[0])?.id;
  return (
    <div className="app">
      <aside className="sidebar">
        <p className="product">
          GPU platform
          <span>operations console</span>
        </p>
        <nav aria-label="Screens">
          <ul>
            {screens.map((s) => (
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
          <p className="sub" aria-label="signed in as">
            {whoLine(viewer)}
          </p>
          {viewer.state === "signedIn" && (
            <button type="button" className="btn btn-quiet" onClick={onSignOut}>
              Sign out
            </button>
          )}
        </header>
        <main>
          {screen === "deployments" && <Deployments api={api} />}
          {screen === "usage" && <Usage api={api} />}
          {screen === "latency" && <Latency api={api} />}
          {screen === "audit" && <Audit api={api} />}
        </main>
      </div>
    </div>
  );
}

// App asks who is looking before it draws or loads anything else.
// makeApi gets a callback for a refused read, which means the session or what it may read has changed since.
export function App({
  loadSession,
  signOut,
  makeApi,
}: {
  loadSession: (signal?: AbortSignal) => Promise<Session>;
  signOut: (csrfToken: string) => Promise<void>;
  makeApi: (session: Viewer, onRefused: () => void) => ConsoleApi;
}) {
  const [session, setSession] = useState<Session>();
  const [error, setError] = useState<Error>();
  const [tick, setTick] = useState(0);
  // Set from a refused read until the session has been asked again, however long that takes.
  const [refused, setRefused] = useState(false);

  useEffect(() => {
    const ctrl = new AbortController();
    loadSession(ctrl.signal).then(
      (s) => {
        if (ctrl.signal.aborted) return;
        setSession(s);
        setError(undefined);
        setRefused(false);
      },
      (e: unknown) => {
        if (ctrl.signal.aborted) return;
        // What was on screen belonged to a session nobody can vouch for now.
        setSession(undefined);
        setError(e instanceof Error ? e : new Error(String(e)));
        setRefused(false);
      },
    );
    return () => ctrl.abort();
  }, [loadSession, tick]);

  // Another tab may have signed out or signed in as someone else.
  // The server refuses this page's reads from then on; asking here only takes the old account's figures away sooner.
  useEffect(() => {
    const onVisible = () => {
      if (document.visibilityState === "visible") setTick((t) => t + 1);
    };
    document.addEventListener("visibilitychange", onVisible);
    return () => document.removeEventListener("visibilitychange", onVisible);
  }, []);

  const api = useMemo(
    () =>
      session?.state === "local" || session?.state === "sample" || session?.state === "signedIn"
        ? makeApi(session, () => {
            setRefused(true);
            setTick((t) => t + 1);
          })
        : undefined,
    [makeApi, session],
  );

  const reload = () => setTick((t) => t + 1);
  const leave = (csrfToken: string) => {
    signOut(csrfToken).then(reload, (e: unknown) => {
      setSession(undefined);
      setError(e instanceof Error ? e : new Error(String(e)));
    });
  };

  if (error)
    return (
      <main className="gate">
        <ErrorState error={error} stale={false} onRetry={reload} />
      </main>
    );
  if (!session)
    return (
      <main className="gate">
        <LoadingState label="Checking who is signed in" />
      </main>
    );
  switch (session.state) {
    case "disabled":
      return <SignInDisabled />;
    case "signedOut":
      return <SignedOut />;
    case "noAccess":
      return <NoAccess subject={session.subject} onSignOut={() => leave(session.csrfToken)} />;
    default:
      return (
        api && (
          <>
            {refused && (
              <main className="gate">
                <LoadingState label="Checking who is signed in" />
              </main>
            )}
            {/* A refused read may mean the account has changed, so what the earlier one loaded is off the screen until that is known.
                It stays mounted, because the same session may be confirmed and an unmount would load everything again. */}
            <div hidden={refused}>
              <Console
                // Another session, or another role in the same one, starts from empty screens, so nothing loaded before is shown to it.
                key={JSON.stringify(session)}
                viewer={session}
                api={api}
                onSignOut={() => {
                  if (session.state === "signedIn") leave(session.csrfToken);
                }}
              />
            </div>
          </>
        )
      );
  }
}
