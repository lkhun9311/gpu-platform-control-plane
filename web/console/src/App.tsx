import { useEffect, useMemo, useRef, useState } from "react";
import type { ConsoleApi } from "./api/client";
import type { Session } from "./api/session";
import { ErrorState, LoadingState } from "./components/common";
import { Audit } from "./screens/Audit";
import { Deployments } from "./screens/Deployments";
import { Latency } from "./screens/Latency";
import { Playground } from "./screens/Playground";
import { NoAccess, SignInDisabled, SignedOut } from "./screens/SignIn";
import { Usage } from "./screens/Usage";

// needs says who a screen is for: "admin" sees every tenant, "chat" may spend its tenant's budget, and "none" is for everyone.
const SCREENS = [
  { id: "deployments", label: "Deployments", blurb: "Rollouts and replicas", needs: "admin" },
  { id: "usage", label: "Usage", blurb: "Tokens per tenant", needs: "none" },
  { id: "latency", label: "Latency", blurb: "Percentiles at the gateway", needs: "admin" },
  { id: "audit", label: "Audit", blurb: "Keys and changes", needs: "admin" },
  { id: "playground", label: "Playground", blurb: "Try a model", needs: "chat" },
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

function mayOpen(viewer: Viewer, needs: (typeof SCREENS)[number]["needs"]): boolean {
  switch (viewer.state) {
    case "sample":
      return true;
    case "local":
      // The dev server holds no tenant's key, so it has nothing to chat with.
      return needs !== "chat";
    case "signedIn":
      return needs === "none" || (needs === "admin" ? viewer.admin : viewer.chat);
  }
}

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
  const [path, query] = useHash().split("?");
  const requestId = new URLSearchParams(query).get("request") ?? undefined;
  // Leaving a screen out only spares a tenant user its refusal; the server is what refuses it.
  const screens = SCREENS.filter((s) => mayOpen(viewer, s.needs));
  const current = screens.find((s) => s.id === path) ?? screens[0];
  const screen: ScreenId | undefined = current?.id;
  const label = current?.label;
  const main = useRef<HTMLElement>(null);
  const shown = useRef(screen);
  useEffect(() => {
    if (shown.current === screen) return;
    shown.current = screen;
    // The link that was pressed stays in the menu, so without this a keyboard user would tab through the menu again on every screen.
    main.current?.focus();
  }, [screen]);
  return (
    <div className="app">
      <title>{label ? `${label} · GPU platform` : "GPU platform"}</title>
      <a
        className="skip-link"
        href="#main"
        onClick={(e) => {
          // The address holds the screen, so the link moves the focus and leaves the address alone.
          e.preventDefault();
          main.current?.focus();
        }}
      >
        Skip to content
      </a>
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
        <main id="main" ref={main} tabIndex={-1} aria-label={label}>
          {screen === "deployments" && <Deployments api={api} />}
          {screen === "usage" && <Usage api={api} requestId={viewer.state === "signedIn" && !viewer.tenant ? undefined : requestId} />}
          {screen === "latency" && <Latency api={api} />}
          {screen === "audit" && <Audit api={api} />}
          {screen === "playground" && <Playground api={api} />}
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
  const [expired, setExpired] = useState(false);
  // Whether this page last knew somebody to be signed in, and has not signed them out itself.
  const signedIn = useRef(false);

  useEffect(() => {
    const ctrl = new AbortController();
    loadSession(ctrl.signal).then(
      (s) => {
        if (ctrl.signal.aborted) return;
        setSession(s);
        setExpired(s.state === "signedOut" && signedIn.current);
        signedIn.current = s.state === "signedIn";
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
    signedIn.current = false;
    signOut(csrfToken).then(reload, (e: unknown) => {
      setSession(undefined);
      setError(e instanceof Error ? e : new Error(String(e)));
    });
  };

  if (error)
    return (
      <main className="gate">
        <ErrorState error={error} onRetry={reload} />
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
      return <SignedOut expired={expired} />;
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
