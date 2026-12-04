/// <reference types="vitest/config" />
import { defineConfig, loadEnv } from "vite";
import react from "@vitejs/plugin-react";

// The browser only ever talks to its own origin.
// Each upstream is reached through a same-origin path prefix, so no credential or CORS policy has to be opened on the cluster side.
// In production the same prefixes are expected from whatever reverse proxy serves dist/.
export default defineConfig(({ mode }) => {
  const env = loadEnv(mode, ".", "CONSOLE_");
  const target = (name: string, fallback: string) => env[name] ?? fallback;
  return {
    plugins: [react()],
    server: {
      proxy: {
        // `kubectl proxy --port 8001` gives a read path to the apiserver with the operator's own kubeconfig.
        "/k8s": {
          target: target("CONSOLE_K8S_URL", "http://127.0.0.1:8001"),
          rewrite: (p) => p.replace(/^\/k8s/, ""),
        },
        "/prom": {
          target: target("CONSOLE_PROM_URL", "http://127.0.0.1:9090"),
          rewrite: (p) => p.replace(/^\/prom/, ""),
        },
        // The gateway serves /usage on its metrics listener, :8081, not on the API port.
        "/gateway": {
          target: target("CONSOLE_GATEWAY_URL", "http://127.0.0.1:8081"),
          rewrite: (p) => p.replace(/^\/gateway/, ""),
        },
      },
    },
    test: {
      environment: "jsdom",
      globals: true,
      setupFiles: ["./src/test-setup.ts"],
    },
  };
});
