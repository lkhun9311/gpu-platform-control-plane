import { StrictMode } from "react";
import { createRoot } from "react-dom/client";
import { App } from "./App";
import { DEFAULT_BASES, createSourcesApi } from "./api/sources";
import "./styles.css";

// Defined at module scope so App's memoised client is not rebuilt on every render.
const makeApi = (token: () => string) =>
  createSourcesApi({ ...DEFAULT_BASES, fetch: (...args) => fetch(...args), token });

const root = document.getElementById("root");
if (!root) throw new Error("index.html has no #root element");
createRoot(root).render(
  <StrictMode>
    <App makeApi={makeApi} />
  </StrictMode>,
);
