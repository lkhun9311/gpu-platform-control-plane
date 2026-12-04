/// <reference types="vitest/config" />
import { defineConfig, loadEnv, type Plugin } from "vite";
import react from "@vitejs/plugin-react";

// The only upstream paths the console reads, matched on the path before the query string.
// kubectl proxy carries the operator's full kubeconfig, so forwarding anything else would hand any script on this origin write access to the cluster.
export const ALLOWED_READS: RegExp[] = [
  /^\/k8s\/apis\/platform\.lkhun9311\.github\.io\/v1\/inferencedeployments$/,
  /^\/prom\/api\/v1\/query$/,
  /^\/gateway\/usage$/,
];

const PREFIXES = ["/k8s", "/prom", "/gateway"];

// readOnlyGuard refuses every proxied request that is not a GET of an allowed path.
// Middleware registered in configureServer runs before Vite's proxy, so a refused request never reaches the upstream.
function readOnlyGuard(): Plugin {
  return {
    name: "console-read-only-guard",
    configureServer(server) {
      server.middlewares.use((req, res, next) => {
        const path = (req.url ?? "").split("?")[0] ?? "";
        // A bare prefix match, not a path-segment match, because Vite's proxy matches contexts with startsWith and would forward /k8sapis/... after stripping /k8s.
        if (!PREFIXES.some((p) => path.startsWith(p))) return next();
        if (req.method === "GET" && ALLOWED_READS.some((re) => re.test(path))) return next();
        res.statusCode = 403;
        res.end("the console proxy forwards only GET of the paths the console reads");
      });
    },
  };
}

// The browser only ever talks to its own origin.
// Each upstream is reached through a same-origin path prefix, so no credential or CORS policy has to be opened on the cluster side.
// In production the same prefixes and the same allow-list are expected from whatever reverse proxy serves dist/.
export default defineConfig(({ mode }) => {
  const env = loadEnv(mode, ".", "CONSOLE_");
  const target = (name: string, fallback: string) => env[name] ?? fallback;
  const strip = (prefix: string) => (p: string) => p.slice(prefix.length);
  return {
    plugins: [readOnlyGuard(), react()],
    server: {
      proxy: {
        // `kubectl proxy --port 8001` gives a read path to the apiserver with the operator's own kubeconfig.
        // changeOrigin sets Host to the target, because kubectl proxy refuses hosts outside its --accept-hosts list.
        "/k8s": { target: target("CONSOLE_K8S_URL", "http://127.0.0.1:8001"), changeOrigin: true, rewrite: strip("/k8s") },
        "/prom": { target: target("CONSOLE_PROM_URL", "http://127.0.0.1:9090"), changeOrigin: true, rewrite: strip("/prom") },
        // The gateway serves /usage on its metrics listener, :8081, not on the API port.
        "/gateway": {
          target: target("CONSOLE_GATEWAY_URL", "http://127.0.0.1:8081"),
          changeOrigin: true,
          rewrite: strip("/gateway"),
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
