import type { Session } from "../api/session";

export type Viewer = Extract<Session, { state: "local" | "sample" | "signedIn" }>;

// Needs says who a page is for.
// "ops" is a platform administrator behind the console's server, "admin" also the operator on a machine of their own.
// "own" is a tenant's own people alone, for a page that says what the platform's page says in the tenant's terms.
// "tenant" is them and a tenant's own people, "record" the same but behind the server, "chat" is who may spend a tenant's budget, and "none" is everyone.
export type Needs = "home" | "ops" | "admin" | "own" | "tenant" | "record" | "chat" | "none";

export const PAGES = [
  { id: "home", label: "Home", needs: "home", icon: "M3 9.5 10 3.5l7 6V17h-4.5v-4.5h-5V17H3z" },
  { id: "chat", label: "Chat", needs: "chat", icon: "M3.5 4.5h13v9.5H9l-3.5 3v-3h-2z" },
  { id: "models", label: "Models", needs: "own", icon: "M10 3l6.5 3.5L10 10 3.5 6.5zM3.5 10l6.5 3.5 6.5-3.5M3.5 13.5 10 17l6.5-3.5" },
  { id: "deployments", label: "Deployments", needs: "tenant", icon: "M10 2.8 17 6.5v7L10 17.2 3 13.5v-7zM3 6.5l7 3.7 7-3.7M10 10.2v7" },
  { id: "nodes", label: "GPU nodes", needs: "ops", icon: "M5.5 5.5h9v9h-9zM8.3 8.3h3.4v3.4H8.3zM7.5 5.5V3M12.5 5.5V3M7.5 17v-2.5M12.5 17v-2.5M5.5 7.5H3M5.5 12.5H3M17 7.5h-2.5M17 12.5h-2.5" },
  { id: "queues", label: "Queues", needs: "record", icon: "M3 4h14v3.2H3zM3 9.2h9.5v3.2H3zM3 14.4h5.5v2.6H3z" },
  { id: "training", label: "Training jobs", needs: "record", icon: "M3.5 16.5c2-7 4.5-10 7-10M10.5 16.5c1-4.5 3-7 6-8.5M3 3v14h14M13.5 5.5a1.5 1.5 0 1 1-3 0 1.5 1.5 0 0 1 3 0z" },
  { id: "quotas", label: "Quotas", needs: "ops", icon: "M3.2 14a7 7 0 1 1 13.6 0M10 13l3.5-5M10 14.5a1.5 1.5 0 1 0 0-3 1.5 1.5 0 0 0 0 3z" },
  { id: "quota", label: "Quota", needs: "own", icon: "M3.2 14a7 7 0 1 1 13.6 0M10 13l3.5-5M10 14.5a1.5 1.5 0 1 0 0-3 1.5 1.5 0 0 0 0 3z" },
  {
    id: "alarms",
    label: "Alarms",
    needs: "ops",
    icon: "M10 3a4.5 4.5 0 0 1 4.5 4.5c0 4.5 1.5 6 1.5 6H4s1.5-1.5 1.5-6A4.5 4.5 0 0 1 10 3zM8.3 16.3a1.8 1.8 0 0 0 3.4 0",
  },
  { id: "metrics", label: "Metrics", needs: "admin", icon: "M3 16.5h14M4 13l4-4.5 3 2.5 5-6.5" },
  { id: "logs", label: "Logs", needs: "ops", icon: "M4 5h12M4 8.5h8M4 12h12M4 15.5h6" },
  { id: "requests", label: "Requests", needs: "ops", icon: "M3 6h7M6 10h9M10 14h7" },
  { id: "recovery", label: "Recovery tests", needs: "ops", icon: "M16.5 10a6.5 6.5 0 1 1-2-4.7M16.5 3v3.5H13M7.3 10.2l2 2 3.6-3.9" },
  { id: "tenants", label: "Tenants", needs: "ops", icon: "M3 17V6l5-3v14M8 7.5h9V17M3 17h14M10.8 10.5h3.5M10.8 13.5h3.5" },
  { id: "keys", label: "API keys", needs: "record", icon: "M10.5 12.5a3.7 3.7 0 1 1-7.4 0 3.7 3.7 0 0 1 7.4 0zM9.5 10 17 2.8M13.5 6.2l2.5 2.5" },
  {
    id: "usage",
    label: "Usage and cost",
    needs: "none",
    icon: "M10 3v14M13.5 6.2c-.6-1-1.9-1.6-3.5-1.6-2 0-3.4 1-3.4 2.6 0 3.6 7 1.8 7 5.4 0 1.7-1.6 2.7-3.6 2.7-1.8 0-3.2-.7-3.8-1.9",
  },
  { id: "invoices", label: "Invoices", needs: "record", icon: "M4.5 3h11v14l-2.2-1.5L10 17l-3.3-1.5L4.5 17zM7.5 7h5M7.5 10.5h5" },
  { id: "records", label: "Usage records", needs: "ops", icon: "M3.5 5.5c0-3 13-3 13 0v9c0 3-13 3-13 0zM3.5 5.5c0 3 13 3 13 0M3.5 10c0 3 13 3 13 0" },
  { id: "audit", label: "Audit log", needs: "tenant", icon: "M5 3h7l3.5 3.5V17H5zM8 9.5h5M8 13h5" },
] as const satisfies readonly { id: string; label: string; needs: Needs; icon: string }[];

export type Page = (typeof PAGES)[number];
export type PageId = Page["id"];

export interface MenuGroup {
  name: string;
  pages: Page[];
}

type Layout = readonly (readonly [string, readonly PageId[]])[];

// The two menus have an order of their own, because an administrator runs the platform and a tenant's people use it.
const PLATFORM: Layout = [
  ["", ["home"]],
  ["AI services", ["chat", "deployments"]],
  ["GPU compute", ["nodes", "queues", "training", "quotas"]],
  ["Observe", ["alarms", "metrics", "logs", "requests", "recovery"]],
  ["Tenants and access", ["tenants", "keys", "audit"]],
  ["Billing", ["usage", "invoices", "records"]],
];
const TENANT: Layout = [
  ["", ["home"]],
  ["AI services", ["chat", "models", "deployments", "keys"]],
  ["GPU compute", ["queues", "training", "quota"]],
  ["Billing", ["usage", "invoices"]],
  ["Security", ["audit"]],
];

// ofOneTenant says whether somebody gets the control API's own answers about one tenant, and never the platform's.
export const ofOneTenant = (viewer: Viewer): boolean =>
  viewer.state === "sample" ? viewer.tenant !== undefined : viewer.state === "signedIn" && !viewer.admin;

// menuOf lists the pages this person may open, in their groups; a group without a page is left out.
export function menuOf(viewer: Viewer): MenuGroup[] {
  return (ofOneTenant(viewer) ? TENANT : PLATFORM)
    .map(([name, ids]) => ({ name, pages: ids.flatMap((id) => PAGES.filter((p) => p.id === id && mayOpen(viewer, p.needs))) }))
    .filter((g) => g.pages.length > 0);
}

// mayOpen spares somebody a page the server would refuse; the server is what refuses it.
export function mayOpen(viewer: Viewer, needs: Needs): boolean {
  switch (viewer.state) {
    case "sample":
      // The menus say who sees what; this only keeps a tenant's people off the platform's pages.
      return viewer.tenant === undefined || (needs !== "ops" && needs !== "admin");
    case "local":
      // The dev server holds no tenant's key and has no console server behind it, so it can neither chat nor read what only that server answers.
      return needs === "admin" || needs === "tenant" || needs === "none";
    case "signedIn":
      switch (needs) {
        case "none":
          return true;
        case "ops":
        case "admin":
          return viewer.admin;
        case "own":
          return !viewer.admin && viewer.tenant !== undefined;
        case "home":
        case "tenant":
        case "record":
          // Somebody who only reads usage belongs to no tenant and is no administrator.
          return viewer.admin || viewer.tenant !== undefined;
        case "chat":
          return viewer.chat;
      }
  }
}

export function whoLine(viewer: Viewer): string {
  switch (viewer.state) {
    case "sample":
      return `Sample mode${viewer.tenant ? `, tenant ${viewer.tenant}` : ""}: no request leaves this page.`;
    case "local":
      return "Local mode: no sign-in, and your own cluster credentials.";
    case "signedIn":
      return viewer.admin ? "Platform administrator, every tenant" : `Tenant ${viewer.tenant ?? "unknown"}`;
  }
}
