// Plain-English definitions for the terms a reader outside serving infrastructure will not know.
// Each one says what this console measures, not a textbook definition, so the tooltip cannot promise more than the number shows.
export const GLOSSARY = {
  ttft: {
    term: "TTFT",
    text: "Time to first token: how long a user waits before the answer starts appearing. This console shows the gateway's own measurement of it, time to first content.",
  },
  firstContent: {
    term: "Time to first content",
    text: "From the moment the gateway received a streamed request to the moment it sent the first piece of generated text. Measured at the gateway, so the user's network is not included.",
  },
  gap: {
    term: "Inter-event gap",
    text: "The pause between two consecutive pieces of a streamed answer. Long gaps are what a user sees as the text stalling. One piece can hold more than one token.",
  },
  admission: {
    term: "Admission",
    text: "The gateway's decision to let a request through to a model server now, hold it until there is room, or refuse it, according to each tenant's policy.",
  },
  admissionWait: {
    term: "Admission wait",
    text: "How long the admission decision took. When the policy holds requests, this is how long a request waited for room.",
  },
  prefixCache: {
    term: "Prefix cache",
    text: "The model server keeps the computed start of recent prompts, so a request that repeats that start skips work and answers sooner.",
  },
  prefixAffinity: {
    term: "Prefix affinity",
    text: "Routing that sends requests sharing a prompt start to the same replica, so that replica's prefix cache is reused.",
  },
  percentile: {
    term: "p50 / p95 / p99",
    text: "Half of requests were faster than p50, 95 in 100 faster than p95, and 99 in 100 faster than p99. p99 is the slow tail a few users feel.",
  },
  tenant: {
    term: "Tenant",
    text: "A customer team with its own API keys, quota and policy on the shared GPU platform.",
  },
  rollout: {
    term: "Rollout",
    text: "Replacing a model server's replicas with a new version. It has finished when every replica of the new version is ready.",
  },
  tokenCoverage: {
    term: "Token coverage",
    text: "The share of requests whose token counts came from the model server itself. The rest were cut short or estimated, so token totals undercount them.",
  },
  generation: {
    term: "Generation",
    text: "A version number Kubernetes bumps on every spec change. When the controller's observed generation matches it, the status describes the current spec.",
  },
} as const;

export type GlossaryKey = keyof typeof GLOSSARY;
