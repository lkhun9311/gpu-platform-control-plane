import { cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { describe, expect, it, vi } from "vitest";
import { App } from "./App";
import type { Session } from "./api/session";
import { LIVE, fakeApi, never } from "./test-helpers";

const ADMIN: Session = { state: "signedIn", admin: true, chat: false, csrfToken: "csrf-admin" };
const TENANT: Session = { state: "signedIn", admin: false, tenant: "team-a", chat: false, csrfToken: "csrf-tenant" };

const OF_TENANT = ["Home", "Models", "Deployments", "API keys", "Queues", "Training jobs", "Quota", "Usage and cost", "Invoices", "Audit log"];

// menu is every group with its items, as somebody reads it from the top.
function menu() {
  return [...screen.getByRole("navigation", { name: "Console" }).querySelectorAll(".menu-group")].map((g) => [g.querySelector("h2")?.textContent ?? "", [...g.querySelectorAll(".nav-label")].map((l) => l.textContent)]);
}

function labels() {
  return within(screen.getByRole("navigation", { name: "Console" }))
    .getAllByRole("link")
    .map((a) => a.querySelector(".nav-label")?.textContent);
}

// The sign-out is in the menu of the account, at the end of the bar.
async function signOutByMenu(account: string) {
  // The bar is loaded apart from the page and can come after it.
  await userEvent.click(await screen.findByRole("button", { name: account }, { timeout: 5000 }));
  await userEvent.click(await screen.findByRole("menuitem", { name: "Sign out" }));
}

function goTo(hash: string) {
  window.location.hash = hash;
  window.dispatchEvent(new HashChangeEvent("hashchange"));
}

function renderApp(session: Session | (() => Promise<Session>), over: Partial<Parameters<typeof App>[0]> = {}) {
  window.location.hash = "";
  const makeApi = vi.fn(() =>
    fakeApi({ listDeployments: () => Promise.resolve({ data: [], source: LIVE }), getUsage: () => never(), listAlarms: () => never() }),
  );
  const props = {
    loadSession: typeof session === "function" ? session : () => Promise.resolve(session),
    signOut: vi.fn(() => Promise.resolve()),
    makeApi,
    ...over,
  };
  render(<App {...props} />);
  return props;
}

describe("App", () => {
  it("draws and loads nothing until it knows who is signed in", () => {
    const { makeApi } = renderApp(() => never());
    expect(screen.getByRole("status", { name: "Checking who is signed in" })).toBeInTheDocument();
    expect(makeApi).not.toHaveBeenCalled();
  });

  it("offers a signed-out visitor the sign-in and no screen", async () => {
    const { makeApi } = renderApp({ state: "signedOut" });
    expect(await screen.findByRole("link", { name: "Sign in with Google" })).toHaveAttribute("href", "/auth/login");
    expect(screen.queryByRole("navigation")).toBeNull();
    expect(makeApi).not.toHaveBeenCalled();
  });

  it("tells an unmapped account so, with the ID an administrator needs and no screen", async () => {
    const { makeApi, signOut } = renderApp({ state: "noAccess", subject: "100000000000000000009", csrfToken: "csrf-9" });
    expect(await screen.findByText("This account has no access")).toBeInTheDocument();
    expect(screen.getByText("100000000000000000009")).toBeInTheDocument();
    expect(screen.queryByRole("navigation")).toBeNull();
    expect(makeApi).not.toHaveBeenCalled();
    await userEvent.click(screen.getByRole("button", { name: "Sign out" }));
    expect(signOut).toHaveBeenCalledWith("csrf-9");
  });

  it("says when no operator has configured sign-in", async () => {
    const { makeApi } = renderApp({ state: "disabled" });
    expect(await screen.findByText("Sign-in is not configured")).toBeInTheDocument();
    expect(makeApi).not.toHaveBeenCalled();
  });

  it("shows a tenant user its tenant and only the pages that are about one tenant", async () => {
    renderApp(TENANT);
    expect(await screen.findByText("Tenant team-a")).toBeInTheDocument();
    expect(labels()).toEqual(OF_TENANT);
  });

  it("does not open a page left out for a tenant user by its address, and asks nothing for it", async () => {
    const api = fakeApi({ listTenantDeployments: () => never(), listTenantAudit: () => never(), getUsage: () => never() });
    renderApp(TENANT, { makeApi: () => api });
    await screen.findByText("Tenant team-a");
    for (const page of ["alarms", "alarms/GatewayDown", "logs", "requests", "requests/abc", "metrics", "nodes", "quotas", "recovery", "tenants", "records"]) {
      goTo(`#/${page}`);
      expect(await screen.findByRole("heading", { level: 1, name: "Overview" })).toBeInTheDocument();
    }
    for (const call of [api.listAlarms, api.getAlarmGraph, api.searchLogs, api.listRequests, api.explainRequest, api.getLatency, api.listDeployments, api.listAuditEvents, api.listNodes, api.listQueues, api.listWaiting, api.listTrainingJobs, api.listQuotas, api.listRecoveryTests, api.listTenants, api.listUsageSources, api.getKeySnapshot])
      expect(call).not.toHaveBeenCalled();
  });

  it("reads a tenant user's deployments and audit log from the tenant's own reads", async () => {
    const api = fakeApi({ listTenantDeployments: () => never(), listTenantAudit: () => never(), getUsage: () => never() });
    renderApp(TENANT, { makeApi: () => api });
    await screen.findByText("Tenant team-a");
    goTo("#/deployments");
    expect(await screen.findByRole("status", { name: /Loading/ })).toBeInTheDocument();
    goTo("#/audit");
    expect(await screen.findByRole("heading", { level: 1, name: "Audit log" })).toBeInTheDocument();
    expect(api.listDeployments).not.toHaveBeenCalled();
    expect(api.listAuditEvents).not.toHaveBeenCalled();
  });

  it("shows somebody who only reads usage that page alone", async () => {
    renderApp({ state: "signedIn", admin: false, chat: false, csrfToken: "csrf-reader" });
    expect(await screen.findByRole("heading", { level: 1, name: "Usage and cost" })).toBeInTheDocument();
    expect(labels()).toEqual(["Usage and cost"]);
  });

  it("shows an administrator every page", async () => {
    renderApp(ADMIN);
    expect(await screen.findByText("Platform administrator, every tenant")).toBeInTheDocument();
    expect(menu()).toEqual([
      ["", ["Home"]],
      ["AI services", ["Deployments"]],
      ["GPU compute", ["GPU nodes", "Queues", "Training jobs", "Quotas"]],
      ["Observe", ["Alarms", "Metrics", "Logs", "Requests", "Recovery tests"]],
      ["Tenants and access", ["Tenants", "API keys", "Audit log"]],
      ["Billing", ["Usage and cost", "Invoices", "Usage records"]],
    ]);
  });

  it("has no field for a token in local mode, and no sign-out", async () => {
    renderApp({ state: "local" });
    expect(await screen.findByText(/^Local mode/)).toBeInTheDocument();
    expect(labels()).toEqual(["Deployments", "Metrics", "Audit log", "Usage and cost"]);
    expect(document.querySelector("input[type=password]")).toBeNull();
    // Settings is the only menu, because there is no account to leave.
    expect(screen.queryByRole("button", { name: /Administrator|Account|team-a/ })).toBeNull();
  });

  it("signs out with its session's CSRF token and then asks again who is there", async () => {
    let session: Session = TENANT;
    const { signOut } = renderApp(() => Promise.resolve(session));
    await screen.findByText("Tenant team-a");
    session = { state: "signedOut" };
    await signOutByMenu("team-a");
    expect(signOut).toHaveBeenCalledWith("csrf-tenant");
    expect(await screen.findByRole("link", { name: "Sign in with Google" })).toBeInTheDocument();
  });

  it("goes back to the sign-in when a read finds the session ended", async () => {
    let session: Session = TENANT;
    let ended: () => void = () => undefined;
    renderApp(() => Promise.resolve(session), {
      makeApi: (_s, onSessionEnded) => {
        ended = onSessionEnded;
        return fakeApi({ getUsage: () => never() });
      },
    });
    await screen.findByText("Tenant team-a");
    session = { state: "signedOut" };
    ended();
    expect(await screen.findByRole("link", { name: "Sign in with Google" })).toBeInTheDocument();
  });

  it("follows another tab that signed in as someone else, and keeps nothing on screen", async () => {
    let session: Session = ADMIN;
    renderApp(() => Promise.resolve(session));
    await screen.findByText("Platform administrator, every tenant");
    session = TENANT;
    document.dispatchEvent(new Event("visibilitychange"));
    expect(await screen.findByText("Tenant team-a")).toBeInTheDocument();
    expect(labels()).toEqual(OF_TENANT);
  });

  it("drops an administrator's screens and figures when the same session loses that role", async () => {
    let session: Session = ADMIN;
    let refused: () => void = () => undefined;
    renderApp(() => Promise.resolve(session), {
      makeApi: (s, onRefused) => {
        refused = onRefused;
        const everyTenant = {
          scope: "s", notice: "n", from: "2026-12-25T00:00:00Z", to: "2026-12-26T00:00:00Z", lostRecords: 0, tenants: [],
        };
        const admin = s.state === "signedIn" && s.admin;
        return fakeApi({
          listDeployments: () => never(),
          getUsage: () => (admin ? Promise.resolve({ data: everyTenant, source: LIVE }) : never()),
        });
      },
    });
    await screen.findByText("Platform administrator, every tenant");
    goTo("#/usage");
    await screen.findByText("No requests in this window");
    session = { state: "signedIn", admin: false, tenant: "team-a", chat: false, csrfToken: "csrf-admin" };
    refused();
    await screen.findByText("Tenant team-a");
    expect(labels()).toEqual(OF_TENANT);
    expect(screen.queryByText("No requests in this window")).toBeNull();
  });

  it("takes loaded figures off the screen while a refused read's session is still being asked, and brings them back when it is the same", async () => {
    let answer: () => Promise<Session> = () => Promise.resolve(ADMIN);
    let refused: () => void = () => undefined;
    renderApp(() => answer(), {
      makeApi: (_, onRefused) => {
        refused = onRefused;
        return fakeApi({ listDeployments: () => never() });
      },
    });
    expect(await screen.findByText("Platform administrator, every tenant")).toBeVisible();
    let settle: (s: Session) => void = () => undefined;
    answer = () => new Promise<Session>((resolve) => (settle = resolve));
    refused();
    expect(await screen.findByText("Checking who is signed in")).toBeVisible();
    expect(screen.getByText("Platform administrator, every tenant")).not.toBeVisible();
    settle(ADMIN);
    await waitFor(() => expect(screen.getByText("Platform administrator, every tenant")).toBeVisible());
    expect(screen.queryByText("Checking who is signed in")).toBeNull();
  });

  it("offers the chat to who may chat, and to nobody else by its address", async () => {
    const listModels = vi.fn(() => never<never>());
    const makeApi = () => fakeApi({ getUsage: () => never(), listModels });
    renderApp({ ...TENANT, chat: true }, { makeApi });
    await screen.findByText("Tenant team-a");
    expect(menu()).toEqual([
      ["", ["Home"]],
      ["AI services", ["Chat", "Models", "Deployments", "API keys"]],
      ["GPU compute", ["Queues", "Training jobs", "Quota"]],
      ["Billing", ["Usage and cost", "Invoices"]],
      ["Security", ["Audit log"]],
    ]);
    cleanup();
    renderApp(TENANT, { makeApi });
    await screen.findByText("Tenant team-a");
    goTo("#/playground");
    expect(await screen.findByRole("heading", { level: 1, name: "Overview" })).toBeInTheDocument();
    expect(listModels).not.toHaveBeenCalled();
  });

  it("says that a session ended, and does not say so to who signed out", async () => {
    let session: Session = TENANT;
    renderApp(() => Promise.resolve(session));
    await screen.findByText("Tenant team-a");
    session = { state: "signedOut" };
    document.dispatchEvent(new Event("visibilitychange"));
    expect(await screen.findByText("Your session has ended")).toBeInTheDocument();
    cleanup();
    session = TENANT;
    renderApp(() => Promise.resolve(session));
    await screen.findByText("Tenant team-a");
    session = { state: "signedOut" };
    await signOutByMenu("team-a");
    expect(await screen.findByText("Sign in to the console")).toBeInTheDocument();
  });

  it("moves the focus to a new screen, names it in the title, and has a way past the menu", async () => {
    renderApp({ ...TENANT, chat: true }, { makeApi: () => fakeApi({ getUsage: () => never(), listModels: () => never() }) });
    await screen.findByText("Tenant team-a");
    expect(document.title).toBe("Home · GPU Platform");
    await userEvent.tab();
    expect(screen.getByRole("link", { name: "Skip to content" })).toHaveFocus();
    await userEvent.keyboard("{Enter}");
    expect(screen.getByRole("main")).toHaveFocus();
    (document.activeElement as HTMLElement).blur();
    goTo("#/playground");
    await waitFor(() => expect(screen.getByRole("main", { name: "Chat" })).toHaveFocus());
    expect(document.title).toBe("Chat · GPU Platform");
  });

  it("shows an error, and no screen, when nobody can say who is signed in", async () => {
    let answer: () => Promise<Session> = () => Promise.reject(new Error("no answer"));
    renderApp(() => answer());
    expect(await screen.findByRole("alert")).toHaveTextContent("no answer");
    expect(screen.queryByRole("navigation")).toBeNull();
    answer = () => Promise.resolve(TENANT);
    await userEvent.click(screen.getByRole("button", { name: "Retry" }));
    await waitFor(() => expect(screen.getByText("Tenant team-a")).toBeInTheDocument());
  });
});
