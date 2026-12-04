import { render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { describe, expect, it, vi } from "vitest";
import { App } from "./App";
import { LIVE, fakeApi } from "./test-helpers";

describe("App", () => {
  it("offers exactly the four screens", () => {
    window.location.hash = "";
    const makeApi = () => fakeApi({ listDeployments: () => Promise.resolve({ data: [], source: LIVE }) });
    render(<App makeApi={makeApi} />);
    const links = screen.getAllByRole("link").map((a) => a.querySelector(".nav-label")?.textContent);
    expect(links).toEqual(["Deployments", "Usage", "Latency", "Audit"]);
  });

  it("hands the typed token to the client and keeps it out of storage", async () => {
    window.location.hash = "#/usage";
    const seen: string[] = [];
    const makeApi = (token: () => string) =>
      fakeApi({
        getUsage: vi.fn(() => {
          seen.push(token());
          return Promise.reject(new Error("stop"));
        }),
      });
    render(<App makeApi={makeApi} />);
    await userEvent.type(screen.getByLabelText("Usage token"), "secret");
    await userEvent.click(screen.getByRole("button", { name: "Use" }));
    await screen.findByRole("alert");
    expect(seen).toContain("secret");
    expect(JSON.stringify({ ...localStorage })).not.toContain("secret");
    expect(JSON.stringify({ ...sessionStorage })).not.toContain("secret");
  });
});
