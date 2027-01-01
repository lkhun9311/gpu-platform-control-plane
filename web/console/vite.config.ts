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

const LOOPBACK = ["localhost", "127.0.0.1", "::1"];

// loopbackOnly stops the dev server when --host would open it to the network.
// Its proxy adds the shared usage token and the operator's kubeconfig to whatever asks, so whoever reaches it reads as the operator.
function loopbackOnly(): Plugin {
  return {
    name: "console-loopback-only",
    apply: "serve",
    configResolved(config) {
      const { host } = config.server;
      // An absent host is Vite's own default, which is localhost.
      if (host !== undefined && !LOOPBACK.includes(String(host)))
        throw new Error("the console's dev server serves the loopback host only, because it holds the operator's credentials");
    },
  };
}

// localSession tells the page that this dev server signs nobody in, which only cmd/console does.
// The built page has no such mode of its own: it draws what its server says, so it cannot be talked into local mode by a URL.
function localSession(): Plugin {
  return {
    name: "console-local-session",
    configureServer(server) {
      server.middlewares.use("/auth/session", (_req, res) => {
        res.setHeader("Content-Type", "application/json");
        res.end(JSON.stringify({ state: "local" }));
      });
    },
  };
}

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
// cmd/console serves dist/ to signed-in people instead, with an allow-list of its own; this server is for one operator's machine.
export default defineConfig(({ mode }) => {
  const env = loadEnv(mode, ".", "CONSOLE_");
  const target = (name: string, fallback: string) => env[name] ?? fallback;
  const strip = (prefix: string) => (p: string) => p.slice(prefix.length);
  return {
    plugins: [loopbackOnly(), readOnlyGuard(), localSession(), react()],
    // vite preview would inherit the proxy below without the guard above.
    preview: { proxy: {} },
    server: {
      host: "127.0.0.1",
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
          // Added here and not by the page, so no script, form or storage of the browser ever holds the shared token.
          // It has no VITE_ prefix, so a build cannot carry it either.
          headers: env.CONSOLE_USAGE_TOKEN ? { Authorization: `Bearer ${env.CONSOLE_USAGE_TOKEN}` } : undefined,
        },
      },
    },
    // The page's content security policy takes no data address, so no small file may be written into the bundle as one.
    build: { assetsInlineLimit: 0 },
    test: {
      environment: "jsdom",
      // The design system's modules import style sheets, which only Vite's own loader understands.
      server: { deps: { inline: [/@cloudscape-design/] } },
      globals: true,
      setupFiles: ["./src/test-setup.ts"],
    },
  };
});
