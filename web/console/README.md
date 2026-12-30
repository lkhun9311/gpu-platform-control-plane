# Operations console

The page `cmd/console` serves to signed-in people: React and TypeScript, built with Vite into `dist/`.
`src/` holds the screens, `src/api/` the calls to the console's own server, and `docs/screens/` the captured screens.

## Running

```
cd web/console
npm ci --ignore-scripts --no-audit --no-fund
npm run dev:sample      # the page on sample data, on the loopback address only
npm run build           # type check, then the bundle cmd/console serves
```

Node 24 is what CI uses.
Install scripts stay off, because no package of the lock file needs one for these commands.

## What CI runs

Each command below is the one a job of `.github/workflows/console.yml` runs, from `web/console`.
`hack/check-component-gates.py` fails when a job's command is missing from this list.

| Gate | Command | Fails on |
|---|---|---|
| Install | `npm ci --ignore-scripts --no-audit --no-fund` | a lock file that does not match `package.json` |
| Type check | `npm run typecheck` | a TypeScript error |
| ESLint | `npm run lint` | an error or a warning |
| Vitest | `npm test` | a failing test |
| Dependency audit | `npm audit --audit-level=high` | a published high or critical advisory against a locked package |

Two tests read files outside this directory: the gateway's metric names (`internal/gateway/metrics.go`) and the incident report's words (`internal/incident`).
The workflow's path filter names both, so a change there runs these jobs too.
A push to `dev` or `main` runs them for every change.
CodeQL analyses the TypeScript without a build (`codeql.yml`).
