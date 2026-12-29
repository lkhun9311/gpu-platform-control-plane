import { Mode, applyMode } from "@cloudscape-design/global-styles";

export type ThemeName = "dark" | "light";

const KEY = "gpu-platform.theme";

// readTheme is dark unless this browser chose light.
// A browser can refuse its storage, and then the choice lasts as long as the page.
export function readTheme(): ThemeName {
  try {
    return window.localStorage.getItem(KEY) === "light" ? "light" : "dark";
  } catch {
    return "dark";
  }
}

export function applyTheme(theme: ThemeName): void {
  applyMode(theme === "dark" ? Mode.Dark : Mode.Light);
}

export function saveTheme(theme: ThemeName): void {
  applyTheme(theme);
  try {
    window.localStorage.setItem(KEY, theme);
  } catch {
    // The page still changes, and only the next visit forgets it.
  }
}
