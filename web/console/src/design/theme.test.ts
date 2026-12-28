import { afterEach, describe, expect, it, vi } from "vitest";
import { applyTheme, readTheme, saveTheme } from "./theme";

afterEach(() => {
  localStorage.clear();
  vi.restoreAllMocks();
  applyTheme("dark");
});

describe("theme", () => {
  it("is dark until somebody chooses, and for a stored word it does not know", () => {
    expect(readTheme()).toBe("dark");
    localStorage.setItem("gpu-platform.theme", "purple");
    expect(readTheme()).toBe("dark");
  });

  it("keeps the choice and shows it at once", () => {
    saveTheme("light");
    expect(document.body).not.toHaveClass("awsui-dark-mode");
    expect(readTheme()).toBe("light");
    saveTheme("dark");
    expect(document.body).toHaveClass("awsui-dark-mode");
    expect(readTheme()).toBe("dark");
  });

  it("still changes the page when the browser refuses to store anything", () => {
    vi.spyOn(Storage.prototype, "setItem").mockImplementation(() => {
      throw new Error("refused");
    });
    vi.spyOn(Storage.prototype, "getItem").mockImplementation(() => {
      throw new Error("refused");
    });
    saveTheme("light");
    expect(document.body).not.toHaveClass("awsui-dark-mode");
    expect(readTheme()).toBe("dark");
  });
});
