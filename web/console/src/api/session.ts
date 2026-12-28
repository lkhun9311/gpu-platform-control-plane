import { ApiError, getJson, type Fetch } from "./client";

// Session is what the server that serves this page says about who is looking at it.
// The page decides nothing from it but what to draw: every read is refused or allowed by the server.
export type Session =
  // The dev server on the operator's own machine: no sign-in, and the operator's own credentials behind the proxy.
  | { state: "local" }
  // Fixtures only, chosen at build time.
  // With a tenant it shows what that tenant's own people see, and without one what an administrator sees.
  | { state: "sample"; tenant?: string }
  | { state: "disabled" }
  | { state: "signedOut" }
  | { state: "noAccess"; subject: string; csrfToken: string }
  | { state: "signedIn"; admin: boolean; tenant?: string; chat: boolean; csrfToken: string };

// "sample" is missing because a server must not be able to say it; see main.tsx.
const FROM_SERVER = ["local", "disabled", "signedOut", "noAccess", "signedIn"];

export const LOGIN_PATH = "/auth/login";

export async function loadSession(fetchFn: Fetch, signal?: AbortSignal): Promise<Session> {
  const s = await getJson<Session>(fetchFn, "/auth/session", { signal });
  // An unknown answer is an error and not a signed-out page, because it means this page and its server do not belong together.
  if (!FROM_SERVER.includes(s.state)) throw new ApiError(200, "/auth/session answered with a state this page does not know");
  return s;
}

// sessionFetch binds every read to the session this page loaded.
// The server refuses the token of another session with a 401, which is what a page gets after another tab signed in as someone else.
// A 403 is reported too: this page asks only for what it was told the account may read, so a refusal means that has changed.
export function sessionFetch(fetchFn: Fetch, csrfToken: string, onRefused: () => void): Fetch {
  return async (input, init) => {
    const headers = new Headers(init?.headers);
    headers.set("X-CSRF-Token", csrfToken);
    const res = await fetchFn(input, { ...init, headers });
    if (res.status === 401 || res.status === 403) onRefused();
    return res;
  };
}

export async function signOut(fetchFn: Fetch, csrfToken: string): Promise<void> {
  const res = await fetchFn("/auth/logout", { method: "POST", headers: { "X-CSRF-Token": csrfToken } });
  if (!res.ok) throw new ApiError(res.status, `/auth/logout answered ${res.status}`);
}
