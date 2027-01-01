import { useEffect, useMemo, useRef, useState } from "react";
import type { ConsoleApi } from "./api/client";
import type { Session } from "./api/session";
import { ErrorState, LoadingState } from "./components/common";
import { NoAccess, SignInDisabled, SignedOut } from "./screens/SignIn";
import { Console } from "./shell/Console";
import type { Viewer } from "./shell/pages";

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
