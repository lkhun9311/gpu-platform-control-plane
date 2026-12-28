# A chat playground in the operations console

Date: 2026-12-28.
Issue: #989.
Builds on [the console's sign-in](2026-12-26-console-oidc-sign-in-design.md) (#903).

## The question

How does a signed-in person try a model in the console and see what one answer took and cost, without the browser ever holding a credential that works anywhere else?

## Decision

**The console's own server sends the chat, with an API key of the tenant that the control API names for this very request.**

```
browser ──cookie, CSRF token──> cmd/console ──ID token──> control API: which tenant, and may this person chat
                                     │
                                     └──the tenant's API key──> gateway ──> engine
```

The gateway sees an ordinary request of that tenant.
Its quota policy, rate limit, admission, routing and usage ledger therefore apply to a chat as they apply to any other call, and none of them has a second rule for the console.

## Where the chat could go

| Approach | Why, or why not |
|---|---|
| **A key per tenant on the console's server** (chosen) | nothing new for the gateway to trust, and a key is replaced or revoked as any other |
| The browser calls the gateway with a key | a key in a page can be taken and used elsewhere until it is revoked, and the gateway would need CORS |
| The gateway accepts the person's sign-in token | the gateway would need its own copy of who belongs to which tenant, and every request would depend on it |
| The console issues a key per session through the control API | a key reaches the gateway with the next publish of the key Secret, so the first chat would have to wait; and each sign-in would leave a key to clean up |
| A trusted header that names the tenant | whatever reaches the gateway's port could write it |

## Who may chat

A chat spends the tenant's budget.
`GET /api/v1/me` now says `chat`, and the control API answers it with the right to issue the tenant's API keys.
Whoever holds that right can already call the gateway as the tenant, so the playground gives nobody a power they lacked.
A `VIEWER` changes nothing for its tenant and does not chat.
An administrator is bound to no tenant, so there is none to charge.

## What is checked on every chat

| Check | Where |
|---|---|
| a live session, and its CSRF token | `requireCSRF`, `signedIn` |
| the tenant and the right to chat, asked of the control API | `payerOf` |
| the key is read from its file again, so a replaced one counts at once | `payerOf` |
| the conversation was held under that tenant, so an account that moved does not send one tenant's words to another's model | `chat` |
| the key belongs to that tenant, by the owner the gateway names | `modelsOf` |
| the model is one this tenant can call | `chat`, and again by the gateway |
| the body holds a tenant to compare, a model and user and assistant messages, and nothing else | `readChat` |

The request to the gateway is built anew.
The page chooses the model and the messages; the server sets the stream, the length limit and the request id.
The request id is random and made by the server, because the usage record is found by it.

`GET /v1/models` is new on the gateway.
It lists the models of the key's tenant, each resolved as a chat would resolve it, and spends no token of the rate limit.

## The numbers beside an answer

| Number | Source |
|---|---|
| First text | this browser's clock, from sending to the first piece of text, and labelled so; it includes the network and the checks above |
| Output tokens, cost | the usage ledger's record of the request, through the control API, and labelled so |
| Request | the id, with a link to `#/usage?request=<id>` |

Until the record has arrived the screen says that it is waiting, and after a minute that there is none.
It never fills in a count from the stream or a guess from the text, because that would be read as the billed one.
Tokens the engine did not report are "not counted" and not 0, and a model without a price has "no price".
The cost is the ledger's and is labelled as no invoice, which is what the ledger says of itself.

`GET /api/v1/tenants/{tenant}/usage/requests` is new on the control API.
It is the administrator's lookup by request id for one tenant's own people, and it leaves out other tenants' use of the same id.
The gateway's diagnostics route (#775) exists and is not used, because it is off by default and forgets.

## How an answer can end

An answer is complete only when its `[DONE]` arrived.

| What happens | What the screen shows |
|---|---|
| `[DONE]` | Complete, or "Cut at the length limit" when the model says so |
| the stop button, or leaving the screen | the request ends at the gateway, and the answer reads "Stopped by you, incomplete" |
| the engine dies or goes silent | the gateway's error event names the cause; Retry |
| the gateway's connection breaks | the console's server adds such an event, only between events; Retry |
| a 429 | "Too many requests", and Retry opens after the time the server asked for |
| the session ends, by signing out elsewhere or by its hour | the server ends the reply, also at the gateway; "Your session has ended" and a way to sign in |
| the browser loses the network | "The connection was lost"; Retry |
| the stream ends without `[DONE]` | "The answer broke off"; Retry |
| the right to chat, the model or the key is gone | each has its own words, and no Retry |

An incomplete answer keeps its text, is marked, and is not sent to the model with the next message.
The model's output is drawn as text only, so markup in it stays visible characters.

## Bounds

They are settings and not measurements: five minutes for a reply, 1024 tokens for an answer, 256 KiB for a conversation, four running replies for an account.

## What changed for every screen

One function (`src/problem.ts`) turns a failure into words, so 401, 403, 404, 409, 429, 5xx and a lost network read the same everywhere, and Retry is there only where it can help.
Figures left on screen by a failed reload are marked stale with the time they were loaded.
A section is named by its header, a change of screen moves the focus and the title, a link skips the menu, and a session that ended by itself says so.
No dependency was added.

## To turn it on

1. Issue an API key for each tenant that should have the playground, and put it in a file named after the tenant, such as one entry of a mounted Secret.
2. Start the console with `--gateway-url=<the gateway's user port>` and `--gateway-keys-dir=<that directory>`.
   The URL must be https, except on the same machine; `--gateway-plaintext` accepts http on a network you trust.

Without `--gateway-url` the playground is not in the menu and its routes answer 503.

## Verification

| Case | Covered by |
|---|---|
| the server's checks, the stop, the session's end and a broken stream | `internal/console/chat_test.go`, with a stand-in gateway |
| the model list | `internal/gateway/models_test.go` |
| who may chat, and one tenant's records | `PermissionTest`, `RequestEvidenceTest` |
| the stream's reading, cut at every byte | `web/console/src/api/chat.test.ts` |
| each state on the screen | `web/console/src/screens/Playground.test.tsx` |

## What is not covered

- It has not run against a real engine, a cluster or Google.
- The ledger names the tenant that paid and not the person who chatted.
- A right that is taken away ends the next chat and not one that is already streaming; signing out ends that too.
- A conversation lives in the page: reloading it, leaving the screen or losing the session clears it.
- Only `delta.content` is shown, so reasoning text and tool calls of a model are not.
- `--gateway-url` with a private CA needs that CA in the system's store.
- The dev server (`npm run dev`) has no playground, because it holds no tenant's key.
- End users' chat stays with Open WebUI (#914); this screen is for the people who run a tenant.
