import { useId } from "react";
import type { ConsoleApi } from "../api/client";
import type { Route } from "../route";
import { usePoll } from "../usePoll";
import { ErrorState } from "./common";

const TENANTS_POLL_MS = 300000;

// useTenant is the tenant a page is about: a tenant's own, or for an administrator the one the address names or else the first.
export function useTenant(api: ConsoleApi, own: string | undefined, route: Route) {
  const poll = usePoll(async (signal) => (own === undefined ? (await api.listTenants(signal)).data : []), TENANTS_POLL_MS, `tenants:${own ?? ""}`);
  const names = poll.data?.map((t) => t.id).sort() ?? [];
  const asked = route.query.get("tenant");
  const tenant = own ?? (asked && names.includes(asked) ? asked : names[0]);
  // The name in the address that is not a tenant this person can see.
  const unknown = asked !== null && poll.data !== undefined && asked !== own && !names.includes(asked);
  return { tenant, names, asked: unknown ? asked : undefined, error: poll.error, refresh: poll.refresh, none: own === undefined && poll.data?.length === 0 };
}

// TenantPick puts the chosen tenant in the address, so a reload and a link show the same one.
export function TenantPick({ names, tenant, page }: { names: string[]; tenant: string | undefined; page: string }) {
  const id = useId();
  if (names.length === 0) return null;
  return (
    <div className="pick">
      <label htmlFor={id}>Tenant</label>
      <select
        id={id}
        value={tenant}
        onChange={(e) => {
          window.location.hash = `#/${page}?tenant=${encodeURIComponent(e.target.value)}`;
        }}
      >
        {names.map((n) => (
          <option key={n}>{n}</option>
        ))}
      </select>
    </div>
  );
}

// TenantTrouble says why a page about one tenant has nothing to show yet.
export function TenantTrouble({ state }: { state: ReturnType<typeof useTenant> }) {
  return (
    <>
      {state.error && <ErrorState error={state.error} onRetry={state.refresh} />}
      {state.asked && (
        <p className="footnote" role="status">
          There is no tenant named {state.asked}, so this shows {state.tenant ?? "none"}.
        </p>
      )}
      {state.none && <p>There is no tenant yet.</p>}
    </>
  );
}
