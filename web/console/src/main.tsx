import { StrictMode } from "react";
import { createRoot } from "react-dom/client";
import { App } from "./App";
import { createSampleApi } from "./api/sample";
import { DEFAULT_BASES, createSourcesApi } from "./api/sources";
import "./styles.css";

// Sample mode is chosen at build time, so a live build cannot be switched into showing fixtures by a URL parameter.
const sample = import.meta.env.VITE_CONSOLE_DATA === "sample";

// Defined at module scope so App's memoised client is not rebuilt on every render.
const makeApi = sample
  ? () => createSampleApi()
  : (token: () => string) => createSourcesApi({ ...DEFAULT_BASES, fetch: (...args) => fetch(...args), token });

const root = document.getElementById("root");
if (!root) throw new Error("index.html has no #root element");
createRoot(root).render(
  <StrictMode>
    <App makeApi={makeApi} needsToken={!sample} />
  </StrictMode>,
);
