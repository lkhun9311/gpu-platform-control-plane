import { ApiError } from "./api/client";

export interface Problem {
  title: string;
  advice: string;
  // Whether the same request can succeed later without anything else being changed first.
  retry: boolean;
}

// What a server's own code says more precisely than its status does.
const BY_CODE: Record<string, Problem> = {
  session_ended: { title: "Your session has ended", advice: "Sign in again to go on.", retry: false },
  chat_not_permitted: {
    title: "This account may not chat",
    advice: "A chat is paid for by the tenant, so it takes the right to issue the tenant's API keys. An administrator can grant it.",
    retry: false,
  },
  cluster_unreachable: {
    title: "The cluster cannot be reached",
    advice: "Nobody can say now what state your deployments are in. They may still be answering.",
    retry: true,
  },
  deployments_unreadable: {
    title: "The platform may not read your deployments",
    advice: "An operator has to grant the control API that right. Your deployments may still be answering.",
    retry: true,
  },
  request_id_not_kept: {
    title: "This request cannot be looked up by its ID",
    advice: "The gateway keeps only a hash of an ID like this one. The report needs the ID as its client sent it.",
    retry: false,
  },
  busy: { title: "Too many questions at once", advice: "The console asks its sources only so many at a time. Try again in a moment.", retry: true },
  no_graph: { title: "This alarm has no graph", advice: "The console has no measure to draw for it.", retry: false },
  no_namespace: {
    title: "Nothing is set up for this tenant yet",
    advice: "A tenant's deployments run in a namespace of its own, and this one has none. Ask a platform administrator to set it up.",
    retry: true,
  },
  no_policy: {
    title: "This tenant has no quota policy",
    advice: "The gateway serves no tenant without one. Ask a platform administrator to add it.",
    retry: false,
  },
  model_not_found: { title: "This tenant has no such model", advice: "Pick another model. This one may have been removed.", retry: false },
  payload_too_large: { title: "The conversation is too long", advice: "Clear it and start a new one.", retry: false },
  playground_off: { title: "The playground is not configured", advice: "An operator has to name a gateway for it.", retry: false },
  no_tenant_key: {
    title: "The console cannot call the gateway for this tenant",
    advice: "It holds no key for it. An operator has to add one.",
    retry: false,
  },
  tenant_key_refused: {
    title: "The gateway refused the console's key",
    advice: "The key for this tenant was revoked or replaced. An operator has to give the console the current one.",
    retry: false,
  },
  tenant_changed: {
    title: "Your account belongs to another tenant now",
    advice: "Nothing was sent. Reload the page to start a conversation for that tenant.",
    retry: false,
  },
  too_many_chats: { title: "Too many replies at once", advice: "This account has other replies running. Stop one or wait for it.", retry: true },
  upstream_aborted: { title: "The model server stopped", advice: "It ended before the answer was complete.", retry: true },
  idle_timeout: { title: "The model server went silent", advice: "The gateway ended the answer after waiting for more.", retry: true },
  inflight_lease_lost: { title: "The gateway ended the answer", advice: "It could no longer count it within the tenant's limit.", retry: true },
  engine_error: { title: "The model server reported an error", advice: "The answer is not complete. The details say what it reported.", retry: true },
  reply_too_long: { title: "The answer took too long", advice: "The console ends a reply that runs longer than it allows.", retry: true },
  gateway_lost: { title: "The gateway's connection broke", advice: "The answer stopped on its way to the console.", retry: true },
  stream_broken: { title: "The answer broke off", advice: "It ended without saying that it was complete.", retry: true },
  connection_lost: {
    title: "The connection was lost",
    advice: "This browser no longer reaches the console. Check the network. What was sent may still be counted.",
    retry: true,
  },
};

// problemOf is the one place that turns a failure into words, so the same failure reads the same on every screen.
export function problemOf(error: Error): Problem {
  if (!(error instanceof ApiError)) return { title: "Something failed while loading", advice: "The details below say what.", retry: true };
  const known = error.code === undefined ? undefined : BY_CODE[error.code];
  if (known) return known;
  switch (error.status) {
    case 0:
      return { title: "The source is unreachable", advice: "Check the network, and that the proxy to it is running.", retry: true };
    case 401:
    case 403:
      return {
        title: "The source refused the request",
        advice: "Your account may not read this, or the credential the server holds for it is missing or wrong.",
        // Access can be given while the page is open.
        retry: true,
      };
    case 404:
      return { title: "The source does not know this", advice: "It may have been removed, or this console and its source are of different versions.", retry: false };
    case 409:
      return { title: "Something else changed it first", advice: "Load the current state, then decide again.", retry: true };
    case 429:
      return { title: "Too many requests", advice: "The limit is per tenant, so others in it count too.", retry: true };
  }
  if (error.status >= 500)
    return { title: `The source failed with ${error.status}`, advice: "The fault is on the server's side. The details below are what it said.", retry: true };
  return { title: `The source answered ${error.status}`, advice: "The details below are what it said.", retry: true };
}
