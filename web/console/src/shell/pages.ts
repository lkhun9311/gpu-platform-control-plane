import type { Session } from "../api/session";

export type Viewer = Extract<Session, { state: "local" | "sample" | "signedIn" }>;

// Needs says who a page is for.
// "ops" is a platform administrator behind the console's server, "admin" also the operator on a machine of their own.
// "tenant" is them and a tenant's own people, "chat" is who may spend a tenant's budget, and "none" is everyone.
export type Needs = "home" | "ops" | "admin" | "tenant" | "chat" | "none";

export const PAGES = [
  { id: "home", label: "Home", group: "", needs: "home", icon: "M3 9.5 10 3.5l7 6V17h-4.5v-4.5h-5V17H3z" },
  { id: "chat", label: "Chat", group: "", needs: "chat", icon: "M3.5 4.5h13v9.5H9l-3.5 3v-3h-2z" },
  { id: "deployments", label: "Deployments", group: "Models", needs: "tenant", icon: "M10 2.8 17 6.5v7L10 17.2 3 13.5v-7zM3 6.5l7 3.7 7-3.7M10 10.2v7" },
  {
    id: "alarms",
    label: "Alarms",
    group: "Observe",
    needs: "ops",
    icon: "M10 3a4.5 4.5 0 0 1 4.5 4.5c0 4.5 1.5 6 1.5 6H4s1.5-1.5 1.5-6A4.5 4.5 0 0 1 10 3zM8.3 16.3a1.8 1.8 0 0 0 3.4 0",
  },
  { id: "metrics", label: "Metrics", group: "Observe", needs: "admin", icon: "M3 16.5h14M4 13l4-4.5 3 2.5 5-6.5" },
  { id: "logs", label: "Logs", group: "Observe", needs: "ops", icon: "M4 5h12M4 8.5h8M4 12h12M4 15.5h6" },
  { id: "requests", label: "Requests", group: "Observe", needs: "ops", icon: "M3 6h7M6 10h9M10 14h7" },
  {
    id: "usage",
    label: "Usage and cost",
    group: "Account",
    needs: "none",
    icon: "M10 3v14M13.5 6.2c-.6-1-1.9-1.6-3.5-1.6-2 0-3.4 1-3.4 2.6 0 3.6 7 1.8 7 5.4 0 1.7-1.6 2.7-3.6 2.7-1.8 0-3.2-.7-3.8-1.9",
  },
  { id: "audit", label: "Audit log", group: "Account", needs: "tenant", icon: "M5 3h7l3.5 3.5V17H5zM8 9.5h5M8 13h5" },
] as const satisfies readonly { id: string; label: string; group: string; needs: Needs; icon: string }[];

export type Page = (typeof PAGES)[number];
export type PageId = Page["id"];

// mayOpen spares somebody a page the server would refuse; the server is what refuses it.
export function mayOpen(viewer: Viewer, needs: Needs): boolean {
  switch (viewer.state) {
    case "sample":
      return true;
    case "local":
      // The dev server holds no tenant's key and has no console server behind it, so it can neither chat nor read alarms and logs.
      return needs === "admin" || needs === "tenant" || needs === "none";
    case "signedIn":
      switch (needs) {
        case "none":
          return true;
        case "ops":
        case "admin":
          return viewer.admin;
        case "home":
        case "tenant":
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
      return "Sample mode: no request leaves this page.";
    case "local":
      return "Local mode: no sign-in, and your own cluster credentials.";
    case "signedIn":
      return viewer.admin ? "Platform administrator, every tenant" : `Tenant ${viewer.tenant ?? "unknown"}`;
  }
}
