import { StrictMode, type ComponentProps } from "react";
import { createRoot } from "react-dom/client";
import { App } from "./App";
import type { Fetch } from "./api/client";
import { createControlApi } from "./api/controlApi";
import { createSampleApi } from "./api/sample";
import { loadSession, sessionFetch, signOut } from "./api/session";
import { DEFAULT_BASES, createSourcesApi } from "./api/sources";
import { applyTheme, readTheme } from "./design/theme";
import "@cloudscape-design/global-styles/index-base.css";
import "./design/fonts.css";
import "./design/cloudscape-theme.css";
import "./styles.css";

const browserFetch: Fetch = (...args) => fetch(...args);

// Defined at module scope so App's memoised client is not rebuilt on every render.
const live: ComponentProps<typeof App> = {
  loadSession: (signal) => loadSession(browserFetch, signal),
  signOut: (csrfToken) => signOut(browserFetch, csrfToken),
  makeApi: (session, onRefused) => {
    if (session.state !== "signedIn") return createSourcesApi({ ...DEFAULT_BASES, fetch: browserFetch });
    return createControlApi(
      { ...DEFAULT_BASES, fetch: sessionFetch(browserFetch, session.csrfToken, onRefused) },
      session.tenant,
    );
  },
};

const sampleTenant = import.meta.env.VITE_CONSOLE_DATA === "sample-tenant" ? "tenant-a" : undefined;
const sampleProps: ComponentProps<typeof App> = {
  loadSession: () => Promise.resolve({ state: "sample", tenant: sampleTenant }),
  signOut: () => Promise.resolve(),
  makeApi: () => createSampleApi(sampleTenant),
};

// Sample mode is chosen at build time, so a live build cannot be switched into showing fixtures by a URL parameter or by a server.
const props = import.meta.env.VITE_CONSOLE_DATA === "sample" || sampleTenant ? sampleProps : live;

// Before the first draw, so a page in light never shows a dark frame of its own content.
applyTheme(readTheme());

const root = document.getElementById("root");
if (!root) throw new Error("index.html has no #root element");
createRoot(root).render(
  <StrictMode>
    <App {...props} />
  </StrictMode>,
);
