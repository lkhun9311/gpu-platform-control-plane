# Google sign-in for the operations console

Date: 2026-12-26.
Issue: #903.
Scope: `web/console`, its new server (`cmd/console`, `internal/console`) and the REST port of `services/control-api`.
The gateway, the operator and the gRPC port keep their behaviour.

## Decision

**The sign-in ends in a small server of the console's own, which keeps the Google ID token in its memory and gives the browser an opaque cookie.**
**The control API verifies that same token on every request and alone decides the tenant and the role.**

```
browser ──cookie──> cmd/console ──Bearer ID token──> control API ──> role and tenant of the token's sub
                        │
                        └── administrators only ──> Kubernetes and Prometheus reads
```

OIDC says who the person is and nothing else.
`control-api.tokens` binds the exact `sub` to a role and to one tenant, as #964 built it for gRPC, and `Access` decides.
The console's server stores no role: it asks `GET /api/v1/me` each time it needs to know.

## Which token reaches the control API

The Google ID token, whose audience is the console's OAuth client ID.
The control API is configured with that client ID as the `audience` of its `PERSON` issuer, so it accepts tokens made for this console and no others.
Use the client for the console only: a second application that shared it would get tokens the control API accepts.

| Alternative | Why not |
|---|---|
| Google's access token | it is made for Google's own APIs and is opaque, so the control API could not verify it offline |
| A token the console signs itself | the console could then name anyone, administrators included, and a flaw in it would be a flaw in every identity |
| Trusted headers such as `X-User` | anything that reaches the control API's port could write them |
| An identity broker (Keycloak, Dex) with an audience of its own | one more service to run for one issuer; decided against on 2026-12-25 |

An ID token used as a bearer credential is wider than OIDC meant it to be.
It is bounded here: it lives for about an hour, it never reaches the browser, and only one service accepts its audience.

## Where the flow ends

| Alternative | Why not |
|---|---|
| Authorization code with PKCE in the browser | the ID token would sit in the page's memory, where any injected script can take it and use it elsewhere until it expires; it cannot be withdrawn; and the control API would need CORS |
| Sign-in inside the control API | sessions, cookies and CSRF would enter a stateless API that other clients use |
| An authenticating proxy in front (oauth2-proxy) | it would do the sign-in, but the rule that Kubernetes and Prometheus reads are for administrators still needs a server that asks the control API |
| The token sealed in the cookie, with no server state | signing out could not end a copied cookie |

The server uses the standard library only, so this adds no dependency.

## The checks

| Guard | Where |
|---|---|
| `state`: random per sign-in, sealed with AES-GCM in a cookie of the browser that started it, valid for 10 minutes | `callback` |
| A state is used once, whether the sign-in succeeds or not, even by someone who copied the link and the cookie | `sessions.spend` |
| At most 8 codes are at Google at once, and one more is a 503 that can be reloaded; hanging up frees no place | `callback` |
| PKCE with `S256`, although the client has a secret, so a leaked code is useless | `signInURL`, `redeem` |
| ID token: RS256 only, Google's key, exact issuer, the client ID as the only audience, expiry, `nonce`, a subject | `verify` |
| The control API verifies signature, issuer, audience and times again on every request | `TokenCallers` |
| The control API takes a person's token only when `azp` is the client ID, or absent with a single audience | `TokenCallers.madeFor` |
| Session cookie: 130 random bits, `__Host-`, `HttpOnly`, `Secure`, `SameSite=Strict` | `setCookie` |
| Every method but GET and HEAD needs the session's CSRF token in `X-CSRF-Token` | `requireCSRF` wraps every route |
| A read needs the same token, so a page left open after another tab changed accounts gets a 401 and not the other account's data | `signedIn` |
| Only the paths the page reads exist, each written out; the browser's headers are not forwarded | `Handler`, `controlAPIRequest` |
| Kubernetes and Prometheus reads need `admin` from `/api/v1/me`, asked for each request | `readAsAdmin` |
| REST accepts tokens of a `PERSON` issuer only, so a release pipeline cannot issue API keys | `PersonTokenFilter` |

The writes today are signing out and sending a chat ([the playground](2026-12-28-console-playground-design.md)).
The CSRF check wraps the whole server so that a later write, such as issuing a key, is covered from its first day.

**Sessions.**
A session ends with its ID token, about an hour after signing in, and a new sign-in is one click while Google's own session lasts.
No refresh token is asked for, because it would be a long-lived credential in this server's memory for the gain of that click.
Signing out deletes the session on the server, so a copied cookie stops working; it does not sign the person out of Google.
Signing in as someone else ends the session this browser had, once the new one is open.
An account holds five sessions and loses its oldest to a sixth.
The server holds 10000, and above that it turns the newcomer away, because ending another's session would let strangers sign everyone out.
Sessions are in memory: a restart signs everyone out, and the server runs as one replica.

**An account with no mapping** gets a page that says so and shows the account's own `sub`, and no data.
An administrator needs that number to add the mapping, and the control API does not log it.
The page asks for the scope `openid email` because Google's documentation wants one of `email` or `profile` beside `openid`; the address is neither read, shown nor logged by the console.

**A claim that says "admin"** in a token, a header or a cookie decides nothing, on either server.

## What happens to the shared usage token

The page no longer has a field for it, holds it or sends it, in any mode.
Signed in, usage comes from the control API per tenant, and the console's server never asks the gateway for usage.
Its one use of the gateway is the playground, with a tenant's own API key and only when `--gateway-url` is set.
The control API reads the gateway with that token as before, from its own file.

| How the console runs | What it does |
|---|---|
| `npm run dev` | as before, for one operator on their own machine with their own kubeconfig; the dev server adds `CONSOLE_USAGE_TOKEN` to gateway reads itself, and refuses to start on any host but the loopback one |
| `cmd/console`, default (`--sign-in=disabled`) | serves the page, which says that sign-in is not configured; every data route is a 503 |
| `cmd/console --sign-in=google` | sign-in as above; a missing setting stops the start with its name |

The mode is what the server answers and not something a URL or the page chooses.

## What each person sees

| | Usage | Deployments, Latency | Audit | Playground |
|---|---|---|---|---|
| `TENANT_ADMIN` | own tenant | refused, and not in the menu | not in the menu | at the own tenant's cost |
| `VIEWER` | own tenant | refused, and not in the menu | not in the menu | refused, and not in the menu |
| Platform administrator (`ADMIN`) | every tenant | yes | sample rows, labelled as before | refused: it has no tenant to charge |
| `USAGE_READER`, or no mapping | no access | no access | no access | no access |

Deployments and Latency read sources that know nothing of tenants, so they stay with administrators until the control API or Kubernetes RBAC (#1091) can answer per tenant.

## Steps for the owner

Only the owner can do these, and none was done here.

1. In the Google Cloud console choose or create a project, then open **Google Auth Platform**.
2. **Branding**: set the application's name and a support address.
3. **Audience**: choose **Internal** if every user belongs to one Google Workspace organization, and **External** otherwise.
   With External, any Google account can complete the sign-in, also while the application is in testing, because only `openid` and `email` are asked for.
   The mapping in the control API is therefore what grants access, and not this list.
4. **Clients**, **Create client**, type **Web application**.
   Leave the JavaScript origins empty, because no script talks to Google.
   Add one redirect URI, exactly `https://<console host>/auth/callback`; for a trial on one machine use `http://localhost:8090/auth/callback`.
5. Store the client secret now, because Google shows it once: write it to a file that only the console's process can read, or to a Kubernetes Secret mounted as one.
   Neither the secret nor the client ID belongs in this repository.
6. Give the control API the client ID as the audience:

   ```yaml
   control-api:
     tokens:
       issuers:
         - issuer: https://accounts.google.com
           kind: PERSON
           audience: <client ID>
           jwk-set-uri: https://www.googleapis.com/oauth2/v3/certs
           callers:
             - {subject: "<your sub>", role: ADMIN}
             - {subject: "<a user's sub>", role: VIEWER, tenant: team-a}
   ```

7. Start the console:

   ```bash
   (cd web/console && npm ci && npm run build)
   go run ./cmd/console --sign-in=google \
     --public-url=https://<console host> \
     --google-client-id=<client ID> --google-client-secret-file=<file> \
     --control-api-url=https://<control API> \
     --kubernetes-url=http://127.0.0.1:8001 --prometheus-url=http://127.0.0.1:9090
   ```

8. Sign in once.
   The page says the account has no access and shows its ID; put that in step 6 as the first `ADMIN` and restart the control API.

The control API's URL must be https, except on the same machine.
Its REST port serves TLS with Spring Boot's own `server.ssl` settings, and `--control-api-ca-file` names a private CA.
`--control-api-plaintext` sends people's tokens over http on a network you trust.

The administrators' alarm, log and request screens read more sources, and each has its own flags:

| Flag | What it is |
|---|---|
| `--prometheus-url` | the alarms and their graphs |
| `--logs-url`, `--logs-credentials-file` | the log store of `config/incident-logs`, and a file with its reader token |
| `--traces-url` | the trace store, Jaeger's query address |
| `--billing-url`, `--billing-credentials-file` | the billing service, and a file with `user:password` or a bearer token |
| `--gateway-namespace` | where the gateway runs; a request line from any other namespace is not evidence |
| `--evidence-plaintext` | sends the two credentials over http on a network you trust; without it their URLs must be https, except on the same machine |

A source without a URL is shown as missing.
The credentials are read once, at the start, so a new one needs a restart.
The usage ledger and the audit log are read from the control API as the person who is signed in, so they need no credential here.

| Bound | Value |
|---|---|
| the time a page may ask for | 7 days |
| log lines or requests in one answer | 500 |
| one source's answer | 4 MiB |
| all reads of one answer together | 30 s |
| request reports at once, and other reads at once | 4 and 16 |

They are settings and not measurements.
A request report gives the verdict of `platformctl incident`, because both run `internal/incident`.
`internal/console/ops_test.go` holds the two equal, with stand-ins for the sources.
`internal/console/real_sources_test.go` asks a real log store and a real Prometheus, and is skipped unless `CONSOLE_TEST_LOGS_URL` and `CONSOLE_TEST_PROMETHEUS_URL` name them.
These screens have not been followed on a cluster yet.

## Verification

| Case | Covered by |
|---|---|
| Wrong audience, issuer or nonce, expired, altered or missing signature, another algorithm | `TestASpoiledTokenSignsNobodyIn`; each first requires the unspoiled sign-in to work |
| Another state, another browser, too late | `TestACallbackIsRefusedUnlessThisBrowserStartedIt` |
| A replayed state, with an issuer that lets the code be used twice | `TestAStateIsUsedOnce` |
| Too many sign-ins or sessions, and a change of accounts | `TestExchangesAreBoundedAndAHangUpFreesNone`, `TestSessionsAreCapped`, `TestSwitchingAccountsEndsTheEarlierSession` |
| A failure of the control API is a 500 to a signed-in person and not a 401, which would end the session | `PersonErrorDispatchTest` |
| An unmapped subject | `TestAnUnmappedAccountGetsARefusalItsSubjectAndNoData`, `PersonSignInTest` |
| A tenant user who asks for another tenant | `TestATenantUserReadsItsTenantAndNoOther`, `PersonSignInTest` |
| A write without, or with another session's, CSRF token | `TestAWriteNeedsItsSessionsCSRFToken` |
| A page of an earlier session after the cookie changed | `TestAPageReadsOnlyAsTheSessionItLoaded` |
| No token in the page, the cookie or the session answer | `TestTheTokenNeverReachesTheBrowser` |
| The screens | `web/console/src/App.test.tsx` |

One rehearsal ran by hand on one machine with a real Chromium, a stand-in issuer on another site, the built page, `internal/console` and the real control API over Postgres.
A tenant user, an administrator and an unmapped account got the states above.
It is not a script in this repository, and Google itself was not called.
A second one, with a stand-in for the control API too, changed accounts in one tab and watched the other: its next read was a 401, and it then drew the new account.

## Limits

- No Google client exists yet, so the flow has not run against Google.
- There is no image and no manifest for `cmd/console`, and no CI job for `web/console`; its tests run by hand.
- The console's server speaks http and expects TLS to be ended in front of it.
- Google's endpoints are constants, so a change at Google needs a new build.
- A mapping is added or removed in the control API's configuration, which needs a restart; the console then follows at once.
- An ID token cannot be withdrawn, so someone who took one from the server's memory could use it at the control API until it expires.
- Usage signed in shows no token coverage and no count of unpriced requests, because the control API's totals do not carry them; the screen says so instead of showing zero.
- An administrator's usage report makes one request per tenant.
- The audit screen still shows labelled sample rows: the control API lists its log from the oldest entry, and the screen wants the newest.
- A sign-in started from a link on another site does not know the session its browser had, so that one lives until its token expires.
- With an External client anyone with a Google account can hold a session without data, so keep the console off the public internet or in front of a rate limit.
