// Actions read as plain words wherever a change is shown.
const VERB: Record<string, string> = {
  "tenant.create": "Tenant created",
  "key.issue": "API key issued",
  "key.revoke": "API key revoked",
  "usage.settle": "Usage gap settled",
  "budget.set": "Monthly budget changed",
  "usage.source.retire":"Usage source retired",
  "release.intent": "Release started",
  "release.outcome": "Release ended",
  "release.unsettled": "Release outcome not known",
};

export const deedOf = (action: string): string => VERB[action] ?? "Another change";
export const isRelease = (action: string): boolean => action.startsWith("release.");
