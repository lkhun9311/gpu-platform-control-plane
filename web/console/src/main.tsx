import { StrictMode, type ComponentProps } from "react";
import { createRoot } from "react-dom/client";
import { App } from "./App";
import type { Fetch } from "./api/client";
import { createControlApi } from "./api/controlApi";
import { createSampleApi } from "./api/sample";
import { loadSession, signOut } from "./api/session";
import { DEFAULT_BASES, createSourcesApi } from "./api/sources";
import "./styles.css";

const browserFetch: Fetch = (...args) => fetch(...args);

// Defined at module scope so App's memoised client is not rebuilt on every render.
const live: ComponentProps<typeof App> = {
  loadSession: (signal) => loadSession(browserFetch, signal),
  signOut: (csrfToken) => signOut(browserFetch, csrfToken),
  makeApi: (session, onSessionEnded) => {
    if (session.state !== "signedIn") return createSourcesApi({ ...DEFAULT_BASES, fetch: browserFetch });
    return createControlApi({
      ...DEFAULT_BASES,
      fetch: async (...args) => {
        const res = await fetch(...args);
        if (res.status === 401) onSessionEnded();
        return res;
      },
    });
  },
};

const sampleProps: ComponentProps<typeof App> = {
  loadSession: () => Promise.resolve({ state: "sample" }),
  signOut: () => Promise.resolve(),
  makeApi: () => createSampleApi(),
};

// Sample mode is chosen at build time, so a live build cannot be switched into showing fixtures by a URL parameter or by a server.
const props = import.meta.env.VITE_CONSOLE_DATA === "sample" ? sampleProps : live;

const root = document.getElementById("root");
if (!root) throw new Error("index.html has no #root element");
createRoot(root).render(
  <StrictMode>
    <App {...props} />
  </StrictMode>,
);
